//go:build !windows

package localcmd

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// rsync leaves its ssh behind when sudo passes it a SIGTERM. The fake sudo
// ends only once its child has, so the signal must reach the child itself.
func TestCancelReachesTheCommandBehindSudo(t *testing.T) {
	dir := t.TempDir()
	started := filepath.Join(dir, "started")
	script := `#!/bin/sh
trap : TERM
sleep 60 &
echo "$$ $(ps -o sid= -p $$)" > "$1.tmp" && mv "$1.tmp" "$1"
while kill -0 $! 2>/dev/null; do wait $!; done
`
	if err := os.WriteFile(filepath.Join(dir, "sudo"), []byte(script), 0o700); err != nil { //nolint:gosec // G306: the fake must be executable
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = Default.Run(ctx, "sudo", []string{started}, nil)
	}()

	var ids []string
	for deadline := time.Now().Add(5 * time.Second); len(ids) == 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("fake sudo did not start")
		}
		out, _ := os.ReadFile(started) //nolint:gosec // G304: path inside t.TempDir
		ids = strings.Fields(string(out))
	}
	if len(ids) != 2 || ids[0] != ids[1] {
		t.Errorf("sudo pid and session = %q, want a session of its own", ids)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
}

// Some sudo versions give up the caller's real uid. Until sudo has started
// the command as another account, no process in the group may be signalled.
func TestCancelIsRepeatedWhileNotPermitted(t *testing.T) {
	refusals := 3
	kill = func(pid int, sig syscall.Signal) error {
		if refusals--; refusals >= 0 {
			return syscall.EPERM
		}
		return syscall.Kill(pid, sig)
	}
	t.Cleanup(func() { kill = syscall.Kill })

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sleep", "20")
	cancelSudo(cmd)
	start := time.Now()
	if err := cmd.Run(); err == nil || time.Since(start) > 5*time.Second {
		t.Fatalf("err = %v after %s, want the command ended by the repeated signal", err, time.Since(start))
	}
}

func TestCancelGivesUpOnceTheCommandHasEnded(t *testing.T) {
	kill = func(int, syscall.Signal) error { return syscall.EPERM }
	t.Cleanup(func() { kill = syscall.Kill })

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sleep", "0.5")
	cancelSudo(cmd)
	done := make(chan error, 1)
	go func() { done <- cmd.Run() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("err = %v, want the command's own success", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after the command had ended")
	}
}
