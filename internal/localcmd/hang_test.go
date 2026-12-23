package localcmd

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// rsync and git fetch spawn ssh, which keeps the output pipe open after
// its parent has been killed.
func TestTimeoutReturnsWhileAChildHoldsTheOutput(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "child.pid")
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
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err := RunWith(ctx, nil, "sh", []string{"-c", "sleep 30 & echo $! > " + pidFile + "; wait"}, nil)
	if err == nil {
		t.Fatal("expected an error from the timed out command")
	}
	if took := time.Since(start); took > 15*time.Second {
		t.Errorf("returned after %v: the child's open pipe blocked Wait", took)
	}
}

// A stopped sync must take rsync's receiver process and git's lock files
// with it, which they only do when asked to terminate rather than killed.
func TestCancelTerminatesInsteadOfKilling(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "terminated")
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	_, err := RunWith(ctx, nil, "sh", []string{"-c",
		"trap 'touch " + marker + "; exit 1' TERM; while :; do sleep 0.05; done"}, nil)
	if err == nil {
		t.Fatal("expected an error")
	}
	if _, err := os.Stat(marker); err != nil {
		t.Errorf("the command was not sent SIGTERM: %v", err)
	}
}
