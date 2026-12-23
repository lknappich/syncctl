package failover

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
)

// revivingPrimary answers the health check made directly before the first
// change, although it was declared down earlier.
func revivingPrimary(f *fakeSites) (*Controller, *int) {
	fc := drillController(f)
	fails, checkedAfter := 0, 0
	fc.healthFailures = func(context.Context) int {
		checkedAfter = len(f.cmds)
		return fails
	}
	return fc, &checkedAfter
}

func TestPromoteAbortsWhenThePrimaryComesBack(t *testing.T) {
	f := newStandby()
	fc, checkedAfter := revivingPrimary(f)
	err := fc.Promote(context.Background(), "s")
	if !errors.Is(err, errPrimaryAnswers) || !strings.Contains(err.Error(), "--force") {
		t.Fatalf("err = %v", err)
	}
	if got := f.mutations(); len(got) != 0 {
		t.Fatalf("changed %q", got)
	}
	// Only the state query may follow the parity checks before the poll.
	if *checkedAfter == 0 || !strings.Contains(f.cmds[*checkedAfter-1], "pg_is_in_recovery") {
		t.Errorf("health poll not directly before the first change: after %d of %q", *checkedAfter, f.cmds)
	}
	if fc.primaryDown.Load() {
		t.Error("primary still cached as down")
	}
}

func TestPromoteWithForceDoesNotPollAgain(t *testing.T) {
	f := newStandby()
	fc, checkedAfter := revivingPrimary(f)
	fc.SetForce(true)
	if err := fc.Promote(context.Background(), "s"); err != nil {
		t.Fatal(err)
	}
	if *checkedAfter != 0 || !slices.Contains(f.mutations(), cmdPromote) {
		t.Errorf("polled=%d, commands %q", *checkedAfter, f.mutations())
	}
}

// The abort must not latch auto-failover: the next outage may start before
// any tick saw the primary healthy.
func TestAutoFailoverReactsAgainAfterAbortingForARevivedPrimary(t *testing.T) {
	f := newStandby()
	fc := drillController(f)
	fails := 0
	fc.healthFailures = func(context.Context) int { return fails }
	fc.autoFailover = true
	fc.consecutiveFails.Store(7)
	fc.autoPromote(context.Background())
	if got := f.mutations(); len(got) != 0 {
		t.Fatalf("changed %q", got)
	}
	if fc.promotion.Load() != promotionIdle || fc.consecutiveFails.Load() != 0 {
		t.Fatalf("promotion=%d consecutive=%d, want a fresh start", fc.promotion.Load(), fc.consecutiveFails.Load())
	}

	fails = 1
	fc.check(context.Background())
	fc.check(context.Background())
	if got := f.mutations(); len(got) != 0 {
		t.Fatalf("promoted after two failed checks: %q", got)
	}
	// The third failed check promotes; the poll before stopping puma
	// still sees the primary down.
	fc.check(context.Background())
	if !slices.Contains(f.mutations(), cmdPromote) {
		t.Fatalf("no promotion on the later outage: %q", f.mutations())
	}
}
