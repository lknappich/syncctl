// Package writeguard keeps the reconcilers from writing to a site that is
// no longer a replica. After a promotion the config still names the old
// primary as the source, and copying from it (rsync --delete, git fetch
// --prune) destroys what the new primary has accepted since.
package writeguard

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lknappich/syncctl/internal/metrics"
	"github.com/lknappich/syncctl/internal/reconciler"
)

// ErrRefused is wrapped by every reason for not writing.
var ErrRefused = errors.New("not writing to this site")

// State reports whether the PostgreSQL of a site is still in recovery.
type State func(context.Context) (inRecovery bool, err error)

// Replica is a configured secondary. The guarded writes go to the local disk
// and syncctl does not know which replica that is, so all of them must be
// standbys, whichever one a reconciler is configured for.
type Replica struct {
	Name  string
	State State
}

// ProjectFetcher is the write a webhook triggers.
type ProjectFetcher interface {
	FetchProject(ctx context.Context, projectPath string) error
}

const (
	stateTimeout = 10 * time.Second
	// How often a running write checks that the site is still a standby.
	watchInterval = 2 * time.Second
)

// Gate stops all guarded writes of this process, for a promotion that the
// process runs itself.
type Gate struct {
	mu      sync.Mutex
	closed  bool
	next    int
	running map[int]context.CancelCauseFunc
	// idle is closed when the last running write ends; nil while nobody waits.
	idle chan struct{}
}

// NewGate returns an open gate.
func NewGate() *Gate { return &Gate{running: map[int]context.CancelCauseFunc{}} }

var errGateClosed = fmt.Errorf("%w: a failover is running or has run in this process; "+
	"restart it once the config names the sites' roles correctly", ErrRefused)

func (g *Gate) enter(ctx context.Context) (context.Context, func(), error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return nil, nil, errGateClosed
	}
	ctx, cancel := context.WithCancelCause(ctx)
	id := g.next
	g.next++
	g.running[id] = cancel
	return ctx, func() {
		g.mu.Lock()
		delete(g.running, id)
		if len(g.running) == 0 && g.idle != nil {
			close(g.idle)
			g.idle = nil
		}
		g.mu.Unlock()
		cancel(nil)
	}, nil
}

// Close refuses new writes, cancels the running ones and returns once they
// have ended.
func (g *Gate) Close(ctx context.Context) error {
	g.mu.Lock()
	g.closed = true
	for _, cancel := range g.running {
		cancel(errGateClosed)
	}
	if len(g.running) == 0 {
		g.mu.Unlock()
		return nil
	}
	if g.idle == nil {
		g.idle = make(chan struct{})
	}
	idle := g.idle
	g.mu.Unlock()

	select {
	case <-idle:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("running sync did not stop: %w", ctx.Err())
	}
}

// Open allows writes again, after a promotion that changed nothing.
func (g *Gate) Open() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.closed = false
}

type guarded struct {
	reconciler.Reconciler
	gate     *Gate
	replicas []Replica
	watch    time.Duration
}

type guardedFetcher struct {
	guarded
	fetcher ProjectFetcher
}

// Wrap returns rec guarded by gate and the state of every replica. A rec that is also a
// ProjectFetcher stays one, guarded the same way.
func Wrap(rec reconciler.Reconciler, gate *Gate, replicas []Replica) reconciler.Reconciler {
	return wrap(rec, gate, replicas, watchInterval)
}

func wrap(rec reconciler.Reconciler, gate *Gate, replicas []Replica, watch time.Duration) reconciler.Reconciler {
	g := guarded{Reconciler: rec, gate: gate, replicas: replicas, watch: watch}
	if f, ok := rec.(ProjectFetcher); ok {
		return &guardedFetcher{guarded: g, fetcher: f}
	}
	return &g
}

// Reconcile implements reconciler.Reconciler.
func (g *guarded) Reconcile(ctx context.Context) reconciler.Result {
	var result reconciler.Result
	if err := g.run(ctx, func(ctx context.Context) { result = g.Reconciler.Reconcile(ctx) }); err != nil {
		return reconciler.Result{OK: false, Detail: err.Error(), Remaining: 1}
	}
	return result
}

// FetchProject implements ProjectFetcher.
func (g *guardedFetcher) FetchProject(ctx context.Context, projectPath string) error {
	var fetchErr error
	if err := g.run(ctx, func(ctx context.Context) { fetchErr = g.fetcher.FetchProject(ctx, projectPath) }); err != nil {
		return err
	}
	return fetchErr
}

// run calls write only while every replica is a standby, and cancels it as
// soon as that stops being certain.
func (g *guarded) run(ctx context.Context, write func(context.Context)) (err error) {
	defer func() {
		refused := 0.0
		if err != nil {
			refused = 1
			metrics.DriftTotal.WithLabelValues(g.Name(), "critical").Inc()
			log.Warn().Err(err).Str("reconciler", g.Name()).Msg("sync refused")
		}
		metrics.SyncRefused.WithLabelValues(g.Name()).Set(refused)
	}()

	ctx, leave, err := g.gate.enter(ctx)
	if err != nil {
		return err
	}
	defer leave()
	if err := g.checkAll(ctx); err != nil {
		return err
	}

	ctx, stop := context.WithCancelCause(ctx)
	var watchers sync.WaitGroup
	// One watcher per replica: one that does not answer must not delay
	// noticing that another was promoted.
	for _, r := range g.replicas {
		watchers.Go(func() {
			ticker := time.NewTicker(g.watch)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					if err := check(ctx, r); err != nil && ctx.Err() == nil {
						stop(err)
					}
				}
			}
		})
	}
	write(ctx)
	stop(nil)
	watchers.Wait()
	if cause := context.Cause(ctx); errors.Is(cause, ErrRefused) {
		return cause
	}
	return nil
}

// checkAll asks all replicas at once, so that several unreachable ones do not
// add up their timeouts, and returns the first reason not to write.
func (g *guarded) checkAll(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	answers := make(chan error, len(g.replicas))
	for _, r := range g.replicas {
		go func() { answers <- check(ctx, r) }()
	}
	for range g.replicas {
		if err := <-answers; err != nil {
			return err
		}
	}
	return nil
}

// price tells the operator why a replica other than the local one matters.
const price = "syncctl cannot tell which secondary is the local disk, so no git or file sync runs until every one is a standby"

func check(ctx context.Context, r Replica) error {
	ctx, cancel := context.WithTimeout(ctx, stateTimeout)
	defer cancel()
	inRecovery, err := r.State(ctx)
	switch {
	case err != nil:
		return fmt.Errorf("%w: cannot read whether PostgreSQL of secondary %s is still a standby: %w; "+
			"check that it is running and that its secondaries[].postgres in the config connects to it (%s)",
			ErrRefused, r.Name, err, price)
	case !inRecovery:
		return fmt.Errorf("%w: PostgreSQL of secondary %s is not in recovery, so it was promoted or never was a replica; "+
			"after a failover update the config to the new roles, otherwise run `syncctl pg setup` (%s)",
			ErrRefused, r.Name, price)
	}
	return nil
}
