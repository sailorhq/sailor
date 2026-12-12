package reconcile_test

import (
	"context"
	"testing"
	"time"

	plugrpc "github.com/sailorhq/plug/sdk/proto"
	"github.com/sailorhq/sailor/internal/publishstatus"
	"github.com/sailorhq/sailor/internal/reconcile"
	"github.com/sailorhq/sailor/internal/signal"
	"github.com/sailorhq/sailor/internal/store"
	"github.com/sailorhq/sailor/internal/store/memstore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"
)

// fakeObserver is a hand-rolled reconcile.Observer -- deliberately NOT a
// *signal.PlugManager, so these tests cannot accidentally depend on gRPC or
// a real fake-plug listener. The orchestration under test (Tick) only ever
// calls what Observer declares.
type fakeObserver struct {
	caps      map[string]signal.Capabilities
	observe   func(ctx context.Context, plug string, req *plugrpc.ObserveRequest) (signal.ObserveResult, error)
	callCount int
}

func (f *fakeObserver) CapabilitiesOf(plug string) (signal.Capabilities, bool) {
	c, ok := f.caps[plug]
	return c, ok
}

func (f *fakeObserver) Observe(ctx context.Context, plug string, req *plugrpc.ObserveRequest) (signal.ObserveResult, error) {
	f.callCount++
	return f.observe(ctx, plug, req)
}

func v2Caps() signal.Capabilities {
	return signal.Capabilities{
		ProtocolVersion: 2, SupportsObserve: true, SupportsPlan: true, RendersVerbatim: true,
		Health: publishstatus.PlugHealthy,
	}
}

const testNs, testApp, testResource = "payments", "api", "config"

func seedTarget(t *testing.T, s store.Store, target store.PublishTarget) {
	t.Helper()
	key := store.NewProjectKey(testNs, testApp)
	require.NoError(t, s.Begin(context.Background(), func(tx store.Tx) error {
		if _, err := tx.GetProject(key); err != nil {
			if err := tx.CreateProject(store.Project{Ns: testNs, App: testApp}); err != nil {
				return err
			}
		}
		if _, err := tx.GetResource(key, testResource); err != nil {
			if err := tx.CreateResource(key, store.Resource{Name: testResource, Lang: "json"}); err != nil {
				return err
			}
		}
		return tx.UpsertPublishTarget(key, target)
	}))
}

func getTarget(t *testing.T, s store.Store, uri string) store.PublishTarget {
	t.Helper()
	key := store.NewProjectKey(testNs, testApp)
	var out store.PublishTarget
	require.NoError(t, s.Begin(context.Background(), func(tx store.Tx) error {
		var err error
		out, err = tx.GetPublishTarget(key, testResource, uri)
		return err
	}))
	return out
}

func TestTick_ObservesADueTargetAndRecordsInSync(t *testing.T) {
	s := memstore.New()
	t.Cleanup(func() { _ = s.Close() })

	seedTarget(t, s, store.PublishTarget{
		Resource: testResource, TargetURI: "k8s://mumbai/config", Plug: "k8s",
		Desired:   desiredAt("sha256:abc", 1, time.Now().Add(-time.Hour)),
		SyncState: publishstatus.Pending,
	})

	observer := &fakeObserver{
		caps: map[string]signal.Capabilities{"k8s": v2Caps()},
		observe: func(context.Context, string, *plugrpc.ObserveRequest) (signal.ObserveResult, error) {
			return signal.ObserveResult{
				Succeeded: true, Health: publishstatus.PlugHealthy,
				Observed: publishstatus.Observed{
					Known: true, Presence: publishstatus.PresencePresent,
					Version: 1, PayloadDigest: "sha256:abc", At: time.Now(),
				},
			}, nil
		},
	}

	r := &reconcile.Reconciler{Store: s, Observer: observer, Breaker: reconcile.NewBreaker(), Log: zaptest.NewLogger(t)}
	require.NoError(t, r.Tick(context.Background()))

	assert.Equal(t, 1, observer.callCount)
	got := getTarget(t, s, "k8s://mumbai/config")
	assert.Equal(t, publishstatus.InSync, got.SyncState)
}

func TestTick_SkipsATargetNotYetDue(t *testing.T) {
	s := memstore.New()
	t.Cleanup(func() { _ = s.Close() })

	seedTarget(t, s, store.PublishTarget{
		Resource: testResource, TargetURI: "k8s://mumbai/config", Plug: "k8s",
		Desired:   desiredAt("sha256:abc", 1, time.Now().Add(-time.Hour)),
		Observed:  publishstatus.Observed{Known: true, Presence: publishstatus.PresencePresent, Version: 1, PayloadDigest: "sha256:abc", At: time.Now()},
		SyncState: publishstatus.InSync, // just checked; not due again for 5m
	})

	observer := &fakeObserver{
		caps: map[string]signal.Capabilities{"k8s": v2Caps()},
		observe: func(context.Context, string, *plugrpc.ObserveRequest) (signal.ObserveResult, error) {
			t.Fatal("Observe must not be called for a target that is not yet due")
			return signal.ObserveResult{}, nil
		},
	}

	r := &reconcile.Reconciler{Store: s, Observer: observer, Breaker: reconcile.NewBreaker(), Log: zaptest.NewLogger(t)}
	require.NoError(t, r.Tick(context.Background()))
	assert.Equal(t, 0, observer.callCount)
}

func TestTick_TransportFailureOpensBreakerAndMarksUnreachable(t *testing.T) {
	s := memstore.New()
	t.Cleanup(func() { _ = s.Close() })

	seedTarget(t, s, store.PublishTarget{
		Resource: testResource, TargetURI: "k8s://mumbai/config", Plug: "k8s",
		Desired:   desiredAt("sha256:abc", 1, time.Now().Add(-time.Hour)),
		SyncState: publishstatus.Pending,
	})

	observer := &fakeObserver{
		caps: map[string]signal.Capabilities{"k8s": v2Caps()},
		observe: func(context.Context, string, *plugrpc.ObserveRequest) (signal.ObserveResult, error) {
			return signal.ObserveResult{Succeeded: false, Health: publishstatus.PlugUnreachable}, nil
		},
	}

	breaker := reconcile.NewBreaker()
	r := &reconcile.Reconciler{Store: s, Observer: observer, Breaker: breaker, Log: zaptest.NewLogger(t)}

	for i := 0; i < reconcile.BreakerThreshold; i++ {
		require.NoError(t, r.Tick(context.Background()))
		// Force every target due again regardless of the cadence the
		// previous tick just set, so each loop iteration is a genuine
		// re-check rather than being skipped by IsDue.
		require.NoError(t, s.Begin(context.Background(), func(tx store.Tx) error {
			target, err := tx.GetPublishTarget(store.NewProjectKey(testNs, testApp), testResource, "k8s://mumbai/config")
			if err != nil {
				return err
			}
			target.Observed.At = time.Time{}
			return tx.UpsertPublishTarget(store.NewProjectKey(testNs, testApp), target)
		}))
	}

	assert.True(t, breaker.Open("k8s"), "the breaker must open after BreakerThreshold transport failures")
	got := getTarget(t, s, "k8s://mumbai/config")
	assert.Equal(t, publishstatus.Unknown, got.SyncState)
	assert.Equal(t, publishstatus.ReasonPlugUnreachable, got.UnknownReason)
}

func TestTick_OpenBreakerSkipsObservingEntirely(t *testing.T) {
	s := memstore.New()
	t.Cleanup(func() { _ = s.Close() })

	seedTarget(t, s, store.PublishTarget{
		Resource: testResource, TargetURI: "k8s://mumbai/config", Plug: "k8s",
		Desired:   desiredAt("sha256:abc", 1, time.Now().Add(-time.Hour)),
		SyncState: publishstatus.Pending,
	})

	observer := &fakeObserver{
		caps: map[string]signal.Capabilities{"k8s": v2Caps()},
		observe: func(context.Context, string, *plugrpc.ObserveRequest) (signal.ObserveResult, error) {
			t.Fatal("Observe must not be called while the breaker is open")
			return signal.ObserveResult{}, nil
		},
	}

	breaker := reconcile.NewBreaker()
	for i := 0; i < reconcile.BreakerThreshold; i++ {
		breaker.RecordFailure("k8s")
	}
	require.True(t, breaker.Open("k8s"))

	r := &reconcile.Reconciler{Store: s, Observer: observer, Breaker: breaker, Log: zaptest.NewLogger(t)}
	require.NoError(t, r.Tick(context.Background()))
	assert.Equal(t, 0, observer.callCount)
}

func TestTick_NoVerifyCapabilityIssuesNoRPCAndStaysUnknown(t *testing.T) {
	s := memstore.New()
	t.Cleanup(func() { _ = s.Close() })

	seedTarget(t, s, store.PublishTarget{
		Resource: testResource, TargetURI: "legacy://alias", Plug: "legacy",
		Desired:   desiredAt("sha256:abc", 1, time.Now().Add(-time.Hour)),
		SyncState: publishstatus.Pending,
	})

	observer := &fakeObserver{
		caps: map[string]signal.Capabilities{"legacy": {ProtocolVersion: 1, Health: publishstatus.PlugHealthy}}, // SupportsObserve: false
		observe: func(context.Context, string, *plugrpc.ObserveRequest) (signal.ObserveResult, error) {
			t.Fatal("Observe must not be called against a plug that does not support it")
			return signal.ObserveResult{}, nil
		},
	}

	r := &reconcile.Reconciler{Store: s, Observer: observer, Breaker: reconcile.NewBreaker(), Log: zaptest.NewLogger(t)}
	require.NoError(t, r.Tick(context.Background()))

	assert.Equal(t, 0, observer.callCount)
	got := getTarget(t, s, "legacy://alias")
	assert.Equal(t, publishstatus.Unknown, got.SyncState)
	assert.Equal(t, publishstatus.ReasonNoVerifyCapability, got.UnknownReason)
}

func TestTick_CallsOnTickExactlyOncePerCall(t *testing.T) {
	s := memstore.New()
	t.Cleanup(func() { _ = s.Close() })

	var calls int
	r := &reconcile.Reconciler{
		Store: s, Observer: &fakeObserver{caps: map[string]signal.Capabilities{}}, Breaker: reconcile.NewBreaker(),
		Log: zaptest.NewLogger(t), OnTick: func() { calls++ },
	}
	require.NoError(t, r.Tick(context.Background()))
	require.NoError(t, r.Tick(context.Background()))

	assert.Equal(t, 2, calls)
}

func TestTick_DriftTransitionAppendsADriftEvent(t *testing.T) {
	s := memstore.New()
	t.Cleanup(func() { _ = s.Close() })

	seedTarget(t, s, store.PublishTarget{
		Resource: testResource, TargetURI: "k8s://mumbai/config", Plug: "k8s",
		Desired:   desiredAt("sha256:abc", 1, time.Now().Add(-time.Hour)),
		SyncState: publishstatus.Pending,
	})

	observer := &fakeObserver{
		caps: map[string]signal.Capabilities{"k8s": v2Caps()},
		observe: func(context.Context, string, *plugrpc.ObserveRequest) (signal.ObserveResult, error) {
			return signal.ObserveResult{
				Succeeded: true, Health: publishstatus.PlugHealthy,
				Observed: publishstatus.Observed{
					Known: true, Presence: publishstatus.PresencePresent,
					Version: 1, PayloadDigest: "sha256:DIFFERENT", Owner: "kubectl-edit", At: time.Now(),
				},
			}, nil
		},
	}

	r := &reconcile.Reconciler{Store: s, Observer: observer, Breaker: reconcile.NewBreaker(), Log: zaptest.NewLogger(t)}
	require.NoError(t, r.Tick(context.Background()))

	key := store.NewProjectKey(testNs, testApp)
	var events []store.DriftEvent
	require.NoError(t, s.Begin(context.Background(), func(tx store.Tx) error {
		var err error
		events, err = tx.ListDriftEvents(key, testResource, 10)
		return err
	}))
	require.Len(t, events, 1)
	assert.Equal(t, store.DriftKindDrifted, events[0].Kind)
}
