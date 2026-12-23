//go:build !windows

package localcmd

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// sudo forwards SIGTERM to its command but cannot forward SIGKILL, which
// would leave a root rsync running after the context is cancelled. It also
// ignores signals from its own process group.
func TestCancelSendsSIGTERMToSudoInItsOwnGroup(t *testing.T) {
	dir := t.TempDir()
	started, stopped := filepath.Join(dir, "started"), filepath.Join(dir, "stopped")
	script := `#!/bin/sh
trap 'ps -o pgid= -p $$ | tr -d " " > "$2"; exit 0' TERM
echo $$ > "$1"
while :; do sleep 0.05; done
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
		_, _ = Default.Run(ctx, "sudo", []string{started, stopped}, nil)
	}()

	var pid []byte
	for deadline := time.Now().Add(5 * time.Second); len(pid) == 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("fake sudo did not start")
		}
		pid, _ = os.ReadFile(started) //nolint:gosec // G304: path inside t.TempDir
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
	pgid, err := os.ReadFile(stopped) //nolint:gosec // G304: path inside t.TempDir
	if err != nil {
		t.Fatalf("fake sudo received no SIGTERM: %v", err)
	}
	if string(pgid) != string(pid) {
		t.Errorf("sudo pgid = %q, want its own pid %q", pgid, pid)
	}
}
