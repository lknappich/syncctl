// Package gitrsync reconciles git repository data between primary and
// secondary filesystems using rsync over SSH. It copies the entire
// /var/opt/gitlab/git-data/repositories tree, preserving the hashed
// storage layout.
package gitrsync

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/lknappich/syncctl/internal/config"
	"github.com/lknappich/syncctl/internal/localcmd"
	"github.com/lknappich/syncctl/internal/metrics"
	"github.com/lknappich/syncctl/internal/reconciler"
	"github.com/lknappich/syncctl/internal/rsyncpull"
	"github.com/lknappich/syncctl/internal/sshexec"
)

const name = "git_rsync"

// Reconciler rsyncs the primary git-data tree to the secondary.
type Reconciler struct {
	site    string
	sshHost string
	srcPath string
	dstPath string
	sshCfg  sshexec.Config
	dryRun  bool
	runner  localcmd.Runner
	self    rsyncpull.Identity
}

// New creates a git rsync reconciler from a primary/secondary config pair.
func New(primary, secondary *config.SiteConfig, site string, dryRun bool, sshCfg sshexec.Config) *Reconciler {
	return &Reconciler{
		site:    site,
		sshHost: primary.SSHHost,
		srcPath: primary.Git.ReposPath,
		dstPath: secondary.Git.ReposPath,
		sshCfg:  sshCfg,
		dryRun:  dryRun,
		runner:  localcmd.Default,
		self:    rsyncpull.Self(),
	}
}

// WithRunner returns a copy of r with the given localcmd.Runner.
// Used by tests to inject a mock; production callers leave r.runner as
// localcmd.Default.
func (r *Reconciler) WithRunner(runner localcmd.Runner) *Reconciler {
	cp := *r
	cp.runner = runner
	return &cp
}

func (r *Reconciler) Name() string { return reconciler.QualifyName(name, r.site) }

// Reconcile runs rsync over SSH from primary to secondary, with
// --delete --checksum to ensure the destination is an exact mirror.
// rsyncpull.Identity.Command describes how each side gets its privileges.
func (r *Reconciler) Reconcile(ctx context.Context) reconciler.Result {
	start := time.Now()
	ep, err := sshexec.ParseEndpoint(r.sshHost)
	if err != nil {
		metrics.DriftTotal.WithLabelValues(name, "critical").Inc()
		return reconciler.Result{OK: false, Detail: err.Error(), Remaining: 1}
	}
	sshCmd, err := r.sshCfg.SSHString(r.sshHost)
	if err != nil {
		metrics.DriftTotal.WithLabelValues(name, "critical").Inc()
		return reconciler.Result{OK: false, Detail: err.Error(), Remaining: 1}
	}
	cmd, args, err := r.self.Command(rsyncpull.Spec{
		SSHCommand:  sshCmd,
		Destination: ep.Destination(),
		Source:      r.srcPath,
		Target:      r.dstPath,
		Owner:       rsyncpull.GitUser,
		DryRun:      r.dryRun,
	})
	if err != nil {
		metrics.DriftTotal.WithLabelValues(name, "critical").Inc()
		return reconciler.Result{OK: false, Detail: err.Error(), Remaining: 1}
	}

	out, err := localcmd.RunWith(ctx, r.runner, cmd, args, nil)
	elapsed := time.Since(start)
	metrics.SyncDurationSeconds.WithLabelValues(r.Name(), errResult(err)).Observe(elapsed.Seconds())
	if err != nil {
		metrics.DriftTotal.WithLabelValues(r.Name(), "critical").Inc()
		return reconciler.Result{
			OK:        false,
			Detail:    fmt.Sprintf("rsync failed: %s: %s", err, strings.TrimSpace(string(out))),
			Remaining: 1,
		}
	}
	metrics.LastSyncTimestamp.WithLabelValues(r.Name()).Set(float64(time.Now().Unix()))
	detail := fmt.Sprintf("rsync ok in %s", elapsed)
	if r.dryRun {
		detail += " (dry-run)"
	}
	return reconciler.Result{OK: true, Detail: detail}
}

func errResult(err error) string {
	if err != nil {
		return "error"
	}
	return "ok"
}
