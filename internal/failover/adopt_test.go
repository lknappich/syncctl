package failover

import (
	"context"
	"slices"
	"strings"
	"testing"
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
// the first one is still writable and on a later timeline too. Naming the
// two the wrong way round would wipe the one that is serving.
func TestAdoptAsksTheOldPrimaryToo(t *testing.T) {
	for name, tc := range map[string]struct {
		oldPrimary string
		want       string // empty: adopt goes ahead
	}{
		"stopped":            {"", ""},
		"came back":          {"00000001", ""},
		"already a standby":  {"standby", ""},
		"promoted later":     {"00000003", "may be the site that is serving"},
		"promoted as often":  {"00000002", "may be the site that is serving"},
		"crash recovery":     {"FATAL:  the database system is starting up", "sudo gitlab-ctl stop"},
		"not allowed to ask": {"sudo: a password is required", "SECURITY.md"},
	} {
		t.Run(name, func(t *testing.T) {
			f := &fakeSites{timeline: 2, oldPrimary: tc.oldPrimary}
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
