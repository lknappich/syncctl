package failover

import (
	"context"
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
	failed := &fakeSites{timeline: 2, failOn: "pg_basebackup"}
	if err := drillController(failed).AdoptAsSecondary(context.Background(), "p.example:22", "s"); err == nil {
		t.Fatal("adopt must report a failed backup")
	}
	for _, c := range failed.cmds {
		if strings.Contains(c, "rm -f") {
			commands = append(commands, c)
		}
	}
	for i, c := range commands {
		_, commands[i], _ = strings.Cut(c, " ") // drop the host
	}
	commands = append(commands, stagePassfileCmd, secretsparity.SecretsCmd)

	sudoerstest.Check(t, map[string]string{
		"<new-primary-host>": "s.db", "<new-primary-port>": "5432", "<replication-user>": "gitlab_repl",
	}, commands...)
}
