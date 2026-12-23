package failover

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/lknappich/syncctl/internal/secretsparity"
	"github.com/lknappich/syncctl/internal/sudoerstest"
)

// Everything failover, adopt-as-secondary and the parity checks send through
// sudo must be allowed by the rules SECURITY.md documents.
func TestDocumentedSudoersRulesCoverEveryCommand(t *testing.T) {
	var commands []string
	collect := func(f *fakeSites, run func(*Controller) error) {
		fc := drillController(f)
		fc.cfg.Secondaries[0].Postgres.ReplicationUser = "gitlab_repl"
		if err := run(fc); err != nil {
			t.Fatal(err)
		}
		commands = append(commands, f.cmds...)
	}
	collect(newStandby(), func(fc *Controller) error { return fc.Promote(context.Background(), "s") })
	for _, wipe := range []bool{false, true} {
		collect(&fakeSites{timeline: 2}, func(fc *Controller) error {
			fc.SetWipePGData(wipe)
			return fc.AdoptAsSecondary(context.Background(), "p.example:22", "s")
		})
	}
	// The passfile is only removed when the backup fails.
	failed := &fakeSites{timeline: 2, failOn: "/pg_basebackup -w"}
	if err := drillController(failed).AdoptAsSecondary(context.Background(), "p.example:22", "s"); err == nil {
		t.Fatal("adopt must report a failed backup")
	}
	i := slices.IndexFunc(failed.cmds, func(c string) bool { return strings.Contains(c, "rm -f") })
	if i < 0 {
		t.Fatalf("the passfile was not removed: %q", failed.cmds)
	}
	commands = append(commands, failed.cmds[i])
	for i, c := range commands {
		_, commands[i], _ = strings.Cut(c, " ") // drop the host
	}
	commands = append(commands, stagePassfileCmd, secretsparity.SecretsCmd)

	sudoerstest.Check(t, map[string]string{
		"<new-primary-host>": "s.db", "<new-primary-port>": "5432", "<replication-user>": "gitlab_repl",
	}, commands...)
}
