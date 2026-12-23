package failover

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lknappich/syncctl/internal/config"
)

// fakeSites simulates the two hosts: it records every command and models
// the one piece of state the sequence depends on, the secondary's
// recovery status and timeline.
type fakeSites struct {
	cmds []string

	inRecovery  bool
	timeline    int
	recoverySQL int // state queries pg_ctl promote stays in recovery for; -1 means forever
	promoting   bool

	// failOn makes the first command containing the substring fail.
	failOn string
}

func newStandby() *fakeSites { return &fakeSites{inRecovery: true, timeline: 1} }

func (f *fakeSites) Output(_ context.Context, host, cmd string) ([]byte, error) {
	f.cmds = append(f.cmds, host+" "+cmd)
	if f.failOn != "" && strings.Contains(cmd, f.failOn) {
		f.failOn = ""
		return []byte("boom"), errors.New("exit status 1")
	}
	switch {
	case strings.Contains(cmd, "db_key_base"):
		return []byte("db_key_base: samekey\n"), nil
	case strings.Contains(cmd, "pg_is_in_recovery"):
		if f.promoting && f.recoverySQL >= 0 {
			if f.recoverySQL == 0 {
				f.inRecovery, f.promoting = false, false
				f.timeline++
			}
			f.recoverySQL--
		}
		if f.inRecovery {
			return []byte("standby\n"), nil
		}
		return []byte(fmt.Sprintf("%08X\n", f.timeline)), nil
	case strings.Contains(cmd, "pg_ctl promote"):
		if !f.inRecovery {
			return []byte("pg_ctl: cannot promote server; server is not in standby mode"), errors.New("exit status 1")
		}
		f.promoting = true
	}
	return nil, nil
}

func (f *fakeSites) CombinedOutput(ctx context.Context, host, cmd string) ([]byte, error) {
	return f.Output(ctx, host, cmd)
}

// changes returns the commands sent to the secondary that are not reads,
// in order, plus the state queries collapsed to "query state".
func (f *fakeSites) changes() []string {
	var out []string
	for _, c := range f.cmds {
		cmd, ok := strings.CutPrefix(c, "s.example:22 ")
		switch {
		case !ok || strings.Contains(cmd, "db_key_base"):
			continue
		case strings.Contains(cmd, "pg_is_in_recovery"):
			cmd = "query state"
			if len(out) > 0 && out[len(out)-1] == cmd {
				continue
			}
		}
		out = append(out, cmd)
	}
	return out
}

func (f *fakeSites) mutations() []string {
	return slices.DeleteFunc(f.changes(), func(c string) bool { return c == "query state" })
}

const (
	cmdStopPuma    = "sudo gitlab-ctl stop puma"
	cmdStopSidekiq = "sudo gitlab-ctl stop sidekiq"
	cmdPromote     = "sudo -u gitlab-psql /opt/gitlab/embedded/bin/pg_ctl promote -W -D /var/opt/gitlab/postgresql/data"
	cmdStart       = "sudo gitlab-ctl start"
)

func drillController(f *fakeSites) *Controller {
	fc := New(&config.Config{
		Primary: config.SiteConfig{Name: "p", ExternalURL: "http://127.0.0.1:1", SSHHost: "p.example:22"},
		Secondaries: []config.SiteConfig{{Name: "s", ExternalURL: "http://s.example", SSHHost: "s.example:22",
			Postgres: config.PostgresConfig{Port: 5432}}},
		Sync: config.SyncConfig{FailoverEnabled: true},
	}, false)
	fc.remote = f
	fc.out = &bytes.Buffer{}
	fc.primaryDown.Store(true)
	fc.promoteTimeout = 200 * time.Millisecond
	fc.promotePoll = time.Millisecond
	return fc
}

// PostgreSQL must keep running: pg_ctl promote needs a running server, and
// only what writes to the database is stopped first.
func TestPromoteCommandOrder(t *testing.T) {
	f := newStandby()
	f.recoverySQL = 3
	if err := drillController(f).Promote(context.Background(), "s"); err != nil {
		t.Fatal(err)
	}
	got := f.mutations()
	want := []string{cmdStopPuma, cmdStopSidekiq, cmdPromote,
		"sudo gitlab-ctl start sidekiq", cmdStart}
	if !slices.Equal(got, want) {
		t.Fatalf("commands:\n%q\nwant\n%q", got, want)
	}
	if f.inRecovery {
		t.Fatal("secondary still in recovery")
	}
}

// pg_ctl promote -W returns before the server has left recovery.
func TestPromoteWaitsForRecoveryToEnd(t *testing.T) {
	f := newStandby()
	f.recoverySQL = -1
	err := drillController(f).Promote(context.Background(), "s")
	if err == nil || !strings.Contains(err.Error(), "did not leave recovery") {
		t.Fatalf("err = %v", err)
	}
	got := f.mutations()
	if got[len(got)-1] != cmdPromote {
		t.Fatalf("commands ran after an unconfirmed promotion: %q", got)
	}
}

func TestPromoteFailsImmediatelyWhenPgCtlFails(t *testing.T) {
	f := newStandby()
	f.failOn = "pg_ctl promote"
	fc := drillController(f)
	fc.promoteTimeout = time.Hour
	err := fc.Promote(context.Background(), "s")
	if err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("err = %v", err)
	}
	if got := f.mutations(); got[len(got)-1] != cmdPromote {
		t.Fatalf("commands = %q", got)
	}
}

func TestPromoteDryRunRunsNothing(t *testing.T) {
	f := newStandby()
	fc := drillController(f)
	fc.dryRun = true
	var out bytes.Buffer
	fc.out = &out
	if err := fc.Promote(context.Background(), "s"); err != nil {
		t.Fatal(err)
	}
	if len(f.cmds) != 0 {
		t.Fatalf("dry run sent %q", f.cmds)
	}
	for _, step := range fc.promotionSteps(&fc.cfg.Secondaries[0]) {
		if !strings.Contains(out.String(), "[dry-run] step: "+step.name) {
			t.Errorf("dry run does not mention step %q:\n%s", step.name, out.String())
		}
	}
}

// gitlab-ctl start starts sidekiq too, so it has to be stopped afterwards.
func TestAdoptStopsSidekiqAfterStartingGitLab(t *testing.T) {
	f := newStandby()
	fc := drillController(f)
	if err := fc.AdoptAsSecondary(context.Background(), "old.example:22", "s"); err != nil {
		t.Fatal(err)
	}
	start := slices.Index(f.cmds, "old.example:22 sudo gitlab-ctl start")
	stop := slices.Index(f.cmds, "old.example:22 sudo gitlab-ctl stop sidekiq")
	if start < 0 || stop < start {
		t.Fatalf("commands = %q", f.cmds)
	}
}

// syncctl does not edit gitlab.rb, so the operator has to be told when a
// registry setting might still block pushes.
func TestPostFailoverRunbookMentionsRegistryReadOnly(t *testing.T) {
	f := newStandby()
	fc := drillController(f)
	var out bytes.Buffer
	fc.out = &out
	if err := fc.Promote(context.Background(), "s"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "registry") || !strings.Contains(out.String(), "gitlab-ctl reconfigure") {
		t.Fatalf("runbook:\n%s", out.String())
	}
}
