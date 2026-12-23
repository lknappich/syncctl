package sshexec

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// fakeSSH puts a shell script named ssh first on PATH. It starts a child
// that keeps the inherited output pipes open, as the `ssh -W` process of
// a ProxyJump does when its parent is killed.
func fakeSSH(t *testing.T, then string) {
	t.Helper()
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "child.pid")
	script := "#!/bin/sh\nsleep 30 &\necho $! > '" + pidFile + "'\n" + then + "\n"
	if err := os.WriteFile(filepath.Join(dir, "ssh"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Cleanup(func() {
		raw, err := os.ReadFile(pidFile)
		if err != nil {
			return
		}
		if pid, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil {
			if p, err := os.FindProcess(pid); err == nil {
				_ = p.Kill()
			}
		}
	})
}

func TestTimeoutReturnsWhileAChildHoldsTheOutput(t *testing.T) {
	calls := map[string]func(context.Context) error{
		"combined": func(ctx context.Context) error {
			_, err := Config{}.CombinedOutput(ctx, "example.com", "true")
			return err
		},
		"output": func(ctx context.Context) error {
			_, err := Config{}.Output(ctx, "example.com", "true")
			return err
		},
		"stdin": func(ctx context.Context) error {
			_, err := Config{}.CombinedOutputStdin(ctx, "example.com", "true", strings.NewReader("x"))
			return err
		},
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			fakeSSH(t, "wait")
			ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
			defer cancel()

			start := time.Now()
			if err := call(ctx); err == nil {
				t.Fatal("expected an error from the timed out command")
			}
			if took := time.Since(start); took > 15*time.Second {
				t.Errorf("returned after %v: the child's open pipe blocked Wait", took)
			}
		})
	}
}

// A ControlPersist master keeps stderr open after a successful command.
func TestSuccessIsKeptWhenAChildStillHoldsTheOutput(t *testing.T) {
	fakeSSH(t, "echo done")

	out, err := Config{}.CombinedOutput(t.Context(), "example.com", "true")
	if err != nil || string(out) != "done\n" {
		t.Errorf("CombinedOutput = %q, %v", out, err)
	}
	out, err = Config{}.Output(t.Context(), "example.com", "true")
	if err != nil || string(out) != "done\n" {
		t.Errorf("Output = %q, %v", out, err)
	}
}

func TestEverySSHInvocationHasTimeouts(t *testing.T) {
	cmd, err := Config{}.Command(t.Context(), "example.com", "true")
	if err != nil {
		t.Fatal(err)
	}
	transport, err := Config{}.SSHString("example.com")
	if err != nil {
		t.Fatal(err)
	}
	for _, opt := range []string{"-o ConnectTimeout=30", "-o ServerAliveInterval=15", "-o ServerAliveCountMax=4"} {
		if !strings.Contains(strings.Join(cmd.Args, " "), opt) {
			t.Errorf("command lacks %q: %v", opt, cmd.Args)
		}
		if !strings.Contains(transport, opt) {
			t.Errorf("rsync/git transport lacks %q: %s", opt, transport)
		}
	}
}
