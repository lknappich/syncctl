// Package readonly suppresses background writes on a secondary GitLab
// instance by stopping Sidekiq over SSH, with the gitlab-ctl service
// commands GitLab documents for CE
// (https://docs.gitlab.com/administration/read_only_gitlab/).
// Application settings are left alone: they live in the replicated
// database, which rejects writes while the secondary is a standby.
// We deliberately do not use GitLab's Maintenance Mode, which is a paid
// Premium/Ultimate feature.
//
// The container registry is not touched. Its documented read-only mode is
// registry['storage'] in gitlab.rb followed by a reconfigure, and that
// setting replaces the operator's whole storage configuration, so editing
// it automatically is not safe.
//
// These measures shrink the write surface; they are not a hard read-only
// guarantee. The replica's Postgres is a physical standby and rejects
// writes at the storage layer, so application writes fail rather than
// diverge — but for a clean user-facing block, front the secondary with a
// proxy that rejects mutating HTTP methods.
package readonly

import (
	"context"
	"fmt"

	"github.com/rs/zerolog/log"

	"github.com/lknappich/syncctl/internal/sshexec"
)

// Enable stops Sidekiq on the secondary. Stopping a stopped service does
// nothing, so it is safe at every `serve` startup.
func Enable(ctx context.Context, sshHost string, dryRun bool) error {
	return EnableWithConfig(ctx, sshHost, dryRun, sshexec.Default)
}

// EnableWithConfig is like Enable but runs through sshCfg.
func EnableWithConfig(ctx context.Context, sshHost string, dryRun bool, sshCfg sshexec.Runner) error {
	if err := runSSH(ctx, sshHost, dryRun, sshCfg, "sudo gitlab-ctl stop sidekiq"); err != nil {
		return err
	}
	log.Info().Str("ssh_host", sshHost).Msg("syncctl does not change the registry; to block pushes to a secondary's registry, " +
		"set its maintenance readonly mode in registry['storage'] in gitlab.rb and run `gitlab-ctl reconfigure`")
	return nil
}

// Disable starts Sidekiq again (used after promotion to primary).
func Disable(ctx context.Context, sshHost string, dryRun bool) error {
	return DisableWithConfig(ctx, sshHost, dryRun, sshexec.Default)
}

// DisableWithConfig is like Disable but runs through sshCfg.
func DisableWithConfig(ctx context.Context, sshHost string, dryRun bool, sshCfg sshexec.Runner) error {
	return runSSH(ctx, sshHost, dryRun, sshCfg, "sudo gitlab-ctl start sidekiq")
}

func runSSH(ctx context.Context, sshHost string, dryRun bool, sshCfg sshexec.Runner, cmd string) error {
	if err := sshexec.CheckHost(sshHost); err != nil {
		return err
	}
	if dryRun {
		fmt.Printf("[dry-run] ssh %s\n", cmd)
		return nil
	}
	out, err := sshCfg.CombinedOutput(ctx, sshHost, cmd)
	if err != nil {
		return fmt.Errorf("ssh %s: %w: %s", sshHost, err, string(out))
	}
	return nil
}
