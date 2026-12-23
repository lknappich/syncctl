package rsyncpull

import (
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

const sshCmd = "ssh -o StrictHostKeyChecking=yes -o UserKnownHostsFile=/etc/syncctl/known_hosts -p 2222"

func spec() Spec {
	return Spec{SSHCommand: sshCmd, Destination: "git@primary", Source: "/src", Target: "/dst", Owner: "git"}
}

var unprivileged = Identity{UID: 998, GID: 997, Home: "/var/lib/syncctl"}

// argv is the whole command line; transport is the expected -e value.
func argv(transport string, extra ...string) []string {
	args := []string{
		"-az", "--delete", "--checksum",
		"--no-devices", "--no-specials", "--chmod=Fu-s,Fg-s",
		"--copy-as=git",
		"-s",
		"-e", transport,
		"--rsync-path", "sudo rsync",
	}
	args = append(args, extra...)
	return append(args, "git@primary:/src/", "/dst/")
}

func build(t *testing.T, self Identity, s Spec) (string, []string) {
	t.Helper()
	name, args, err := self.Command(s)
	if err != nil {
		t.Fatalf("Command: %v", err)
	}
	return name, args
}

func TestCommandAsRootRunsRsyncDirectly(t *testing.T) {
	name, args := build(t, Identity{UID: 0, GID: 0, Home: "/root", AuthSock: "/tmp/agent"}, spec())
	if name != "rsync" {
		t.Errorf("name = %q, want rsync", name)
	}
	if want := argv(sshCmd); !reflect.DeepEqual(args, want) {
		t.Errorf("args =\n%q\nwant\n%q", args, want)
	}
}

// An account can write its own files, so it needs no sudo rule for them.
func TestCommandAsTheOwnerNeedsNoSudo(t *testing.T) {
	s := spec()
	name, args := build(t, Identity{Name: s.Owner, UID: 998, GID: 997, Home: "/h"}, s)
	if name != "rsync" || slices.ContainsFunc(args, func(a string) bool { return strings.HasPrefix(a, "--copy-as") }) {
		t.Errorf("got %s %q, want a plain rsync", name, args)
	}
	if i := slices.Index(args, "-e"); args[i+1] != s.SSHCommand {
		t.Errorf("transport = %q, want %q", args[i+1], s.SSHCommand)
	}
}

func TestCommandUnprivilegedElevatesReceiverAndDropsTransport(t *testing.T) {
	name, args := build(t, unprivileged, spec())
	if name != "sudo" {
		t.Errorf("name = %q, want sudo", name)
	}
	transport := "setpriv --reuid=998 --regid=997 --init-groups -- env HOME=/var/lib/syncctl " + sshCmd
	want := append([]string{"-n", "rsync"}, argv(transport)...)
	if !reflect.DeepEqual(args, want) {
		t.Errorf("args =\n%q\nwant\n%q", args, want)
	}
}

func TestCommandKeepsAgentSocket(t *testing.T) {
	self := unprivileged
	self.AuthSock = "/run/user/998/agent"
	_, args := build(t, self, spec())
	want := "env HOME=/var/lib/syncctl SSH_AUTH_SOCK=/run/user/998/agent ssh "
	if !strings.Contains(strings.Join(args, " "), want) {
		t.Errorf("args %q lack %q", args, want)
	}
}

func TestCommandOmitsEnvWhenNothingToCarry(t *testing.T) {
	_, args := build(t, Identity{UID: 998, GID: 997}, spec())
	want := "setpriv --reuid=998 --regid=997 --init-groups -- " + sshCmd
	for _, a := range args {
		if a == want {
			return
		}
	}
	t.Errorf("args %q lack transport %q", args, want)
}

func TestCommandDryRun(t *testing.T) {
	s := spec()
	s.DryRun = true
	name, args := build(t, unprivileged, s)
	transport := "setpriv --reuid=998 --regid=997 --init-groups -- env HOME=/var/lib/syncctl " + sshCmd
	want := append([]string{"-n", "rsync"}, argv(transport, "--dry-run")...)
	if name != "sudo" || !reflect.DeepEqual(args, want) {
		t.Errorf("%s %q, want sudo %q", name, args, want)
	}
}

// The receiver runs as root with --delete, so a missing or root-directory
// path must never reach rsync.
func TestCommandRefusesUnsafePaths(t *testing.T) {
	for _, bad := range []string{"", "/", "//", "/srv/..", "relative/dir"} {
		for _, field := range []string{"source", "target"} {
			s := spec()
			if field == "source" {
				s.Source = bad
			} else {
				s.Target = bad
			}
			if _, args, err := unprivileged.Command(s); err == nil {
				t.Errorf("%s %q accepted: %q", field, bad, args)
			}
		}
	}
}

// rsync splits the -e value itself, so check the quoting against the real
// parser: a fake transport replaces setpriv and records what it received.
func TestTransportSurvivesRsyncSplitting(t *testing.T) {
	rsync, err := exec.LookPath("rsync")
	if err != nil {
		t.Skip("rsync not installed")
	}
	dir := t.TempDir()
	fake := filepath.Join(dir, "setpriv")
	out := filepath.Join(dir, "argv")
	script := "#!/bin/sh\nfor a in \"$@\"; do printf '%s\\n' \"$a\"; done > \"$FAKE_OUT\"\nexit 1\n"
	if err := os.WriteFile(fake, []byte(script), 0o700); err != nil { //nolint:gosec // G306: the fake must be executable
		t.Fatal(err)
	}
	self := Identity{UID: 998, GID: 997, Home: `/home/sync ctl/o'neil "x"\y`, AuthSock: "/run/a b"}
	s := spec()
	s.Target = filepath.Join(dir, "with space")
	_, args := build(t, self, s)
	args = args[2:] // drop "-n rsync": never call sudo from a test
	for i := range args {
		if args[i] == "-e" {
			args[i+1] = fake + strings.TrimPrefix(args[i+1], "setpriv")
		}
		// Only the parsing is under test, and an unprivileged rsync that
		// fails to switch users could kill the fake before it has written.
		if strings.HasPrefix(args[i], "--copy-as=") {
			args[i] = "--stats"
		}
	}
	cmd := exec.CommandContext(t.Context(), rsync, args...) //nolint:gosec // G204: test-controlled argv
	cmd.Env = append(os.Environ(), "FAKE_OUT="+out)
	combined, _ := cmd.CombinedOutput()
	got, err := os.ReadFile(out) //nolint:gosec // G304: path inside t.TempDir
	if err != nil {
		t.Fatalf("transport not run: %v\n%s", err, combined)
	}
	want := []string{
		"--reuid=998", "--regid=997", "--init-groups", "--",
		"env", "HOME=" + self.Home, "SSH_AUTH_SOCK=/run/a b",
		"ssh", "-o", "StrictHostKeyChecking=yes", "-o", "UserKnownHostsFile=/etc/syncctl/known_hosts", "-p", "2222",
		"-l", "git", "primary", "sudo rsync", "--server",
	}
	lines := strings.Split(strings.TrimSpace(string(got)), "\n")
	if len(lines) < len(want) || !reflect.DeepEqual(lines[:len(want)], want) {
		t.Errorf("transport argv =\n%q\nwant prefix\n%q", lines, want)
	}
}

// Root must never do the copying: whoever owns a parent of the target could
// otherwise swap in a symlink and have root delete and write through it.
func TestCommandRefusesToCopyAsRoot(t *testing.T) {
	for _, owner := range []string{"", "root", "root:root", "0", "0:0", "git:root", "git:0"} {
		s := spec()
		s.Owner = owner
		for _, id := range []Identity{unprivileged, {UID: 0}} {
			if _, args, err := id.Command(s); err == nil {
				t.Errorf("owner %q accepted for uid %d: %q", owner, id.UID, args)
			}
		}
	}
}

// --copy-as is only usable here if rsync starts the transport before it
// switches users: the transport has to drop from root to syncctl, which the
// target account could not do. A transport that serves the files locally makes
// the real rsync get that far; an unprivileged run then fails at the switch,
// after the transport ran and before anything is written.
func TestRsyncStartsTransportBeforeSwitchingUser(t *testing.T) {
	rsync, err := exec.LookPath("rsync")
	if err != nil {
		t.Skip("rsync not installed")
	}
	if os.Geteuid() == 0 {
		t.Skip("needs a user that cannot switch accounts")
	}
	dir := t.TempDir()
	src, dst, ran := filepath.Join(dir, "src"), filepath.Join(dir, "dst"), filepath.Join(dir, "ran")
	transport := filepath.Join(dir, "transport")
	script := "#!/bin/sh\n: > \"$TRANSPORT_RAN\"\nwhile [ \"$1\" != rsync ]; do shift; done\nexec \"$@\"\n"
	if err := os.WriteFile(transport, []byte(script), 0o700); err != nil { //nolint:gosec // G306: the fake must be executable
		t.Fatal(err)
	}
	for _, d := range []string{src, dst} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(src, "f"), []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}

	s := Spec{SSHCommand: transport, Destination: "h", Source: src, Target: dst, Owner: "nobody"}
	_, args := build(t, Identity{UID: 0}, s)
	for i := range args {
		if args[i] == "--rsync-path" {
			args[i+1] = "rsync" // no sudo from a test
		}
	}
	cmd := exec.CommandContext(t.Context(), rsync, args...) //nolint:gosec // G204: test-controlled argv
	cmd.Env = append(os.Environ(), "TRANSPORT_RAN="+ran)
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "failed: Operation not permitted") {
		t.Fatalf("want the user switch to fail, got %v:\n%s", err, out)
	}
	if _, err := os.Stat(ran); err != nil {
		t.Errorf("transport did not run before the user switch: %v", err)
	}
	if entries, err := os.ReadDir(dst); err != nil || len(entries) != 0 {
		t.Errorf("target written despite the failed switch: %v %v", entries, err)
	}
}

func TestSelfDescribesCurrentProcess(t *testing.T) {
	t.Setenv("HOME", "/h")
	t.Setenv("SSH_AUTH_SOCK", "/s")
	want := Identity{UID: os.Geteuid(), GID: os.Getegid(), Home: "/h", AuthSock: "/s"}
	if u, err := user.Current(); err == nil {
		want.Name = u.Username
	}
	if got := Self(); got != want {
		t.Errorf("Self() = %+v, want %+v", got, want)
	}
}
