package rsyncpull

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const sshCmd = "ssh -o StrictHostKeyChecking=yes -o UserKnownHostsFile=/etc/syncctl/known_hosts -p 2222"

func spec() Spec {
	return Spec{SSHCommand: sshCmd, Destination: "git@primary", Source: "/src", Target: "/dst"}
}

var unprivileged = Identity{UID: 998, GID: 997, Home: "/var/lib/syncctl"}

// argv is the whole command line; transport is the expected -e value.
func argv(transport string, extra ...string) []string {
	args := []string{
		"-az", "--delete", "--checksum",
		"--no-devices", "--no-specials", "--chmod=Fu-s,Fg-s",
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

func TestSelfDescribesCurrentProcess(t *testing.T) {
	t.Setenv("HOME", "/h")
	t.Setenv("SSH_AUTH_SOCK", "/s")
	want := Identity{UID: os.Geteuid(), GID: os.Getegid(), Home: "/h", AuthSock: "/s"}
	if got := Self(); got != want {
		t.Errorf("Self() = %+v, want %+v", got, want)
	}
}
