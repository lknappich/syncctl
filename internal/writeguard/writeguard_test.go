package writeguard

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/lknappich/syncctl/internal/metrics"
	"github.com/lknappich/syncctl/internal/reconciler"
)

// site is the PostgreSQL state of the site being written to.
type site struct {
	promoted    atomic.Bool
	unreachable atomic.Bool
}

func (s *site) state(context.Context) (bool, error) {
	if s.unreachable.Load() {
		return false, errors.New("connection refused")
	}
	return !s.promoted.Load(), nil
}

type writer struct {
	name     string
	writes   atomic.Int32
	started  chan struct{} // closed when a write is running; nil: return at once
	stubborn chan struct{} // ignores cancellation until closed
}

func (w *writer) Name() string { return w.name }

func (w *writer) Reconcile(ctx context.Context) reconciler.Result {
	w.writes.Add(1)
	if w.started != nil {
		close(w.started)
		if w.stubborn != nil {
			<-w.stubborn
		} else {
			<-ctx.Done()
		}
	}
	return reconciler.Result{OK: true}
}

type fetcher struct{ writer }

func (f *fetcher) FetchProject(context.Context, string) error {
	f.writes.Add(1)
	return nil
}

func refusedGauge(t *testing.T, component string) float64 {
	t.Helper()
	reg := prometheus.NewRegistry()
	reg.MustRegister(metrics.SyncRefused)
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, family := range families {
		for _, m := range family.GetMetric() {
			if m.GetLabel()[0].GetValue() == component {
				return m.GetGauge().GetValue()
			}
		}
	}
	t.Fatalf("no sync_refused series for %s", component)
	return 0
}

func TestRefusesToWrite(t *testing.T) {
	for name, tc := range map[string]struct {
		breakIt func(*site)
		want    string
	}{
		"promoted":    {func(s *site) { s.promoted.Store(true) }, "not in recovery"},
		"unreachable": {func(s *site) { s.unreachable.Store(true) }, "secondaries[].postgres"},
	} {
		t.Run(name, func(t *testing.T) {
			s := &site{}
			w := &writer{name: "refused_" + name}
			rec := Wrap(w, NewGate(), only(s))

			if res := rec.Reconcile(context.Background()); !res.OK || w.writes.Load() != 1 {
				t.Fatalf("standby: %+v, writes %d", res, w.writes.Load())
			}
			tc.breakIt(s)
			res := rec.Reconcile(context.Background())
			if w.writes.Load() != 1 {
				t.Fatal("wrote although the state changed since the last sweep")
			}
			if res.OK || res.Remaining == 0 || !strings.Contains(res.Detail, tc.want) {
				t.Errorf("result %+v, want not OK naming %q", res, tc.want)
			}
			if v := refusedGauge(t, w.name); v != 1 {
				t.Errorf("sync_refused = %v, want 1", v)
			}
			s.promoted.Store(false)
			s.unreachable.Store(false)
			rec.Reconcile(context.Background())
			if v := refusedGauge(t, w.name); v != 0 {
				t.Errorf("sync_refused = %v after recovery, want 0", v)
			}
		})
	}
}

func TestFetchProjectIsGuarded(t *testing.T) {
	s := &site{}
	f := &fetcher{writer{name: "fetch"}}
	guarded, ok := Wrap(f, NewGate(), only(s)).(ProjectFetcher)
	if !ok {
		t.Fatal("the wrapper lost FetchProject")
	}
	if err := guarded.FetchProject(context.Background(), "a/b"); err != nil || f.writes.Load() != 1 {
		t.Fatalf("standby: %v, writes %d", err, f.writes.Load())
	}
	s.promoted.Store(true)
	if err := guarded.FetchProject(context.Background(), "a/b"); !errors.Is(err, ErrRefused) || f.writes.Load() != 1 {
		t.Fatalf("promoted: %v, writes %d", err, f.writes.Load())
	}
	if _, ok := Wrap(&writer{}, NewGate(), only(s)).(ProjectFetcher); ok {
		t.Error("a reconciler without FetchProject must not gain it")
	}
}

// startWrite runs a sweep that lasts until it is cancelled.
func startWrite(rec reconciler.Reconciler, w *writer) <-chan reconciler.Result {
	done := make(chan reconciler.Result, 1)
	go func() { done <- rec.Reconcile(context.Background()) }()
	<-w.started
	return done
}

func await(t *testing.T, done <-chan reconciler.Result) reconciler.Result {
	t.Helper()
	select {
	case res := <-done:
		return res
	case <-time.After(5 * time.Second):
		t.Fatal("the running write was not stopped")
		return reconciler.Result{}
	}
}

// A serve process learns of a manual failover only from the database.
func TestStopsARunningWriteWhenTheSiteIsPromoted(t *testing.T) {
	for name, breakIt := range map[string]func(*site){
		"promoted":    func(s *site) { s.promoted.Store(true) },
		"unreachable": func(s *site) { s.unreachable.Store(true) },
	} {
		t.Run(name, func(t *testing.T) {
			s := &site{}
			w := &writer{name: "running_" + name, started: make(chan struct{})}
			rec := wrap(w, NewGate(), only(s), time.Millisecond)
			done := startWrite(rec, w)
			breakIt(s)
			if res := await(t, done); res.OK {
				t.Errorf("result %+v, want not OK", res)
			}
		})
	}
}

func TestGateStopsRunningWritesAndRefusesNewOnes(t *testing.T) {
	s := &site{}
	gate := NewGate()
	w := &writer{name: "gated", started: make(chan struct{})}
	rec := Wrap(w, gate, only(s))
	done := startWrite(rec, w)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := gate.Close(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case res := <-done:
		if res.OK {
			t.Errorf("stopped write reported %+v", res)
		}
	case <-time.After(time.Second):
		t.Fatal("Close returned while the write was still running")
	}
	w.started = nil
	if res := rec.Reconcile(context.Background()); res.OK || w.writes.Load() != 1 {
		t.Errorf("closed gate: %+v, writes %d", res, w.writes.Load())
	}
	gate.Open()
	if res := rec.Reconcile(context.Background()); !res.OK {
		t.Errorf("reopened gate: %+v", res)
	}
}

func TestGateCloseReportsAWriteThatDoesNotStop(t *testing.T) {
	gate := NewGate()
	w := &writer{name: "stubborn", started: make(chan struct{}), stubborn: make(chan struct{})}
	done := startWrite(Wrap(w, gate, only(&site{})), w)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := gate.Close(ctx); err == nil {
		t.Error("Close succeeded with a write still running")
	}
	close(w.stubborn)
	await(t, done)
}

func only(s *site) []Replica { return []Replica{{Name: "s", State: s.state}} }

func two(s1, s2 *site) []Replica {
	return []Replica{{Name: "s1", State: s1.state}, {Name: "s2", State: s2.state}}
}

// The write of s2's entry goes to the same disk as s1's.
func TestAnyReplicaStopsTheWritesOfAll(t *testing.T) {
	for name, breakIt := range map[string]func(*site){
		"promoted":    func(s *site) { s.promoted.Store(true) },
		"unreachable": func(s *site) { s.unreachable.Store(true) },
	} {
		t.Run(name, func(t *testing.T) {
			s1, s2 := &site{}, &site{}
			w := &writer{name: "other_" + name, started: make(chan struct{})}
			rec := wrap(w, NewGate(), two(s1, s2), time.Millisecond)
			done := startWrite(rec, w)
			breakIt(s1)
			if res := await(t, done); res.OK || !strings.Contains(res.Detail, "secondary s1") {
				t.Errorf("running write: %+v", res)
			}
			w.started = nil
			res := rec.Reconcile(context.Background())
			if w.writes.Load() != 1 || res.OK || !strings.Contains(res.Detail, "secondary s1") {
				t.Errorf("next sweep: writes %d, %+v", w.writes.Load(), res)
			}
		})
	}
}

// meet answers only once both replicas are being asked.
func meet(mine, other chan struct{}) State {
	var once sync.Once
	return func(ctx context.Context) (bool, error) {
		once.Do(func() { close(mine) })
		select {
		case <-other:
			return true, nil
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}
}

func TestReplicasAreAskedConcurrently(t *testing.T) {
	a, b := make(chan struct{}), make(chan struct{})
	rec := Wrap(&writer{name: "concurrent"}, NewGate(),
		[]Replica{{Name: "s1", State: meet(a, b)}, {Name: "s2", State: meet(b, a)}})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if res := rec.Reconcile(ctx); !res.OK {
		t.Errorf("%+v", res)
	}
}

// A replica that never answers must not hide that another was promoted.
func TestPromotionIsNoticedWhileAnotherReplicaHangs(t *testing.T) {
	s1 := &site{}
	var hang atomic.Bool
	replicas := []Replica{{Name: "s1", State: s1.state}, {Name: "s2", State: func(ctx context.Context) (bool, error) {
		if hang.Load() {
			<-ctx.Done()
		}
		return true, ctx.Err()
	}}}
	w := &writer{name: "hang", started: make(chan struct{})}
	done := startWrite(wrap(w, NewGate(), replicas, time.Millisecond), w)
	hang.Store(true)
	s1.promoted.Store(true)
	if res := await(t, done); !strings.Contains(res.Detail, "secondary s1") {
		t.Errorf("%+v", res)
	}
}
