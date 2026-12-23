// Package failover implements the failover controller: heartbeat-based
// primary failure detection, secondary promotion, and role-swap support.
package failover

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lknappich/syncctl/internal/config"
	"github.com/lknappich/syncctl/internal/dbkey"
	"github.com/lknappich/syncctl/internal/pgstate"
	"github.com/lknappich/syncctl/internal/readonly"
	"github.com/lknappich/syncctl/internal/shellquote"
	"github.com/lknappich/syncctl/internal/sshexec"
	"github.com/lknappich/syncctl/internal/versionparity"
)

// Controller monitors primary health and orchestrates failover.
type Controller struct {
	cfg           *config.Config
	sshCfg        sshexec.Config
	primaryURL    string
	healthURLs    []string
	quorum        int
	checkInterval time.Duration
	autoFailover  bool
	dryRun        bool
	force         bool
	resume        bool
	wipePGData    bool
	configPath    string
	syncGate      SyncGate
	client        *http.Client
	out           io.Writer
	remote        sshexec.Runner

	// openDB connects to a site's PostgreSQL for the version check.
	openDB func(context.Context, config.PostgresConfig) (versionparity.Querier, func(), error)

	// How long a check may wait for the primary, which is usually dead.
	parityTimeout time.Duration

	// Bounds on waiting for PostgreSQL to leave recovery.
	promoteTimeout time.Duration
	promotePoll    time.Duration

	// Replaced in tests to drive the health-check loop without HTTP or SSH.
	healthFailures func(context.Context) int
	promote        func(context.Context, string) error

	// State.
	primaryDown      atomic.Bool
	consecutiveFails atomic.Int64
	promotion        atomic.Int32
}

const (
	promotionIdle int32 = iota
	promotionRunning
	promotionFailed
	promotionDone
)

// errPrimaryAnswers aborts a promotion whose primary came back before
// anything was changed.
var errPrimaryAnswers = errors.New("the primary answers health checks again; nothing was changed " +
	"(pass --force to promote nevertheless, which risks split-brain)")

// New creates a failover controller from config.
func New(cfg *config.Config, dryRun bool) *Controller {
	fc := &Controller{
		cfg:           cfg,
		sshCfg:        cfg.SSHExecConfig(),
		primaryURL:    cfg.Primary.ExternalURL,
		healthURLs:    []string{cfg.Primary.ExternalURL},
		checkInterval: 10 * time.Second,
		autoFailover:  false,
		dryRun:        dryRun,
		client:        &http.Client{Timeout: 5 * time.Second},
		out:           os.Stdout,
		openDB:        openPool,

		parityTimeout:  30 * time.Second,
		promoteTimeout: 5 * time.Minute,
		promotePoll:    2 * time.Second,
	}
	fc.remote = fc.sshCfg
	fc.healthFailures = fc.countHealthFailures
	fc.promote = fc.Promote
	if cfg.Failover != nil {
		fc.healthURLs = append(fc.healthURLs, cfg.Failover.HealthCheckURLs...)
		fc.quorum = cfg.Failover.QuorumRequired
		fc.checkInterval = cfg.Failover.HealthCheckInterval
		fc.autoFailover = cfg.Failover.AutoFailover
	} else {
		fc.quorum = 1
	}
	if fc.quorum < 1 {
		fc.quorum = 1
	}
	return fc
}

// SetForce allows promotion of a primary that still answers health
// checks. Split-brain territory; the caller is expected to have gated
// this behind an explicit operator flag.
func (c *Controller) SetForce(force bool) { c.force = force }

// SetResume accepts a secondary that is already writable, to finish a run
// that stopped after the promotion. Only an operator can know that: the
// server may just as well be left over from an earlier failover, with stale
// data. Auto-failover never sets it.
func (c *Controller) SetResume(resume bool) { c.resume = resume }

// SetWipePGData permits `adopt-as-secondary` to delete the old
// primary's PostgreSQL data directory before re-basing it. Destructive
// and irreversible; gate it behind an explicit operator flag.
func (c *Controller) SetWipePGData(wipe bool) { c.wipePGData = wipe }

// SetConfigPath is the config the printed commands pass with -c: without it
// a pasted command reads ./config.yaml.
func (c *Controller) SetConfigPath(path string) { c.configPath = path }

// command renders the start of a syncctl command for the operator.
func (c *Controller) command(subcommand string) string {
	cmd := "syncctl " + subcommand
	if c.configPath != "" {
		cmd += " -c " + shellquote.Quote(c.configPath)
	}
	return cmd
}

// SyncGate stops the writes of the reconcilers in this process.
type SyncGate interface {
	// Close returns once no write is running; none starts until Open.
	Close(context.Context) error
	Open()
}

// SetSyncGate makes a promotion stop syncing before it changes anything.
func (c *Controller) SetSyncGate(g SyncGate) { c.syncGate = g }

// How long a promotion waits for running syncs to end.
const syncStopTimeout = 30 * time.Second

func (c *Controller) stopSync(ctx context.Context) error {
	if c.syncGate == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, syncStopTimeout)
	defer cancel()
	return c.syncGate.Close(ctx)
}

// Run starts the health-check loop. Blocks until ctx is cancelled.
func (c *Controller) Run(ctx context.Context) {
	log.Info().Dur("interval", c.checkInterval).Int("quorum", c.quorum).
		Bool("auto_failover", c.autoFailover).
		Msg("failover controller started")
	ticker := time.NewTicker(c.checkInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			log.Info().Msg("failover controller stopped")
			return
		case <-ticker.C:
			c.check(ctx)
		}
	}
}

// check polls all health URLs and determines if the primary is down.
func (c *Controller) check(ctx context.Context) {
	fails := c.healthFailures(ctx)
	if fails >= c.quorum {
		c.consecutiveFails.Add(1)
		down := c.consecutiveFails.Load()
		log.Warn().Int("fails", fails).Int("quorum", c.quorum).
			Int64("consecutive", down).
			Msg("primary health check failed")
		if down >= 3 {
			c.primaryDown.Store(true)
			if c.autoFailover {
				c.autoPromote(ctx)
			} else {
				log.Error().Msg("primary declared down; auto-failover disabled — run `" + c.command("failover") + "` manually")
			}
		}
	} else {
		if c.consecutiveFails.Load() > 0 {
			log.Info().Msg("primary health check recovered")
		}
		c.consecutiveFails.Store(0)
		c.primaryDown.Store(false)
		c.promotion.CompareAndSwap(promotionFailed, promotionIdle)
	}
}

// autoPromote runs the promotion sequence at most once per outage.
//
// Every tick of an outage declares the primary down again, and re-running
// the sequence each time stopped GitLab on a secondary that was mid-promotion
// or already serving as the new primary. A failed attempt is retried only
// once the primary has recovered and failed again. A completed one is not
// repeated for the lifetime of this process: the configured secondary is now
// the primary. The latch is in memory only, so a restart resets it; a
// persistent precondition check belongs with the idempotent-steps work in
// ROADMAP 1.2 item 2.
func (c *Controller) autoPromote(ctx context.Context) {
	target, err := c.autoFailoverTarget()
	if err != nil {
		log.Error().Err(err).Msg("auto-failover cannot proceed")
		return
	}
	if !c.promotion.CompareAndSwap(promotionIdle, promotionRunning) {
		log.Debug().Msg("auto-failover promotion is running or already ran; not starting another")
		return
	}
	log.Error().Str("secondary", target).Msg("primary declared down; auto-failover triggered")
	if err := c.promote(ctx, target); err != nil {
		if errors.Is(err, errPrimaryAnswers) {
			// A healthy primary ends the outage. Latching the failure
			// would ignore a new outage starting before the next tick.
			c.consecutiveFails.Store(0)
			c.promotion.Store(promotionIdle)
			log.Warn().Err(err).Str("secondary", target).Msg("auto-failover aborted")
			return
		}
		c.promotion.Store(promotionFailed)
		log.Error().Err(err).Str("secondary", target).Msgf(
			"auto-failover failed; it will not retry until the primary recovers and fails again; "+
				"to retry now run `%s --secondary %s --yes`, or the command in the error if it names one",
			c.command("failover"), shellquote.Quote(target))
		return
	}
	c.promotion.Store(promotionDone)
}

// countHealthFailures polls every health URL and returns how many did
// not answer 200.
func (c *Controller) countHealthFailures(ctx context.Context) int {
	fails := 0
	for _, url := range c.healthURLs {
		if !c.pollURL(ctx, url) {
			fails++
		}
	}
	return fails
}

// autoFailoverTarget resolves which secondary auto-failover promotes.
//
// It used to be Secondaries[0] unconditionally, so with several replicas
// the choice of which one became the primary was made by config-file
// ordering rather than by anything about the replicas. Refusing is the
// safer failure: a primary that stays down is recoverable, a promotion
// of the wrong replica is not.
func (c *Controller) autoFailoverTarget() (string, error) {
	if c.cfg.Failover != nil && c.cfg.Failover.PromoteSecondary != "" {
		name := c.cfg.Failover.PromoteSecondary
		if _, err := c.findSecondary(name); err != nil {
			return "", fmt.Errorf("failover.promote_secondary: %w", err)
		}
		return name, nil
	}
	switch len(c.cfg.Secondaries) {
	case 0:
		return "", errors.New("no secondaries configured")
	case 1:
		return c.cfg.Secondaries[0].Name, nil
	default:
		return "", fmt.Errorf(
			"%d secondaries configured and failover.promote_secondary is unset; "+
				"refusing to choose one by config order — set it, or promote manually with `%s --secondary <name> --yes`",
			len(c.cfg.Secondaries), c.command("failover"))
	}
}

// ResolveNewPrimary picks the secondary that is now serving as primary,
// for the role-swap. Same rule as autoFailoverTarget: unambiguous when
// there is one candidate, explicit otherwise.
func (c *Controller) ResolveNewPrimary(name string) (*config.SiteConfig, error) {
	if name != "" {
		return c.findSecondary(name)
	}
	switch len(c.cfg.Secondaries) {
	case 0:
		return nil, errors.New("no secondaries configured; cannot determine the new primary to re-base from")
	case 1:
		return &c.cfg.Secondaries[0], nil
	default:
		return nil, fmt.Errorf(
			"%d secondaries configured; pass --new-primary <name> to say which one was promoted "+
				"(re-basing from the wrong site would replicate a stale replica over this host)",
			len(c.cfg.Secondaries))
	}
}

// pollURL returns true if the URL returns HTTP 200 within the timeout.
func (c *Controller) pollURL(ctx context.Context, url string) bool {
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return false
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return false
	}
	_ = resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// IsPrimaryDown returns the current health state.
func (c *Controller) IsPrimaryDown() bool { return c.primaryDown.Load() }

// Promote orchestrates the secondary promotion sequence.
// Steps:
//  1. Verify primary is down (if not auto, warn).
//  2. Stop Puma and Sidekiq on the secondary; PostgreSQL keeps running.
//     Skipped, like step 3, when resuming on an already promoted secondary,
//     so that the new primary is not taken down.
//  3. pg_ctl promote, then wait until PostgreSQL has left recovery.
//  4. Disable read-only mode.
//  5. Start GitLab on secondary.
//  7. Print runbook for re-pointing runners.
func (c *Controller) Promote(ctx context.Context, secondaryName string) error {
	secondary, err := c.findSecondary(secondaryName)
	if err != nil {
		return err
	}

	if !c.dryRun && !c.cfg.Sync.FailoverEnabled {
		return fmt.Errorf("failover is disabled in config (sync.failover_enabled=false)")
	}

	log.Info().Str("secondary", secondaryName).Bool("dry_run", c.dryRun).
		Msg("starting failover promotion")

	steps := c.promotionSteps(secondary)

	promoting := false
	for _, step := range steps {
		log.Info().Str("step", step.name).Msg("failover step")
		if c.dryRun {
			_, _ = fmt.Fprintf(c.out, "[dry-run] step: %s\n", step.name)
			continue
		}
		promoting = promoting || step.name == stepPromote
		if err := step.fn(ctx); err != nil {
			log.Error().Err(err).Str("step", step.name).Msg("failover step failed")
			if promoting {
				return fmt.Errorf("step %q: %w\nPostgreSQL may already be promoted. Fix the cause, then continue with: %s",
					step.name, err, c.resumeCommand(secondaryName))
			}
			if c.syncGate != nil {
				c.syncGate.Open()
			}
			return fmt.Errorf("step %q: %w", step.name, err)
		}
	}

	log.Info().Str("secondary", secondaryName).
		Msg("failover complete — secondary is now primary")
	c.printPostFailoverRunbook(secondary)
	return nil
}

// resumeCommand keeps --force when it was given: without it the same run
// would be refused while the primary still answers.
func (c *Controller) resumeCommand(secondaryName string) string {
	cmd := c.command("failover") + " --secondary " + shellquote.Quote(secondaryName) + " --yes"
	if c.force {
		cmd += " --force"
	}
	return cmd + " --resume"
}

func (c *Controller) printPostFailoverRunbook(promoted *config.SiteConfig) {
	oldPrimarySSH := "<old-primary-host:port>"
	if c.cfg.Primary.SSHHost != "" {
		oldPrimarySSH = shellquote.Quote(c.cfg.Primary.SSHHost)
	}
	w := c.out
	_, _ = fmt.Fprintln(w, "\n=== POST-FAILOVER RUNBOOK ===")
	_, _ = fmt.Fprintf(w, "1. Stop `syncctl serve` wherever it runs, and keep it stopped until the config has the new roles. "+
		"It is still configured to sync from %s. syncctl refuses to write to a site that is not a standby, "+
		"but only stopping it rules out copying old data over the new primary. "+
		"Swap the roles in the config after step 5, which needs the old roles\n", c.cfg.Primary.Name)
	_, _ = fmt.Fprintln(w, "2. Update DNS to point to the new primary:", promoted.ExternalURL)
	_, _ = fmt.Fprintln(w, "3. Re-point CI runners to the new primary coordinator URL")
	_, _ = fmt.Fprintln(w, "4. Update any integrations that reference the old primary URL")
	_, _ = fmt.Fprintf(w, "5. When the old primary recovers, run: %s --new-primary %s --old-primary-ssh %s\n",
		c.command("adopt-as-secondary"), shellquote.Quote(promoted.Name), oldPrimarySSH)
	_, _ = fmt.Fprintln(w, "6. Verify webhook secrets and access tokens work (behavioral check)")
	_, _ = fmt.Fprintln(w, "Registry: if you set it read-only on this site (maintenance readonly in registry['storage'] "+
		"in gitlab.rb), disable that and run `gitlab-ctl reconfigure`, or pushes keep failing")

	var others []string
	for _, s := range c.cfg.Secondaries {
		if s.Name != promoted.Name {
			others = append(others, s.Name)
		}
	}
	if len(others) > 0 {
		_, _ = fmt.Fprintf(w, "7. Secondaries %s still replicate from the old primary %s; syncctl does not re-point them. "+
			"Re-point each to %s (or re-base it with pg_basebackup) before relying on it\n",
			strings.Join(others, ", "), c.cfg.Primary.Name, promoted.Name)
	}
}

// promotionSteps is the ordered promotion sequence.
//
// Parity is a precondition, not a postcondition. Verified after
// promotion it necessarily SSHes to the primary we just declared dead,
// so it failed — and Promote returned an error for a promotion that had
// already succeeded, skipping the post-failover runbook. Verified here
// it can still reach the old primary, and a mismatch costs nothing
// because nothing destructive has run yet.
func (c *Controller) promotionSteps(secondary *config.SiteConfig) []promotionStep {
	return []promotionStep{
		{"verify primary down", c.verifyPrimaryDown},
		{"verify secondary postgres state", func(ctx context.Context) error {
			_, err := c.secondaryState(ctx, secondary)
			return err
		}},
		{"verify db_key_base parity", c.verifyDBKeyParity(secondary)},
		{"verify version parity", c.verifyVersionParity(secondary)},
		{"stop application services on secondary", func(ctx context.Context) error {
			st, err := c.secondaryState(ctx, secondary)
			if err != nil || !st.InRecovery {
				return err
			}
			if err := c.stopSync(ctx); err != nil {
				return err
			}
			if err := c.recheckPrimary(ctx); err != nil {
				return err
			}
			for _, svc := range []string{"puma", "sidekiq"} {
				if err := c.sshSecondary(ctx, secondary.SSHHost, "sudo gitlab-ctl stop "+svc); err != nil {
					return err
				}
			}
			return nil
		}},
		{stepPromote, func(ctx context.Context) error {
			return c.promotePostgres(ctx, secondary)
		}},
		{"disable read-only mode", func(ctx context.Context) error {
			return readonly.DisableWithConfig(ctx, secondary.SSHHost, c.dryRun, c.remote)
		}},
		{"start gitlab services on secondary", func(ctx context.Context) error {
			return c.sshSecondary(ctx, secondary.SSHHost, "sudo gitlab-ctl start")
		}},
	}
}

// promotePostgres promotes the standby and returns only once the server
// accepts writes. -W leaves the waiting to us: pg_ctl's own wait exits
// nonzero after 60s although the promotion may still be replaying WAL.
func (c *Controller) promotePostgres(ctx context.Context, secondary *config.SiteConfig) error {
	st, err := c.secondaryState(ctx, secondary)
	if err != nil {
		return err
	}
	if !st.InRecovery {
		log.Warn().Str("secondary", secondary.Name).Uint32("timeline", st.Timeline).
			Msg("--resume: PostgreSQL is already promoted; not promoting again, finishing the remaining steps")
		return nil
	}
	if err := c.sshSecondary(ctx, secondary.SSHHost,
		"sudo -u gitlab-psql /opt/gitlab/embedded/bin/pg_ctl promote -W -D "+
			shellquote.Quote(remotePGData)); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, c.promoteTimeout)
	defer cancel()
	for {
		st, err := pgstate.Query(ctx, c.remote, secondary.SSHHost, secondary.Postgres.Port)
		if err == nil && !st.InRecovery {
			return nil
		}
		select {
		case <-ctx.Done():
			cause := ctx.Err()
			if err != nil {
				cause = err
			}
			return fmt.Errorf("PostgreSQL on %s did not leave recovery within %s (%w); "+
				"the promotion may still be in progress: check the PostgreSQL log first",
				secondary.SSHHost, c.promoteTimeout, cause)
		case <-time.After(c.promotePoll):
		}
	}
}

// secondaryState reads the replication role of the secondary being
// promoted. A server outside recovery is refused unless the operator asked to
// resume, and even then only if its timeline shows a promotion: a cluster
// that was never a replica is also outside recovery.
func (c *Controller) secondaryState(ctx context.Context, secondary *config.SiteConfig) (pgstate.State, error) {
	st, err := pgstate.Query(ctx, c.remote, secondary.SSHHost, secondary.Postgres.Port)
	switch {
	case errors.Is(err, pgstate.ErrHotStandbyOff):
		return st, err
	case err != nil:
		return st, fmt.Errorf("%w (check that PostgreSQL is running there, `sudo gitlab-ctl start postgresql`, "+
			"and that the psql sudoers rule from SECURITY.md is installed)", err)
	case st.InRecovery:
		return st, nil
	case st.Timeline < 2:
		return st, fmt.Errorf("PostgreSQL on %s is not in recovery and was never promoted: "+
			"it is not a replica of the primary, so there is nothing to promote", secondary.SSHHost)
	case !c.resume:
		return st, fmt.Errorf("PostgreSQL on %s is not in recovery (timeline %d): it is already writable. "+
			"It may be left over from an earlier failover and hold stale data. "+
			"Only if a previous `syncctl failover` run for this secondary stopped halfway, continue with: %s",
			secondary.SSHHost, st.Timeline, c.resumeCommand(secondary.Name))
	}
	return st, nil
}

// AdoptAsSecondary converts the old primary into a secondary of the new
// primary. This is the role-swap step.
func (c *Controller) AdoptAsSecondary(ctx context.Context, oldPrimarySSH, newPrimaryName string) error {
	if !c.dryRun && !c.cfg.Sync.FailoverEnabled {
		return fmt.Errorf("failover is disabled in config")
	}

	newPrimary, err := c.ResolveNewPrimary(newPrimaryName)
	if err != nil {
		return err
	}

	log.Info().Str("old_primary_ssh", oldPrimarySSH).Str("new_primary", newPrimary.Name).
		Bool("dry_run", c.dryRun).
		Msg("starting role-swap: adopting old primary as secondary")

	// Checked before the steps: a refused run must not send the old primary
	// even the deferred passfile cleanup.
	const precondition = "verify new primary is promoted"
	if c.dryRun {
		_, _ = fmt.Fprintf(c.out, "[dry-run] step: %s\n", precondition)
	} else if err := c.verifyAdoptTarget(ctx, oldPrimarySSH, newPrimary); err != nil {
		return fmt.Errorf("role-swap step %q: %w", precondition, err)
	}

	// pg_basebackup -R makes the standby read its password from this file, so
	// it only goes away if the backup it was staged for fails.
	orphanedPassfile := false
	defer func() {
		if !orphanedPassfile {
			return
		}
		if err := c.removeRemotePassfile(context.WithoutCancel(ctx), oldPrimarySSH); err != nil {
			log.Warn().Err(err).Msg("failed to remove the staged replication passfile; remove " + remotePassfile + " manually")
		}
	}()

	steps := []promotionStep{
		{"stop gitlab on old primary", func(ctx context.Context) error {
			return c.sshSecondary(ctx, oldPrimarySSH, "sudo gitlab-ctl stop")
		}},
		{"check old primary PGDATA is clear", func(ctx context.Context) error {
			return c.checkRemotePGDataEmpty(ctx, oldPrimarySSH)
		}},
		{"stage replication credentials on old primary", func(ctx context.Context) error {
			orphanedPassfile = true
			return c.writeRemotePassfile(ctx, oldPrimarySSH, newPrimary.Postgres)
		}},
		{"pg_basebackup from new primary", func(ctx context.Context) error {
			err := c.sshSecondary(ctx, oldPrimarySSH,
				fmt.Sprintf("sudo -u gitlab-psql PGPASSFILE=%s "+
					// Without -w it asks for a missing password forever.
					"/opt/gitlab/embedded/bin/pg_basebackup -w "+
					"-h %s -p %d -U %s -D %s -X stream -c fast -R -P",
					shellquote.Quote(remotePassfile),
					shellquote.Quote(newPrimary.Postgres.Host),
					newPrimary.Postgres.Port,
					shellquote.Quote(newPrimary.Postgres.ReplicationUser),
					shellquote.Quote(remotePGData)))
			orphanedPassfile = err != nil
			return err
		}},
		// The backup includes the new primary's own settings from its time as
		// a standby. Its slot was on the old primary and is gone.
		{"forget the replication slot of the new primary", func(ctx context.Context) error {
			return c.sshSecondary(ctx, oldPrimarySSH,
				"sudo -u gitlab-psql sed -i '/^primary_slot_name/d' "+shellquote.Quote(remotePGData+"/postgresql.auto.conf"))
		}},
		{"start gitlab on old primary as secondary", func(ctx context.Context) error {
			return c.sshSecondary(ctx, oldPrimarySSH, "sudo gitlab-ctl start")
		}},
		// After the start, which would otherwise start sidekiq again.
		{"enable read-only mode on old primary", func(ctx context.Context) error {
			return readonly.EnableWithConfig(ctx, oldPrimarySSH, c.dryRun, c.remote)
		}},
	}

	if !c.wipePGData {
		// Only a look, and what it finds may be a replica that works.
		steps[0], steps[1] = steps[1], steps[0]
	}

	for _, step := range steps {
		log.Info().Str("step", step.name).Msg("role-swap step")
		if c.dryRun {
			_, _ = fmt.Fprintf(c.out, "[dry-run] step: %s\n", step.name)
			continue
		}
		if err := step.fn(ctx); err != nil {
			return fmt.Errorf("role-swap step %q: %w", step.name, err)
		}
	}

	log.Info().Msg("role-swap complete — old primary is now a secondary")
	return nil
}

// verifyAdoptTarget refuses unless newPrimary provably took over: adopting
// stops the old primary and may wipe its data, which otherwise is the only
// good copy.
func (c *Controller) verifyAdoptTarget(ctx context.Context, oldPrimarySSH string, newPrimary *config.SiteConfig) error {
	if sameSSHServer(oldPrimarySSH, newPrimary.SSHHost) {
		return fmt.Errorf("--old-primary-ssh %s is the same host as the new primary %s: "+
			"this would wipe the site that is serving", oldPrimarySSH, newPrimary.Name)
	}
	st, err := pgstate.Query(ctx, c.remote, newPrimary.SSHHost, newPrimary.Postgres.Port)
	switch {
	case err != nil:
		return fmt.Errorf("cannot tell whether %s was promoted, so nothing was changed: %w", newPrimary.Name, err)
	case st.InRecovery:
		return fmt.Errorf("PostgreSQL on %s is still in recovery: it has not been promoted", newPrimary.SSHHost)
	case st.Timeline < 2:
		return fmt.Errorf("PostgreSQL on %s is on timeline 1: it was never promoted and did not take over, "+
			"or pg_upgrade has reset the timeline since. If it did take over, set up the old primary by hand "+
			"with pg_basebackup, like a new secondary (docs/testing-guide.md)", newPrimary.SSHHost)
	}

	// The new primary alone does not settle it: after a second failover, back
	// to the first site, the site left over in between is promoted as well.
	// Timelines cannot rank the two, because pg_upgrade resets them.
	port := c.postgresPort(oldPrimarySSH)
	old, err := pgstate.Query(ctx, c.remote, oldPrimarySSH, port)
	switch {
	case errors.Is(err, pgstate.ErrNotRunning):
		running, err := pgstate.ProcessRunning(ctx, c.remote, oldPrimarySSH, pgstate.Server)
		if err != nil {
			return fmt.Errorf("cannot tell whether the old primary is still serving, so nothing was changed: %w", err)
		}
		if running {
			return fmt.Errorf("PostgreSQL runs on %s but does not listen on port %d, so nothing was changed: "+
				"check that postgres.port is the port of the server itself, or, if you are sure that this site is "+
				"not serving, stop it there with `sudo gitlab-ctl stop` and try again", oldPrimarySSH, port)
		}
		running, err = pgstate.ProcessRunning(ctx, c.remote, oldPrimarySSH, pgstate.BaseBackup)
		if err != nil {
			return fmt.Errorf("cannot tell whether an earlier backup still runs, so nothing was changed: %w", err)
		}
		if running {
			return fmt.Errorf("a pg_basebackup still runs on %s, probably from an interrupted run: "+
				"wait until it has ended, then try again", oldPrimarySSH)
		}
		return nil
	case err != nil:
		return fmt.Errorf("cannot tell whether the old primary is still serving, so nothing was changed: %w "+
			"(it needs the psql sudoers rule from SECURITY.md; if you are sure that this site is not serving, "+
			"stop it there with `sudo gitlab-ctl stop` and try again)", err)
	case !old.InRecovery:
		return fmt.Errorf("PostgreSQL on %s is writable, so it may be the site that is serving, and nothing was "+
			"changed. Check that your users are on %s, then stop the old primary there with "+
			"`sudo gitlab-ctl stop` and try again", oldPrimarySSH, newPrimary.Name)
	}
	return nil
}

// postgresPort returns the port configured for the site behind an SSH
// endpoint, whichever role the config currently gives it.
func (c *Controller) postgresPort(sshHost string) int {
	for _, s := range c.cfg.Secondaries {
		if sameSSHServer(sshHost, s.SSHHost) {
			return s.Postgres.Port
		}
	}
	return c.cfg.Primary.Postgres.Port
}

// sameSSHServer compares host and port, whoever logs in. It cannot see that
// two different names lead to one machine.
func sameSSHServer(a, b string) bool {
	x, errX := sshexec.ParseEndpoint(a)
	y, errY := sshexec.ParseEndpoint(b)
	port := func(p string) string {
		if p == "" {
			return "22"
		}
		return p
	}
	return errX == nil && errY == nil && strings.EqualFold(x.Host, y.Host) && port(x.Port) == port(y.Port)
}

const stepPromote = "promote postgres"

type promotionStep struct {
	name string
	fn   func(context.Context) error
}

// verifyDBKeyParity compares db_key_base between the primary and the
// secondary about to be promoted. A secondary whose key differs cannot
// decrypt webhook secrets, access tokens, or 2FA seeds, so promoting it
// produces a running GitLab with unusable credentials.
//
// The primary is usually unreachable by the time we get here — that is
// why we are failing over. An unreachable primary is not grounds to
// block promotion, so it downgrades to a warning; only a definite
// mismatch stops the sequence.
func (c *Controller) verifyDBKeyParity(secondary *config.SiteConfig) func(context.Context) error {
	return func(ctx context.Context) error {
		if c.cfg.Primary.SSHHost == "" || secondary.SSHHost == "" {
			log.Warn().Msg("db_key_base parity not verified: ssh_host is not configured for both sites")
			return nil
		}
		ctx, cancel := context.WithTimeout(ctx, c.parityTimeout)
		defer cancel()
		err := dbkey.CheckWithRunner(ctx, c.cfg.Primary.SSHHost, secondary.SSHHost, c.remote)
		if err == nil {
			return nil
		}
		if errors.Is(err, dbkey.ErrKeyMismatch) {
			return err
		}
		log.Warn().Err(err).
			Msg("db_key_base parity could not be verified (the primary is likely down); continuing — confirm the keys match before trusting encrypted columns")
		return nil
	}
}

// verifyPrimaryDown gates promotion on the primary actually being down.
//
// primaryDown is only ever set by the health-check loop in Run, which a
// one-shot `syncctl failover` never starts — so reading that field alone
// made manual promotion impossible. Probe directly when the loop has not
// established the state.
func (c *Controller) verifyPrimaryDown(ctx context.Context) error {
	if c.force {
		log.Warn().Msg("--force: skipping the primary liveness check; promoting a primary that is still serving risks split-brain")
		return nil
	}
	if c.primaryDown.Load() {
		return nil
	}
	if fails := c.countHealthFailures(ctx); fails >= c.quorum {
		c.primaryDown.Store(true)
		log.Warn().Int("fails", fails).Int("quorum", c.quorum).
			Msg("primary failed its health checks; proceeding with promotion")
		return nil
	}
	return fmt.Errorf("primary at %s still answers health checks; refusing to promote (pass --force to override)",
		c.primaryURL)
}

// recheckPrimary polls the primary once more directly before the first
// change: the parity checks take long enough for it to come back. Unlike
// verifyPrimaryDown it does not trust the cached verdict.
func (c *Controller) recheckPrimary(ctx context.Context) error {
	if c.force || c.healthFailures(ctx) >= c.quorum {
		return nil
	}
	c.primaryDown.Store(false)
	return fmt.Errorf("primary at %s: %w", c.primaryURL, errPrimaryAnswers)
}

const (
	remotePGData = "/var/opt/gitlab/postgresql/data"
	// #nosec G101 -- a path on the remote host, not a credential. The
	// password is written to this file over stdin at run time.
	remotePassfile = "/var/opt/gitlab/postgresql/.syncctl-pgpass"
	// The file is private before the password is in it. A umask would not do:
	// PAM may set another one for the command behind sudo, and libpq ignores
	// a passfile that others can read.
	// #nosec G101 -- the password arrives on stdin.
	stagePassfileCmd = "sudo -u gitlab-psql install -m 600 /dev/null " + remotePassfile +
		" && sudo -u gitlab-psql tee " + remotePassfile + " >/dev/null"
)

// checkRemotePGDataEmpty refuses to re-base onto a populated data
// directory. pg_basebackup exits rather than write into a non-empty
// PGDATA, so without this the step failed with a message about the
// directory rather than about the old cluster still being there.
// WipePGData opts into clearing it — an explicit, destructive choice.
func (c *Controller) checkRemotePGDataEmpty(ctx context.Context, sshHost string) error {
	if c.wipePGData {
		log.Warn().Str("path", remotePGData).
			Msg("--wipe-pgdata: deleting the old primary's PostgreSQL data directory")
		// PostgreSQL does not start on a data directory that others can read,
		// and pg_basebackup keeps the mode it finds.
		return c.sshSecondary(ctx, sshHost,
			fmt.Sprintf("sudo rm -rf -- %s && sudo -u gitlab-psql mkdir -m 700 -p %s",
				shellquote.Quote(remotePGData), shellquote.Quote(remotePGData)))
	}
	out, err := c.remote.CombinedOutput(ctx, sshHost,
		fmt.Sprintf("sudo ls -A %s 2>/dev/null | head -1", shellquote.Quote(remotePGData)))
	if err != nil {
		return fmt.Errorf("inspect %s on %s: %w: %s", remotePGData, sshHost, err, string(out))
	}
	if strings.TrimSpace(string(out)) != "" {
		return fmt.Errorf("%s on %s is not empty: pg_basebackup will not write into an existing "+
			"data directory. Back up the old cluster and re-run with --wipe-pgdata to replace it",
			remotePGData, sshHost)
	}
	return nil
}

// writeRemotePassfile stages the replication password in a libpq
// passfile on the remote host, piped over stdin. Putting it in the
// pg_basebackup command line instead would expose it to every local user
// on that host via /proc/<pid>/cmdline for the duration of the backup.
func (c *Controller) writeRemotePassfile(ctx context.Context, sshHost string, pg config.PostgresConfig) error {
	if pg.ReplicationPassword == "" {
		log.Warn().Msg("no replication password configured; pg_basebackup will rely on the remote host's own .pgpass or trust authentication")
		return nil
	}
	out, err := c.sshCfg.CombinedOutputStdin(ctx, sshHost, stagePassfileCmd, strings.NewReader(passfileLine(pg)))
	if err != nil {
		return fmt.Errorf("stage passfile on %s: %w: %s", sshHost, err, string(out))
	}
	return nil
}

// passfileLine is host:port:database:user:password, where * matches any
// database and a backslash escapes the separator.
func passfileLine(pg config.PostgresConfig) string {
	esc := strings.NewReplacer(`\`, `\\`, `:`, `\:`)
	return fmt.Sprintf("%s:%d:*:%s:%s\n", esc.Replace(pg.Host), pg.Port,
		esc.Replace(pg.ReplicationUser), esc.Replace(pg.ReplicationPassword))
}

func (c *Controller) removeRemotePassfile(ctx context.Context, sshHost string) error {
	if c.dryRun {
		return nil
	}
	_, err := c.remote.CombinedOutput(ctx, sshHost,
		fmt.Sprintf("sudo rm -f -- %s", shellquote.Quote(remotePassfile)))
	return err
}

func (c *Controller) sshSecondary(ctx context.Context, sshHost, command string) error {
	if err := sshexec.CheckHost(sshHost); err != nil {
		return err
	}
	out, err := c.remote.CombinedOutput(ctx, sshHost, command)
	if err != nil {
		return fmt.Errorf("ssh %s: %w: %s", sshHost, err, string(out))
	}
	return nil
}

func (c *Controller) findSecondary(name string) (*config.SiteConfig, error) {
	for i := range c.cfg.Secondaries {
		if c.cfg.Secondaries[i].Name == name {
			return &c.cfg.Secondaries[i], nil
		}
	}
	return nil, fmt.Errorf("secondary %q not found", name)
}
