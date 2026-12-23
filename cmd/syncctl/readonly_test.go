package main

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/lknappich/syncctl/internal/config"
)

type stateRunner struct {
	states map[string]string // host -> state query output; missing means it fails
	stops  []string
}

func (r *stateRunner) Output(_ context.Context, host, cmd string) ([]byte, error) {
	if strings.Contains(cmd, "pg_is_in_recovery") {
		if s, ok := r.states[host]; ok {
			return []byte(s), nil
		}
		return nil, errors.New("exit status 1")
	}
	r.stops = append(r.stops, host)
	return nil, nil
}

func (r *stateRunner) CombinedOutput(ctx context.Context, host, cmd string) ([]byte, error) {
	return r.Output(ctx, host, cmd)
}

// After a failover the config still lists the promoted site as a secondary;
// restarting `serve` must not stop Sidekiq on the live primary.
func TestEnableReadOnlySkipsAPromotedSecondary(t *testing.T) {
	cfg := &config.Config{Secondaries: []config.SiteConfig{
		{Name: "standby", SSHHost: "a:22"},
		{Name: "promoted", SSHHost: "b:22"},
		{Name: "unknown", SSHHost: "c:22"},
	}}
	r := &stateRunner{states: map[string]string{"a:22": "standby", "b:22": "00000002"}}
	if err := enableReadOnly(context.Background(), cfg, false, r); err != nil {
		t.Fatal(err)
	}
	if want := []string{"a:22", "c:22"}; !slices.Equal(r.stops, want) {
		t.Fatalf("stopped on %q, want %q", r.stops, want)
	}
}
