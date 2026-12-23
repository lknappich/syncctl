package fsstorage

import (
	"bytes"
	"context"
	"errors"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"

	"github.com/lknappich/syncctl/internal/config"
	"github.com/lknappich/syncctl/internal/rsyncpull"
	"github.com/lknappich/syncctl/internal/sshexec"
)

func TestNewCollectsFSPaths(t *testing.T) {
	primary := &config.SiteConfig{
		SSHHost: "primary:22",
		ObjectStore: config.ObjectStoreConfig{
			Backend: "fs",
			FSPaths: []string{"/var/opt/gitlab/uploads", "/var/opt/gitlab/artifacts"},
		},
		Registry: &config.RegistryConfig{
			Mode:   "fs",
			FSPath: "/var/opt/gitlab/registry",
		},
	}
	secondary := &config.SiteConfig{}

	r := New(primary, secondary, "", true, sshexec.Default)
	if len(r.pathPairs) != 3 {
		t.Errorf("expected 3 path pairs, got %d", len(r.pathPairs))
	}
}

func TestNewNoRegistry(t *testing.T) {
	primary := &config.SiteConfig{
		SSHHost: "primary:22",
		ObjectStore: config.ObjectStoreConfig{
			Backend: "fs",
			FSPaths: []string{"/uploads"},
		},
	}
	secondary := &config.SiteConfig{}

	r := New(primary, secondary, "", true, sshexec.Default)
	if len(r.pathPairs) != 1 {
		t.Errorf("expected 1 path pair, got %d", len(r.pathPairs))
	}
}

func TestNewNoPaths(t *testing.T) {
	primary := &config.SiteConfig{
		SSHHost: "primary:22",
		ObjectStore: config.ObjectStoreConfig{
			Backend: "fs",
		},
	}
	secondary := &config.SiteConfig{}

	r := New(primary, secondary, "", true, sshexec.Default)
	if len(r.pathPairs) != 0 {
		t.Errorf("expected 0 path pairs, got %d", len(r.pathPairs))
	}
}

func TestReconcileNoPaths(t *testing.T) {
	r := New(&config.SiteConfig{SSHHost: "p:22"}, &config.SiteConfig{}, "", false, sshexec.Default)
	res := r.Reconcile(context.Background())
	if !res.OK {
		t.Errorf("expected OK with no paths, got: %s", res.Detail)
	}
	if res.Detail != "no fs paths configured" {
		t.Errorf("Detail = %q", res.Detail)
	}
}

func TestReconcileSuccess(t *testing.T) {
	primary := &config.SiteConfig{
		SSHHost:     "p:22",
		ObjectStore: config.ObjectStoreConfig{FSPaths: []string{"/uploads", "/artifacts"}},
	}
	r := New(primary, &config.SiteConfig{}, "", false, sshexec.Default)
	r = r.WithRunner(&fsMockRunner{out: []byte("")})
	res := r.Reconcile(context.Background())
	if !res.OK {
		t.Errorf("expected OK, got: %s", res.Detail)
	}
	if res.Repaired != 2 {
		t.Errorf("Repaired = %d, want 2", res.Repaired)
	}
}

func TestReconcilePartialFailure(t *testing.T) {
	primary := &config.SiteConfig{
		SSHHost:     "p:22",
		ObjectStore: config.ObjectStoreConfig{FSPaths: []string{"/uploads", "/artifacts"}},
	}
	r := New(primary, &config.SiteConfig{}, "", false, sshexec.Default)
	r = r.WithRunner(&fsMockRunner{err: errors.New("rsync failed"), out: []byte("oops")})
	res := r.Reconcile(context.Background())
	if res.OK {
		t.Error("expected not-OK on failure")
	}
	if res.Remaining != 2 {
		t.Errorf("Remaining = %d, want 2", res.Remaining)
	}
}

// "1 failed" alone does not tell a missing sudo rule from a full disk.
func TestReconcileLogsWhyAPathFailed(t *testing.T) {
	var buf bytes.Buffer
	old := log.Logger
	log.Logger = zerolog.New(&buf)
	t.Cleanup(func() { log.Logger = old })

	primary := &config.SiteConfig{SSHHost: "p:22", ObjectStore: config.ObjectStoreConfig{FSPaths: []string{"/uploads"}}}
	r := New(primary, &config.SiteConfig{}, "", false, sshexec.Default)
	r = r.WithRunner(&fsMockRunner{err: errors.New("exit status 1"), out: []byte("sudo: a password is required")})
	r.Reconcile(context.Background())
	if !strings.Contains(buf.String(), "sudo: a password is required") || !strings.Contains(buf.String(), "/uploads") {
		t.Fatalf("log = %q, want the path and the cause", buf.String())
	}
}

func TestReconcileNoSuchFileSkipped(t *testing.T) {
	primary := &config.SiteConfig{
		SSHHost:     "p:22",
		ObjectStore: config.ObjectStoreConfig{FSPaths: []string{"/uploads"}},
	}
	r := New(primary, &config.SiteConfig{}, "", false, sshexec.Default)
	r = r.WithRunner(&fsMockRunner{err: errors.New("exit 1"), out: []byte("rsync: change_dir \"/uploads\" failed: No such file or directory (2)")})
	res := r.Reconcile(context.Background())
	// A missing path is not fatal — some installs legitimately lack an
	// lfs-objects directory — but it is not work done either. Counting
	// it as repaired made a misconfigured fs_paths report "rsynced 4
	// paths" while replicating three.
	if !res.OK {
		t.Errorf("a missing path should not fail the sweep, got: %s", res.Detail)
	}
	if res.Repaired != 0 {
		t.Errorf("Repaired = %d, want 0 — a skipped path was not replicated", res.Repaired)
	}
	if !strings.Contains(res.Detail, "do not exist on the primary") {
		t.Errorf("Detail should surface the skip, got: %s", res.Detail)
	}
}

func TestReconcileCancelled(t *testing.T) {
	primary := &config.SiteConfig{
		SSHHost:     "p:22",
		ObjectStore: config.ObjectStoreConfig{FSPaths: []string{"/a", "/b"}},
	}
	r := New(primary, &config.SiteConfig{}, "", false, sshexec.Default)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	res := r.Reconcile(ctx)
	if res.OK {
		t.Error("expected not-OK on cancelled context")
	}
	if !strings.Contains(res.Detail, "cancelled") {
		t.Errorf("Detail = %q", res.Detail)
	}
}

func TestNewRegistrySecondaryPath(t *testing.T) {
	primary := &config.SiteConfig{
		SSHHost:  "p:22",
		Registry: &config.RegistryConfig{Mode: "fs", FSPath: "/primary/registry"},
	}
	secondary := &config.SiteConfig{
		Registry: &config.RegistryConfig{FSPath: "/secondary/registry"},
	}
	r := New(primary, secondary, "", false, sshexec.Default)
	pairs := r.PathPairs()
	if len(pairs) != 1 {
		t.Fatalf("pairs = %d, want 1", len(pairs))
	}
	if pairs[0].Src != "/primary/registry" {
		t.Errorf("Src = %q", pairs[0].Src)
	}
	if pairs[0].Dst != "/secondary/registry" {
		t.Errorf("Dst = %q", pairs[0].Dst)
	}
}

func TestNewRegistryPrimaryPathFallback(t *testing.T) {
	primary := &config.SiteConfig{
		SSHHost:  "p:22",
		Registry: &config.RegistryConfig{Mode: "fs", FSPath: "/registry"},
	}
	secondary := &config.SiteConfig{}
	r := New(primary, secondary, "", false, sshexec.Default)
	pairs := r.PathPairs()
	if len(pairs) != 1 {
		t.Fatalf("pairs = %d, want 1", len(pairs))
	}
	if pairs[0].Dst != "/registry" {
		t.Errorf("Dst should fall back to primary path: %q", pairs[0].Dst)
	}
}

func TestName(t *testing.T) {
	r := &Reconciler{}
	if r.Name() != "fs_storage" {
		t.Errorf("Name() = %q, want fs_storage", r.Name())
	}
}

// fsMockRunner implements localcmd.Runner.
type fsMockRunner struct {
	out []byte
	err error
}

func (m *fsMockRunner) Run(ctx context.Context, name string, args, env []string) ([]byte, error) {
	return m.out, m.err
}

// Metric labels are scraped continuously and often shipped to a
// third-party vendor, so no path may become one. The path belongs in the
// log line that accompanies the drift.
func TestMetricLabelsCarryNoFilesystemPath(t *testing.T) {
	src, err := os.ReadFile("reconciler.go")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(src), `WithLabelValues(r.Name()+":"+pair.Src`) {
		t.Error("filesystem path is being used as a Prometheus label value")
	}
}

type recordingRunner struct {
	name string
	args []string
}

func (m *recordingRunner) Run(_ context.Context, name string, args, _ []string) ([]byte, error) {
	m.name, m.args = name, args
	return nil, nil
}

func TestReconcileUnprivilegedRunsLocalRsyncUnderSudo(t *testing.T) {
	cfg := &config.SiteConfig{SSHHost: "p", ObjectStore: config.ObjectStoreConfig{FSPaths: []string{"/uploads"}}}
	runner := &recordingRunner{}
	r := New(cfg, &config.SiteConfig{}, "", false, sshexec.Config{}).WithRunner(runner)
	r.self = rsyncpull.Identity{UID: 998, GID: 997}
	if res := r.Reconcile(context.Background()); !res.OK {
		t.Fatalf("not OK: %s", res.Detail)
	}
	want := []string{
		"-n", "rsync",
		"-az", "--delete", "--checksum",
		"--no-devices", "--no-specials", "--chmod=Fu-s,Fg-s",
		"--copy-as=git",
		"-s",
		"-e", "setpriv --reuid=998 --regid=997 --init-groups -- ssh -o StrictHostKeyChecking=accept-new -o ConnectTimeout=30 -o ServerAliveInterval=15 -o ServerAliveCountMax=4",
		"--rsync-path", "sudo rsync",
		"p:/uploads/", "/uploads/",
	}
	if runner.name != "sudo" || !reflect.DeepEqual(runner.args, want) {
		t.Errorf("%s %q, want sudo %q", runner.name, runner.args, want)
	}
}

// A transport that cannot be executed also says "No such file or directory";
// reading that as a missing path would report success while copying nothing.
func TestReconcileTransportExecFailureIsNotAMissingPath(t *testing.T) {
	cfg := &config.SiteConfig{SSHHost: "p", ObjectStore: config.ObjectStoreConfig{FSPaths: []string{"/uploads"}}}
	r := New(cfg, &config.SiteConfig{}, "", false, sshexec.Config{}).WithRunner(&fsMockRunner{
		err: errors.New("exit 14"),
		out: []byte("rsync: [Receiver] Failed to exec setpriv: No such file or directory (2)"),
	})
	if res := r.Reconcile(context.Background()); res.OK {
		t.Errorf("expected not-OK, got %q", res.Detail)
	}
}

type argsRunner struct{ calls [][]string }

func (m *argsRunner) Run(_ context.Context, _ string, args, _ []string) ([]byte, error) {
	m.calls = append(m.calls, args)
	return nil, nil
}

// The registry data belongs to its own account, everything else to git, with
// syncctl root or not.
func TestReconcileCopiesAsTheAccountOwningThePath(t *testing.T) {
	primary := &config.SiteConfig{
		SSHHost:     "p",
		ObjectStore: config.ObjectStoreConfig{FSPaths: []string{"/uploads"}},
		Registry:    &config.RegistryConfig{Mode: "fs", FSPath: "/registry"},
	}
	for _, uid := range []int{0, 998} {
		runner := &argsRunner{}
		r := New(primary, &config.SiteConfig{}, "", false, sshexec.Config{}).WithRunner(runner)
		r.self = rsyncpull.Identity{UID: uid}
		if res := r.Reconcile(context.Background()); !res.OK {
			t.Fatalf("uid %d: %s", uid, res.Detail)
		}
		if len(runner.calls) != 2 {
			t.Fatalf("uid %d: calls = %q", uid, runner.calls)
		}
		for i, want := range []string{"--copy-as=git", "--copy-as=registry"} {
			if !slices.Contains(runner.calls[i], want) {
				t.Errorf("uid %d: call %d lacks %s: %q", uid, i, want, runner.calls[i])
			}
		}
	}
}
