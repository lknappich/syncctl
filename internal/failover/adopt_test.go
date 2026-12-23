package failover

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/lknappich/syncctl/internal/config"
)

// adopt-as-secondary stops the old primary and can wipe its data, which is
// the only good copy unless the new primary really was promoted.
func TestAdoptRefusesUnlessTheNewPrimaryIsPromoted(t *testing.T) {
	for name, tc := range map[string]struct {
		sites *fakeSites
		want  string
	}{
		"still a standby":  {&fakeSites{inRecovery: true, timeline: 1}, "still in recovery"},
		"never a replica":  {&fakeSites{timeline: 1}, "never promoted"},
		"state unreadable": {&fakeSites{timeline: 2, failOn: "pg_is_in_recovery"}, "query PostgreSQL state"},
	} {
		t.Run(name, func(t *testing.T) {
			fc := drillController(tc.sites)
			fc.SetWipePGData(true)
			err := fc.AdoptAsSecondary(context.Background(), "p.example:22", "s")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
			// Not even the passfile cleanup may run on the old primary.
			if got := tc.sites.mutations(); len(got) != 0 {
				t.Fatalf("changed %q", got)
			}
		})
	}
}

func TestAdoptAsksTheNewPrimaryFirst(t *testing.T) {
	f := &fakeSites{timeline: 2}
	if err := drillController(f).AdoptAsSecondary(context.Background(), "p.example:22", "s"); err != nil {
		t.Fatal(err)
	}
	if len(f.cmds) == 0 || !strings.HasPrefix(f.cmds[0], "s.example:22 ") ||
		!strings.Contains(f.cmds[0], "pg_is_in_recovery") {
		t.Fatalf("first command: %q", f.cmds)
	}
	if !slices.Contains(f.changes(), "p.example:22 sudo gitlab-ctl stop") {
		t.Fatalf("commands: %q", f.changes())
	}
}

// Naming the new primary as the old one would wipe it.
func TestAdoptRefusesTheNewPrimaryAsTheOldOne(t *testing.T) {
	for _, old := range []string{"s.example:22", "root@s.example", "s.example"} {
		f := &fakeSites{timeline: 2}
		err := drillController(f).AdoptAsSecondary(context.Background(), old, "s")
		if err == nil || !strings.Contains(err.Error(), "same host") || len(f.cmds) != 0 {
			t.Errorf("%s: err = %v, commands %q", old, err, f.cmds)
		}
	}
}

func TestAdoptDryRunRunsNothing(t *testing.T) {
	f := &fakeSites{inRecovery: true}
	fc := drillController(f)
	fc.dryRun = true
	if err := fc.AdoptAsSecondary(context.Background(), "p.example:22", "s"); err != nil {
		t.Fatal(err)
	}
	if len(f.cmds) != 0 {
		t.Fatalf("dry run sent %q", f.cmds)
	}
}

// After a second failover, back to the first site, the site left over from
// the first one is still writable and promoted too. Naming the two the wrong
// way round would wipe the one that is serving.
func TestAdoptRefusesUnlessTheOldPrimaryIsDown(t *testing.T) {
	for name, tc := range map[string]struct {
		oldPrimary, oldProcess string
		want                   string // empty: adopt goes ahead
	}{
		"stopped":            {"", "", ""},
		"already a standby":  {"standby", "", ""},
		"writable":           {"00000002", "", "sudo gitlab-ctl stop"},
		"after pg_upgrade":   {"00000001", "", "sudo gitlab-ctl stop"},
		"crash recovery":     {"FATAL:  the database system is starting up", "", "sudo gitlab-ctl stop"},
		"not allowed to ask": {"sudo: a password is required", "", "SECURITY.md"},
		"other port":         {"", "0", "postgres.port"},
		"processes hidden":   {"", "hidden", "cannot tell"},
		"no pgrep":           {"", "127", "cannot tell"},
	} {
		t.Run(name, func(t *testing.T) {
			f := &fakeSites{timeline: 2, oldPrimary: tc.oldPrimary, oldProcess: tc.oldProcess}
			fc := drillController(f)
			fc.SetWipePGData(true)
			err := fc.AdoptAsSecondary(context.Background(), "p.example:22", "s")
			if tc.want == "" {
				if err != nil || !slices.Contains(f.changes(), "p.example:22 sudo gitlab-ctl stop") {
					t.Fatalf("err = %v, commands %q", err, f.changes())
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
			if got := f.mutations(); len(got) != 0 {
				t.Fatalf("changed %q", got)
			}
		})
	}
}

// pg_upgrade resets the timeline, so a site that did take over can look like
// one that never did. The operator has to learn that, and what to do.
func TestAdoptExplainsTimelineOneAfterAnUpgrade(t *testing.T) {
	err := drillController(&fakeSites{timeline: 1}).AdoptAsSecondary(context.Background(), "p.example:22", "s")
	if err == nil || !strings.Contains(err.Error(), "pg_upgrade") || !strings.Contains(err.Error(), "pg_basebackup") {
		t.Fatalf("err = %v", err)
	}
}

// PostgreSQL refuses to start on a data directory that others can read, and
// pg_basebackup keeps the mode of an existing one.
func TestAdoptRecreatesTheDataDirectoryPrivate(t *testing.T) {
	f := &fakeSites{timeline: 2}
	fc := drillController(f)
	fc.SetWipePGData(true)
	if err := fc.AdoptAsSecondary(context.Background(), "p.example:22", "s"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(f.cmds, "\n"), "sudo -u gitlab-psql mkdir -m 700 -p /var/opt/gitlab/postgresql/data") {
		t.Fatalf("commands: %q", f.cmds)
	}
}

// pg_basebackup -R makes the standby read its password from the passfile, so
// removing it afterwards would cut off replication, now or at a restart.
func TestAdoptKeepsThePassfileTheStandbyNeeds(t *testing.T) {
	const rm = "p.example:22 sudo rm -f -- /var/opt/gitlab/postgresql/.syncctl-pgpass"
	for name, tc := range map[string]struct {
		failOn  string
		removed bool
	}{
		"success":                 {"", false},
		"backup failed":           {"/pg_basebackup -w", true},
		"start failed":            {"gitlab-ctl start", false},
		"data directory not read": {"ls -A", false}, // may belong to an earlier swap
	} {
		t.Run(name, func(t *testing.T) {
			f := &fakeSites{timeline: 2, failOn: tc.failOn}
			err := drillController(f).AdoptAsSecondary(context.Background(), "p.example:22", "s")
			if (err != nil) != (tc.failOn != "") {
				t.Fatal(err)
			}
			if got := slices.Contains(f.cmds, rm); got != tc.removed {
				t.Fatalf("removed = %t, want %t: %q", got, tc.removed, f.cmds)
			}
		})
	}
}

func TestPassfileLineEscapesSeparators(t *testing.T) {
	got := passfileLine(config.PostgresConfig{Host: "fd00::1", Port: 5432, ReplicationUser: "r", ReplicationPassword: `a:b\c`})
	if want := `fd00\:\:1:5432:*:r:a\:b\\c` + "\n"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// libpq ignores a passfile that others can read, and pg_basebackup without
// -w then asks for the password again and again, forever. A umask does not
// help: PAM may set another one for the command behind sudo.
func TestAdoptStagesAPrivatePassfileAndNeverPrompts(t *testing.T) {
	create, write, ok := strings.Cut(stagePassfileCmd, " && ")
	if !ok || create != "sudo -u gitlab-psql install -m 600 /dev/null "+remotePassfile ||
		!strings.HasPrefix(write, "sudo -u gitlab-psql tee "+remotePassfile) {
		t.Errorf("command = %q, want the file private before the password is in it", stagePassfileCmd)
	}
	f := &fakeSites{timeline: 2}
	if err := drillController(f).AdoptAsSecondary(context.Background(), "p.example:22", "s"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(f.cmds, "\n"), "/pg_basebackup -w ") {
		t.Errorf("commands: %q", f.cmds)
	}
}

// After an interrupted run the backup goes on; a second one would delete the
// directory it writes to.
func TestAdoptWaitsForAnInterruptedBackup(t *testing.T) {
	f := &fakeSites{timeline: 2, oldBackup: "0"}
	fc := drillController(f)
	fc.SetWipePGData(true)
	err := fc.AdoptAsSecondary(context.Background(), "p.example:22", "s")
	if err == nil || !strings.Contains(err.Error(), "pg_basebackup") || len(f.mutations()) != 0 {
		t.Fatalf("err = %v, changed %q", err, f.mutations())
	}
}

// The populated directory may be a replica that works.
func TestAdoptRefusesAPopulatedDirectoryBeforeStoppingGitLab(t *testing.T) {
	f := &fakeSites{timeline: 2, oldPrimary: "standby", oldPGData: "PG_VERSION\n"}
	err := drillController(f).AdoptAsSecondary(context.Background(), "p.example:22", "s")
	if err == nil || !strings.Contains(err.Error(), "--wipe-pgdata") {
		t.Fatalf("err = %v", err)
	}
	if slices.Contains(f.cmds, "p.example:22 sudo gitlab-ctl stop") {
		t.Fatalf("stopped GitLab before it refused: %q", f.cmds)
	}
}

// The backup brings the new primary's postgresql.auto.conf along. If that
// site was a standby with a slot, the replica would ask the new primary for
// the old primary's slot and never receive anything.
func TestAdoptForgetsTheCopiedReplicationSlot(t *testing.T) {
	f := &fakeSites{timeline: 2}
	if err := drillController(f).AdoptAsSecondary(context.Background(), "p.example:22", "s"); err != nil {
		t.Fatal(err)
	}
	at := func(part string) int {
		return slices.IndexFunc(f.cmds, func(c string) bool { return strings.Contains(c, part) })
	}
	backup, forget, start := at("/pg_basebackup -w"), at("primary_slot_name"), at("gitlab-ctl start")
	if backup < 0 || forget < backup || start < forget {
		t.Fatalf("backup %d, forget slot %d, start %d: %q", backup, forget, start, f.cmds)
	}
}
