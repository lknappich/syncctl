//go:build !windows

package main

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"

	"github.com/lknappich/syncctl/internal/reconciler"
)

// The local rsync runs in a session of its own, so a closed terminal would
// end only syncctl and with it the check that stops writes after a failover.
func TestClosedTerminalCancelsTheSync(t *testing.T) {
	if os.Getenv("SYNCCTL_TEST_HANGUP") == "1" {
		ctx, stop := syncContext()
		defer stop()
		fmt.Println("ready")
		select {
		case <-ctx.Done():
			fmt.Println("cancelled")
		case <-time.After(time.Second):
			fmt.Println("still running")
		}
		return
	}
	for name, tc := range map[string]struct{ shell, want string }{
		"terminal": {`exec "$0" "$@"`, "cancelled"},
		"nohup":    {`trap "" HUP; exec "$0" "$@"`, "still running"},
	} {
		t.Run(name, func(t *testing.T) {
			cmd := exec.Command("sh", "-c", tc.shell, os.Args[0], "-test.run=^TestClosedTerminalCancelsTheSync$") //nolint:gosec // G204: the test binary itself
			cmd.Env = append(os.Environ(), "SYNCCTL_TEST_HANGUP=1")
			out, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = cmd.Wait() }()
			lines := bufio.NewScanner(out)
			lines.Scan()
			if lines.Text() != "ready" {
				t.Fatalf("got %q, want ready", lines.Text())
			}
			if err := cmd.Process.Signal(syscall.SIGHUP); err != nil {
				t.Fatal(err)
			}
			lines.Scan()
			if lines.Text() != tc.want {
				t.Fatalf("got %q, want %q", lines.Text(), tc.want)
			}
		})
	}
}

type slowToStop struct{ started, release chan struct{} }

func (slowToStop) Name() string { return "slow" }

func (s slowToStop) Reconcile(context.Context) reconciler.Result {
	close(s.started)
	<-s.release
	return reconciler.Result{OK: true}
}

func TestServeStaysUntilTheRunningSyncHasEnded(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	rec := slowToStop{make(chan struct{}), make(chan struct{})}
	stop := startSweeps(ctx, cancel, reconciler.NewRunner(time.Hour, rec))
	<-rec.started
	stopped := make(chan struct{})
	go func() { stop(); close(stopped) }()
	<-ctx.Done()
	select {
	case <-stopped:
		t.Fatal("stopped while a sync was running")
	case <-time.After(100 * time.Millisecond):
	}
	close(rec.release)
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("did not stop after the sync had ended")
	}
}
