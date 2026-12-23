package main

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lknappich/syncctl/internal/config"
)

type stateRunner struct {
	states map[string]string // host -> state query output; missing means it fails
	stops  []string

	failFirst int // state queries that fail before states is consulted
	queries   map[string]int
	diag      string // remote message of a failed query
}

func (r *stateRunner) Output(_ context.Context, host, cmd string) ([]byte, error) {
	if strings.Contains(cmd, "pg_is_in_recovery") {
		if r.queries == nil {
			r.queries = map[string]int{}
		}
		r.queries[host]++
		if r.queries[host] <= r.failFirst {
			return nil, errors.New("exit status 255")
		}
		if s, ok := r.states[host]; ok {
			return []byte(s), nil
		}
		return nil, errors.New("exit status 1")
	}
	r.stops = append(r.stops, host)
	return nil, nil
}

// CombinedOutput of a state query is pgstate collecting the diagnosis, so it
// does not count as another attempt.
func (r *stateRunner) CombinedOutput(ctx context.Context, host, cmd string) ([]byte, error) {
	if strings.Contains(cmd, "pg_is_in_recovery") {
		return []byte(r.diag), errors.New("exit status 2")
	}
	return r.Output(ctx, host, cmd)
}

// After a failover the config still lists the promoted site as a secondary;
// restarting `serve` must not stop Sidekiq on the live primary.
func TestEnableReadOnlySkipsAPromotedSecondary(t *testing.T) {
	cfg := &config.Config{Secondaries: []config.SiteConfig{
		{Name: "standby", SSHHost: "a:22"},
		{Name: "promoted", SSHHost: "b:22"},
		{Name: "unknown", SSHHost: "c:22"},
		{Name: "promoted, then pg_upgrade", SSHHost: "d:22"}, // which resets the timeline
	}}
	r := &stateRunner{states: map[string]string{"a:22": "standby", "b:22": "00000002", "d:22": "00000001"}}
	shortStateRetry(t)
	if err := enableReadOnly(context.Background(), cfg, false, r); err != nil {
		t.Fatal(err)
	}
	// "unknown" may be the live new primary: it is left alone.
	if want := []string{"a:22"}; !slices.Equal(r.stops, want) {
		t.Fatalf("stopped on %q, want %q", r.stops, want)
	}
	if r.queries["c:22"] < 2 {
		t.Errorf("unknown state asked %d times, want retries", r.queries["c:22"])
	}
}

func shortStateRetry(t *testing.T) {
	t.Helper()
	wait, pause := stateWait, statePause
	stateWait, statePause = 50*time.Millisecond, time.Millisecond
	t.Cleanup(func() { stateWait, statePause = wait, pause })
}

func TestEnableReadOnlyRetriesAStateQueryThatFails(t *testing.T) {
	shortStateRetry(t)
	stateWait = time.Minute
	cfg := &config.Config{Secondaries: []config.SiteConfig{{Name: "s", SSHHost: "a:22"}}}
	r := &stateRunner{states: map[string]string{"a:22": "standby"}, failFirst: 3}
	if err := enableReadOnly(context.Background(), cfg, false, r); err != nil {
		t.Fatal(err)
	}
	if want := []string{"a:22"}; !slices.Equal(r.stops, want) {
		t.Fatalf("stopped on %q, want %q", r.stops, want)
	}
}

// The promoted site answers like this while it recovers from a crash.
func TestEnableReadOnlyLeavesASiteWithHotStandbyOffAlone(t *testing.T) {
	shortStateRetry(t)
	cfg := &config.Config{Secondaries: []config.SiteConfig{{Name: "s", SSHHost: "a:22"}}}
	r := &stateRunner{diag: "DETAIL:  Hot standby mode is disabled."}
	if err := enableReadOnly(context.Background(), cfg, false, r); err != nil {
		t.Fatal(err)
	}
	if len(r.stops) != 0 || r.queries["a:22"] < 2 {
		t.Fatalf("stopped on %q after %d queries, want none after retries", r.stops, r.queries["a:22"])
	}
}
