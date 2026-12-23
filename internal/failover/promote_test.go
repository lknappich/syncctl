package failover

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lknappich/syncctl/internal/config"
	"github.com/lknappich/syncctl/internal/versionparity"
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

	// The old primary's answer to the state query; empty means that its
	// PostgreSQL is stopped.
	oldPrimary string
	// What the process check prints there; empty means no postgres process.
	oldProcess string
	// The same for a pg_basebackup.
	oldBackup string
	// What the old primary's data directory holds.
	oldPGData string

	// Installed GitLab version per host, and PostgreSQL version per
	// database host; unset means the same on both sites.
	gitlab, postgres map[string]string

	// db_key_base per host; unset means the same on both sites.
	dbKey map[string]string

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
	case strings.Contains(cmd, "version-manifest"):
		if v := f.gitlab[host]; v != "" {
			return []byte(v), nil
		}
		return []byte("gitlab-ce 18.5.1\n"), nil
	case strings.Contains(cmd, "db_key_base"):
		if v := f.dbKey[host]; v != "" {
			return []byte("db_key_base: " + v + "\n"), nil
		}
		return []byte("db_key_base: samekey\n"), nil
	case strings.Contains(cmd, "pgrep") && strings.Contains(cmd, "pg_basebackup"):
		return []byte(cmp.Or(f.oldBackup, "1") + "\n"), nil
	case strings.Contains(cmd, "sudo ls -A"):
		return []byte(f.oldPGData), nil
	case strings.Contains(cmd, "pgrep"):
		return []byte(cmp.Or(f.oldProcess, "1") + "\n"), nil
	case strings.Contains(cmd, "pg_is_in_recovery") && host != "s.example:22":
		if f.oldPrimary == "" {
			return []byte("psql: error: connection to server on socket \"/var/opt/gitlab/postgresql/.s.PGSQL.5432\" failed: " +
				"No such file or directory\n\tIs the server running locally and accepting connections on that socket?"), errors.New("exit status 2")
		}
		if f.oldPrimary == "standby" || len(f.oldPrimary) == 8 {
			return []byte(f.oldPrimary), nil
		}
		return []byte(f.oldPrimary), errors.New("exit status 2")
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

// changes returns the commands that are not parity reads, in order, plus the
// state queries collapsed to "query state". A command sent to any host but
// the secondary keeps the host in front, so it cannot go unnoticed.
func (f *fakeSites) changes() []string {
	var out []string
	for _, c := range f.cmds {
		cmd := strings.TrimPrefix(c, "s.example:22 ")
		switch {
		case strings.Contains(cmd, "db_key_base") || strings.Contains(cmd, "version-manifest"):
			continue
		case strings.Contains(cmd, "pg_is_in_recovery"), strings.Contains(cmd, "pgrep"):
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
	fc.cfg.Primary.Postgres.Host, fc.cfg.Secondaries[0].Postgres.Host = "p.db", "s.db"
	fc.openDB = func(_ context.Context, pg config.PostgresConfig) (versionparity.Querier, func(), error) {
		v := f.postgres[pg.Host]
		if v == "" {
			v = "160004"
		}
		return versionRow(v), func() {}, nil
	}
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
	f := &fakeSites{timeline: 2} // s has been promoted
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

// A run that fails before the promotion is completed by repeating it; one
// that fails after it needs --resume, and says so.
func TestPromoteResumesAfterAFailureAtEachStep(t *testing.T) {
	for _, tc := range []struct {
		failOn   string
		promoted bool // whether the first run got past the promotion
	}{
		{"pg_is_in_recovery", false},
		{"stop puma", false},
		{"stop sidekiq", false},
		{"pg_ctl promote", false},
		{"start sidekiq", true},
		{cmdStart, true},
	} {
		t.Run(tc.failOn, func(t *testing.T) {
			f := newStandby()
			f.failOn = tc.failOn
			fc := drillController(f)
			err := fc.Promote(context.Background(), "s")
			if err == nil {
				t.Fatal("first run: expected a failure")
			}
			if tc.promoted {
				const next = "syncctl failover --secondary s --yes --resume"
				if !strings.Contains(err.Error(), next) {
					t.Fatalf("error does not name %q: %v", next, err)
				}
				fc.SetResume(true)
			}
			f.cmds = nil
			if err := fc.Promote(context.Background(), "s"); err != nil {
				t.Fatalf("second run: %v", err)
			}
			got := f.mutations()
			if f.inRecovery || f.timeline != 2 || got[len(got)-1] != cmdStart {
				t.Fatalf("not promoted and started: %+v, %q", f, got)
			}
		})
	}
}

// Running again on a site that is already serving must not stop anything.
func TestResumeOfAPromotedSecondaryStopsNothingAndDoesNotPromote(t *testing.T) {
	f := &fakeSites{timeline: 2}
	fc := drillController(f)
	fc.SetResume(true)
	if err := fc.Promote(context.Background(), "s"); err != nil {
		t.Fatal(err)
	}
	want := []string{"sudo gitlab-ctl start sidekiq", cmdStart}
	if got := f.mutations(); !slices.Equal(got, want) {
		t.Fatalf("commands = %q, want %q", got, want)
	}
}

// After A->B and a failback to A, B can still run standalone on timeline 2
// with stale data. Nothing distinguishes it from a half-finished failover, so
// only the operator can say which it is.
func TestPromoteRefusesAWritableSecondaryWithoutResume(t *testing.T) {
	for name, force := range map[string]bool{"plain": false, "with --force": true} {
		t.Run(name, func(t *testing.T) {
			f := &fakeSites{timeline: 2}
			fc := drillController(f)
			fc.SetForce(force)
			err := fc.Promote(context.Background(), "s")
			want := "syncctl failover --secondary s --yes --resume"
			if force {
				want = "syncctl failover --secondary s --yes --force --resume"
			}
			if err == nil || !strings.Contains(err.Error(), "not in recovery") || !strings.Contains(err.Error(), want) {
				t.Fatalf("err = %v", err)
			}
			if got := f.mutations(); len(got) != 0 {
				t.Fatalf("changed %q", got)
			}
		})
	}
}

func TestAutoFailoverRefusesAWritableSecondary(t *testing.T) {
	f := &fakeSites{timeline: 2}
	fc := drillController(f)
	fc.autoPromote(context.Background())
	if got := f.mutations(); len(got) != 0 {
		t.Fatalf("changed %q", got)
	}
	if fc.promotion.Load() != promotionFailed {
		t.Fatalf("promotion state = %d, want failed", fc.promotion.Load())
	}
}

// Not in recovery on timeline 1 is a server that never was a replica, for
// example one that `pg setup` has not run on. --resume does not accept it.
func TestPromoteRefusesAServerThatWasNeverAStandby(t *testing.T) {
	for _, resume := range []bool{false, true} {
		f := &fakeSites{timeline: 1}
		fc := drillController(f)
		fc.SetResume(resume)
		err := fc.Promote(context.Background(), "s")
		if err == nil || !strings.Contains(err.Error(), "never") {
			t.Fatalf("resume=%t: err = %v", resume, err)
		}
		if got := f.mutations(); len(got) != 0 {
			t.Fatalf("resume=%t: changed %q", resume, got)
		}
	}
}

func TestPreconditionFailureChangesNothing(t *testing.T) {
	for name, breakIt := range map[string]func(*fakeSites, *Controller){
		"primary still up": func(_ *fakeSites, fc *Controller) {
			fc.primaryDown.Store(false)
			fc.healthURLs = nil
		},
		"secondary postgres unreadable": func(f *fakeSites, _ *Controller) { f.failOn = "pg_is_in_recovery" },
		"db_key_base mismatch": func(f *fakeSites, _ *Controller) {
			f.dbKey = map[string]string{"s.example:22": "otherkey"}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newStandby()
			fc := drillController(f)
			breakIt(f, fc)
			if err := fc.Promote(context.Background(), "s"); err == nil {
				t.Fatal("expected an error")
			}
			if got := f.mutations(); len(got) != 0 {
				t.Fatalf("changed %q", got)
			}
		})
	}
}

// hangingPrimary accepts the SSH connection and never answers, as a half-dead
// host does.
type hangingPrimary struct{ *fakeSites }

func (h hangingPrimary) Output(ctx context.Context, host, cmd string) ([]byte, error) {
	if host == "p.example:22" {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return h.fakeSites.Output(ctx, host, cmd)
}

func (h hangingPrimary) CombinedOutput(ctx context.Context, host, cmd string) ([]byte, error) {
	return h.Output(ctx, host, cmd)
}

// A primary that hangs must not use up the time the promotion itself needs.
func TestPromoteDoesNotWaitForeverForAHangingPrimary(t *testing.T) {
	f := newStandby()
	fc := drillController(f)
	fc.remote = hangingPrimary{f}
	fc.parityTimeout = 20 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := fc.Promote(ctx, "s"); err != nil {
		t.Fatal(err)
	}
	if ctx.Err() != nil {
		t.Fatal("the hanging primary used up the whole deadline")
	}
	if f.inRecovery {
		t.Fatal("not promoted")
	}
}

// An unreachable primary must never block the failover it causes.
func TestPromoteContinuesWhenThePrimaryIsUnreachable(t *testing.T) {
	f := newStandby()
	fc := drillController(f)
	fc.cfg.Primary.SSHHost = "gone.example:22"
	fc.remote = unreachable{f, "gone.example:22"}
	if err := fc.Promote(context.Background(), "s"); err != nil {
		t.Fatal(err)
	}
}

type unreachable struct {
	*fakeSites
	host string
}

func (u unreachable) Output(ctx context.Context, host, cmd string) ([]byte, error) {
	if host == u.host {
		return nil, errors.New("connect: no route to host")
	}
	return u.fakeSites.Output(ctx, host, cmd)
}

func (u unreachable) CombinedOutput(ctx context.Context, host, cmd string) ([]byte, error) {
	return u.Output(ctx, host, cmd)
}

type versionRow string

func (v versionRow) QueryRow(context.Context, string, ...any) versionparity.Row { return v }

func (v versionRow) Scan(dest ...any) error {
	*(dest[0].(*string)) = string(v)
	return nil
}

func TestPromoteBlocksOnAProvenVersionMismatch(t *testing.T) {
	for name, tc := range map[string]struct {
		breakIt func(*fakeSites)
		want    string
	}{
		"gitlab minor": {func(f *fakeSites) { f.gitlab = map[string]string{"s.example:22": "gitlab-ce 18.4.1"} }, "GitLab version mismatch"},
		"gitlab major": {func(f *fakeSites) { f.gitlab = map[string]string{"s.example:22": "gitlab-ce 17.5.1"} }, "GitLab version mismatch"},
		"postgres":     {func(f *fakeSites) { f.postgres = map[string]string{"s.db": "150008"} }, "PostgreSQL major version mismatch"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newStandby()
			tc.breakIt(f)
			fc := drillController(f)
			fc.SetForce(true)
			err := fc.Promote(context.Background(), "s")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v", err)
			}
			if got := f.mutations(); len(got) != 0 {
				t.Fatalf("changed %q", got)
			}
		})
	}
}

// Only a proven mismatch blocks: the primary is normally dead.
func TestPromoteContinuesWhenVersionsCannotBeCompared(t *testing.T) {
	for name, breakIt := range map[string]func(*fakeSites, *Controller){
		"patch differs": func(f *fakeSites, _ *Controller) {
			f.gitlab = map[string]string{"s.example:22": "gitlab-ce 18.5.2"}
		},
		"primary manifest unreadable": func(f *fakeSites, _ *Controller) {
			f.gitlab = map[string]string{"p.example:22": "no such file"}
		},
		"primary database unreachable": func(_ *fakeSites, fc *Controller) {
			open := fc.openDB
			fc.openDB = func(ctx context.Context, pg config.PostgresConfig) (versionparity.Querier, func(), error) {
				if pg.Host == "p.db" {
					return nil, nil, errors.New("connection refused")
				}
				return open(ctx, pg)
			}
		},
		"no primary ssh_host": func(_ *fakeSites, fc *Controller) { fc.cfg.Primary.SSHHost = "" },
	} {
		t.Run(name, func(t *testing.T) {
			f := newStandby()
			fc := drillController(f)
			breakIt(f, fc)
			if err := fc.Promote(context.Background(), "s"); err != nil {
				t.Fatal(err)
			}
			if f.inRecovery {
				t.Fatal("not promoted")
			}
		})
	}
}

func TestChangesReportsCommandsToOtherHosts(t *testing.T) {
	f := &fakeSites{cmds: []string{"p.example:22 sudo gitlab-ctl stop", "s.example:22 " + cmdStart}}
	if got, want := f.mutations(), []string{"p.example:22 sudo gitlab-ctl stop", cmdStart}; !slices.Equal(got, want) {
		t.Fatalf("mutations = %q, want %q", got, want)
	}
}
