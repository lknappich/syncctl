// Package fsstorage reconciles filesystem-backed blob storage directories
// (uploads, CI artifacts, LFS objects, packages, registry) via rsync over
// SSH. Used when object storage backend is "fs" rather than S3.
package fsstorage

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lknappich/syncctl/internal/config"
	"github.com/lknappich/syncctl/internal/localcmd"
	"github.com/lknappich/syncctl/internal/logging"
	"github.com/lknappich/syncctl/internal/metrics"
	"github.com/lknappich/syncctl/internal/reconciler"
	"github.com/lknappich/syncctl/internal/rsyncpull"
	"github.com/lknappich/syncctl/internal/sshexec"
)

const name = "fs_storage"

// Reconciler rsyncs multiple filesystem paths from primary to secondary.
type Reconciler struct {
	site      string
	sshHost   string
	sshCfg    sshexec.Config
	pathPairs []PathPair
	dryRun    bool
	runner    localcmd.Runner
	self      rsyncpull.Identity
}

// PathPair describes a source path on the primary and its corresponding
// destination on the secondary.
type PathPair struct {
	Src string
	Dst string
	// Owner is the local account that writes Dst.
	Owner string
}

// New creates an FS storage reconciler from the primary/secondary configs.
func New(primary, secondary *config.SiteConfig, site string, dryRun bool, sshCfg sshexec.Config) *Reconciler {
	r := &Reconciler{
		site:    site,
		sshHost: primary.SSHHost,
		sshCfg:  sshCfg,
		dryRun:  dryRun,
		runner:  localcmd.Default,
		self:    rsyncpull.Self(),
	}

	for _, p := range primary.ObjectStore.FSPaths {
		r.pathPairs = append(r.pathPairs, PathPair{Src: p, Dst: p, Owner: rsyncpull.GitUser})
	}

	if primary.Registry != nil && primary.Registry.Mode == "fs" && primary.Registry.FSPath != "" {
		dst := primary.Registry.FSPath
		if secondary.Registry != nil && secondary.Registry.FSPath != "" {
			dst = secondary.Registry.FSPath
		}
		r.pathPairs = append(r.pathPairs, PathPair{
			Src:   primary.Registry.FSPath,
			Dst:   dst,
			Owner: rsyncpull.RegistryUser,
		})
	}

	return r
}

// WithRunner returns a copy of r with the given localcmd.Runner.
func (r *Reconciler) WithRunner(runner localcmd.Runner) *Reconciler {
	cp := *r
	cp.runner = runner
	return &cp
}

// PathPairs returns the configured path pairs (for test inspection).
func (r *Reconciler) PathPairs() []PathPair { return r.pathPairs }

func (r *Reconciler) Name() string { return reconciler.QualifyName(name, r.site) }

// Reconcile rsyncs each path pair sequentially.
func (r *Reconciler) Reconcile(ctx context.Context) reconciler.Result {
	if len(r.pathPairs) == 0 {
		return reconciler.Result{OK: true, Detail: "no fs paths configured"}
	}

	start := time.Now()
	failed := 0
	repaired := 0
	skipped := 0

	for _, pair := range r.pathPairs {
		select {
		case <-ctx.Done():
			return reconciler.Result{OK: false, Detail: "cancelled", Remaining: len(r.pathPairs)}
		default:
		}
		switch err := r.rsyncPath(ctx, pair); {
		case err == nil:
			repaired++
		case errors.Is(err, errPathMissing):
			skipped++
			metrics.DriftTotal.WithLabelValues(name+":"+pair.Src, "warning").Inc()
		default:
			failed++
			metrics.DriftTotal.WithLabelValues(r.Name(), "critical").Inc()
			log.Error().Str("path", pair.Src).Str("error", logging.CommandOutput(err.Error())).
				Msg("could not sync this fs_paths entry")
		}
	}

	elapsed := time.Since(start)
	resultStr := "ok"
	if failed > 0 {
		resultStr = "error"
	}
	metrics.SyncDurationSeconds.WithLabelValues(r.Name(), resultStr).Observe(elapsed.Seconds())

	if failed > 0 {
		return reconciler.Result{
			OK: false,
			Detail: fmt.Sprintf("rsynced %d/%d paths in %s (%d failed, %d missing on primary)",
				repaired, len(r.pathPairs), elapsed, failed, skipped),
			Repaired:  repaired,
			Remaining: failed,
		}
	}
	metrics.LastSyncTimestamp.WithLabelValues(r.Name()).Set(float64(time.Now().Unix()))
	detail := fmt.Sprintf("rsynced %d paths in %s", repaired, elapsed)
	if skipped > 0 {
		detail += fmt.Sprintf(" (%d configured paths do not exist on the primary)", skipped)
	}
	return reconciler.Result{
		OK:       true,
		Detail:   detail,
		Repaired: repaired,
	}
}

func (r *Reconciler) rsyncPath(ctx context.Context, pair PathPair) error {
	ep, err := sshexec.ParseEndpoint(r.sshHost)
	if err != nil {
		return err
	}
	sshCmd, err := r.sshCfg.SSHString(r.sshHost)
	if err != nil {
		return err
	}
	cmd, args, err := r.self.Command(rsyncpull.Spec{
		SSHCommand:  sshCmd,
		Destination: ep.Destination(),
		Source:      pair.Src,
		Target:      pair.Dst,
		Owner:       pair.Owner,
		DryRun:      r.dryRun,
	})
	if err != nil {
		return err
	}

	out, err := localcmd.RunWith(ctx, r.runner, cmd, args, nil)
	if err != nil {
		errStr := strings.TrimSpace(string(out))
		if strings.Contains(errStr, "change_dir") &&
			strings.Contains(errStr, "No such file or directory") {
			// A configured path that does not exist on the primary is
			// almost always a typo in fs_paths. Counting it as synced
			// made a misconfigured deployment report "rsynced 4 paths"
			// while replicating three. Not fatal — some GitLab installs
			// legitimately lack e.g. an lfs-objects directory — but it
			// must be visible and must not count as work done.
			log.Warn().Str("path", pair.Src).Str("output", logging.CommandOutput(errStr)).
				Msg("fs_paths entry does not exist on the primary; skipped")
			return errPathMissing
		}
		return fmt.Errorf("rsync %s: %w: %s", pair.Src, err, errStr)
	}
	return nil
}

// errPathMissing marks a path that was skipped rather than replicated.
var errPathMissing = errors.New("path does not exist on the primary")
