package failover

import (
	"context"
	"errors"
	"slices"
	"testing"
)

// recordingGate notes, among the remote commands, when it was closed and
// opened.
type recordingGate struct {
	f        *fakeSites
	closeErr error
}

func (g recordingGate) Close(context.Context) error {
	g.f.cmds = append(g.f.cmds, "gate close")
	return g.closeErr
}

func (g recordingGate) Open() { g.f.cmds = append(g.f.cmds, "gate open") }

func gatedController(f *fakeSites) *Controller {
	fc := drillController(f)
	fc.SetSyncGate(recordingGate{f: f})
	return fc
}

func TestPromoteStopsSyncBeforeTheFirstChangeAndKeepsItStopped(t *testing.T) {
	f := newStandby()
	if err := gatedController(f).Promote(context.Background(), "s"); err != nil {
		t.Fatal(err)
	}
	got := f.mutations()
	if len(got) < 2 || got[0] != "gate close" || got[1] != cmdStopPuma || slices.Contains(got, "gate open") {
		t.Fatalf("got %q", got)
	}
}

func TestPromoteResumesSyncOnlyWhenPostgresWasNotPromoted(t *testing.T) {
	for name, tc := range map[string]struct {
		failOn   string
		wantOpen bool
	}{
		"stop puma fails": {cmdStopPuma, true},
		"pg_ctl fails":    {"pg_ctl promote", false},
	} {
		t.Run(name, func(t *testing.T) {
			f := newStandby()
			f.failOn = tc.failOn
			if err := gatedController(f).Promote(context.Background(), "s"); err == nil {
				t.Fatal("expected an error")
			}
			if got := slices.Contains(f.mutations(), "gate open"); got != tc.wantOpen {
				t.Errorf("reopened=%t, want %t: %q", got, tc.wantOpen, f.mutations())
			}
		})
	}
}

func TestPromoteChangesNothingWhenSyncCannotBeStopped(t *testing.T) {
	f := newStandby()
	fc := drillController(f)
	fc.SetSyncGate(recordingGate{f: f, closeErr: errors.New("still running")})
	if err := fc.Promote(context.Background(), "s"); err == nil {
		t.Fatal("expected an error")
	}
	if got, want := f.mutations(), []string{"gate close", "gate open"}; !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestDryRunLeavesSyncRunning(t *testing.T) {
	f := newStandby()
	fc := gatedController(f)
	fc.dryRun = true
	if err := fc.Promote(context.Background(), "s"); err != nil {
		t.Fatal(err)
	}
	if len(f.cmds) != 0 {
		t.Fatalf("dry run did %q", f.cmds)
	}
}
