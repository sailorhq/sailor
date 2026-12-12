// This test file is package reconcile (not reconcile_test): run/runAsLeader
// and the leaseAcquirer/leaseHandle interfaces they take are unexported, and
// faking them deterministically is exactly what makes the loop's SCHEDULING
// testable at all without a real Postgres connection or real wall-clock
// sleeps -- see the package doc's testing/synctest usage below.
package reconcile

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	plugrpc "github.com/sailorhq/plug/sdk/proto"
	"github.com/sailorhq/sailor/internal/signal"
	"github.com/sailorhq/sailor/internal/store"
	"github.com/sailorhq/sailor/internal/store/memstore"
	"go.uber.org/zap/zaptest"
)

// fakeLease is a leaseHandle a test controls directly: StillHeld answers
// whatever the test last set, so "leadership drops mid-tick" is reproducible
// on demand instead of hoped for.
type fakeLease struct {
	mu       sync.Mutex
	held     bool
	released int
}

func (f *fakeLease) StillHeld(context.Context) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.held
}
func (f *fakeLease) Release(context.Context) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.released++
	f.held = false
}
func (f *fakeLease) drop() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.held = false
}

// fakeAcquirer hands out leases (or refusals, or errors) exactly as a test
// script dictates, and counts attempts.
type fakeAcquirer struct {
	mu       sync.Mutex
	script   []acquireResult
	attempts int
}

type acquireResult struct {
	lease *fakeLease
	ok    bool
	err   error
}

func (a *fakeAcquirer) TryAcquire(context.Context) (leaseHandle, bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.attempts++
	if len(a.script) == 0 {
		// Steady state once the script runs out: keep refusing, so the loop
		// just keeps retrying rather than panicking on an empty slice.
		return nil, false, nil
	}
	r := a.script[0]
	a.script = a.script[1:]
	if r.lease == nil {
		return nil, r.ok, r.err
	}
	return r.lease, r.ok, r.err
}

func newReconciler(t *testing.T) *Reconciler {
	t.Helper()
	s := memstore.New()
	t.Cleanup(func() { _ = s.Close() })
	return &Reconciler{Store: s, Observer: &fakeObserverNoOp{}, Breaker: NewBreaker(), Log: zaptest.NewLogger(t)}
}

// fakeObserverNoOp satisfies Observer without ever being called -- these
// loop tests seed no targets at all, so Tick has nothing to observe through
// it; it exists purely to satisfy the field.
type fakeObserverNoOp struct{}

func (fakeObserverNoOp) Observe(context.Context, string, *plugrpc.ObserveRequest) (signal.ObserveResult, error) {
	panic("Observe must not be called: these loop tests seed no publish targets at all")
}

func (fakeObserverNoOp) CapabilitiesOf(string) (signal.Capabilities, bool) {
	return signal.Capabilities{}, false
}

// countingStore wraps a store.Store and counts Begin calls -- with zero
// projects seeded, Tick issues exactly one Begin per call (for
// ListProjects, whose empty result short-circuits everything after), so
// this doubles as a tick counter without instrumenting Reconciler itself.
type countingStore struct {
	store.Store
	n *int64
}

func (c countingStore) Begin(ctx context.Context, fn func(store.Tx) error) error {
	atomic.AddInt64(c.n, 1)
	return c.Store.Begin(ctx, fn)
}

// TestRun_NonLeaderRetriesOnLeaseRetryInterval verifies the non-leader
// steady state: refused attempts keep retrying on exactly
// LeaseRetryInterval, no faster and no slower.
func TestRun_NonLeaderRetriesOnLeaseRetryInterval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		acquirer := &fakeAcquirer{}
		r := newReconciler(t)
		cfg := LoopConfig{TickInterval: time.Second, LeaseRetryInterval: 5 * time.Second}

		ctx, cancel := context.WithCancel(context.Background())
		go run(ctx, acquirer, r, cfg)

		// Let several retry intervals pass.
		time.Sleep(22 * time.Second)
		synctest.Wait()

		cancel()
		synctest.Wait()

		acquirer.mu.Lock()
		attempts := acquirer.attempts
		acquirer.mu.Unlock()

		// t=0 (first attempt), 5, 10, 15, 20 -> 5 attempts by t=22s.
		if attempts != 5 {
			t.Errorf("expected 5 acquisition attempts over 22s at a 5s retry interval, got %d", attempts)
		}
	})
}

// TestRun_LeaderTicksOnTickInterval verifies the leader steady state: once
// acquired, Tick runs on TickInterval, not LeaseRetryInterval.
func TestRun_LeaderTicksOnTickInterval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lease := &fakeLease{held: true}
		acquirer := &fakeAcquirer{script: []acquireResult{{lease: lease, ok: true}}}
		r := newReconciler(t)
		cfg := LoopConfig{TickInterval: 2 * time.Second, LeaseRetryInterval: 30 * time.Second}

		var ticks int64
		r.Store = countingStore{Store: r.Store, n: &ticks}

		ctx, cancel := context.WithCancel(context.Background())
		go run(ctx, acquirer, r, cfg)

		time.Sleep(9 * time.Second)
		synctest.Wait()
		cancel()
		synctest.Wait()

		// Tick #1 runs immediately on acquiring leadership (t=0), then every
		// 2s: t=0,2,4,6,8 -> 5 ticks by t=9s.
		got := atomic.LoadInt64(&ticks)
		if got != 5 {
			t.Errorf("expected 5 ticks over 9s at a 2s tick interval, got %d", got)
		}
	})
}

// TestRun_LostLeadershipTriggersReacquisition verifies that StillHeld
// returning false stops the leader loop and the OUTER loop goes back to
// attempting acquisition on LeaseRetryInterval, not forgetting to retry.
func TestRun_LostLeadershipTriggersReacquisition(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lease := &fakeLease{held: true}
		acquirer := &fakeAcquirer{script: []acquireResult{{lease: lease, ok: true}}}
		r := newReconciler(t)
		cfg := LoopConfig{TickInterval: time.Second, LeaseRetryInterval: 3 * time.Second}

		ctx, cancel := context.WithCancel(context.Background())
		go run(ctx, acquirer, r, cfg)

		// Hold leadership briefly, then drop it.
		time.Sleep(2 * time.Second)
		synctest.Wait()
		lease.drop()

		// Give the loop time to notice StillHeld is false and attempt a
		// fresh acquisition.
		time.Sleep(4 * time.Second)
		synctest.Wait()

		cancel()
		synctest.Wait()

		acquirer.mu.Lock()
		attempts := acquirer.attempts
		acquirer.mu.Unlock()
		if attempts < 2 {
			t.Errorf("expected at least 2 acquisition attempts (initial + after losing leadership), got %d", attempts)
		}
	})
}
