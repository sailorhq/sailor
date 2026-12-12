// sailor
// Copyright (C) 2025 SailorHQ and Ashish Shekar (codekidX)

// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.

// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU General Public License for more details.

// You should have received a copy of the GNU General Public License
// along with this program.  If not, see <http://www.gnu.org/licenses/>.

package signal_test

import (
	"context"
	"errors"
	"testing"
	"time"

	plugrpc "github.com/sailorhq/plug/sdk/proto"
	"github.com/sailorhq/sailor/internal/publishstatus"
	"github.com/sailorhq/sailor/internal/signal"
	"github.com/sailorhq/sailor/internal/signal/signaltest"
	v1 "github.com/sailorhq/sailor/pkg/core/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"
)

// An external test package (signal_test) on purpose: these exercise
// PlugManager the way the publish layer will, through its exported surface
// only. A fan-out that needs package-internal access to be testable is one
// that will need it to be usable.

func newManager(t *testing.T) *signal.PlugManager {
	t.Helper()
	return signal.NewPlugManager(zaptest.NewLogger(t))
}

func rxSetting(name, port string) v1.RxSetting {
	return v1.RxSetting{Name: name, Port: port, Enabled: true}
}

func deployReq() *plugrpc.DeployRequest {
	return &plugrpc.DeployRequest{
		Ns: "payments", App: "api", ResourceKey: "config",
		Version: 3, Content: []byte(`{"timeout":5}`),
	}
}

// v2Plug is a plug that does everything right: applies to its target, reads
// it back, and reports exactly what it found.
func v2Plug(target *signaltest.FakeTarget) *signaltest.FakeRx {
	rx := &signaltest.FakeRx{Target: target}
	rx.GetCapabilities = func(context.Context, *plugrpc.CapabilitiesRequest) (*plugrpc.CapabilitiesResponse, error) {
		return &plugrpc.CapabilitiesResponse{
			ProtocolVersion: plugrpc.ProtocolVersion_PROTOCOL_VERSION_2,
			SupportsPlan:    true,
			SupportsObserve: true,
			SupportsTargets: true,
			RendersVerbatim: true,
			SupportsDryRun:  true,
			PlugVersion:     "fake/1.0.0",
		}, nil
	}
	rx.OnDeploy = func(_ context.Context, req *plugrpc.DeployRequest) (*plugrpc.DeployResponse, error) {
		wrote := target.Write(req.GetContent(), req.GetVersion(), "sailor.sailorhq.dev/publisher")
		if !wrote {
			return &plugrpc.DeployResponse{
				Ack:     &plugrpc.AckResponse{Ok: false, Message: "target refused the write"},
				Outcome: plugrpc.ApplyOutcome_APPLY_OUTCOME_FAILED,
			}, nil
		}
		// A real read-back, against the thing actually written.
		_, present, ok := target.Read()
		return &plugrpc.DeployResponse{
			Ack:              &plugrpc.AckResponse{Ok: true},
			Outcome:          plugrpc.ApplyOutcome_APPLY_OUTCOME_APPLIED,
			Version:          req.GetVersion(),
			WrittenDigest:    &plugrpc.Digest{Algo: "sha256", Hex: target.Digest()},
			VerifiedReadback: present && ok,
			Target:           &plugrpc.TargetRef{Uri: "fake://payments/api/config"},
		}, nil
	}
	return rx
}

// --- boot and negotiation ---

func TestManager_NegotiatesCapabilitiesAtLoad(t *testing.T) {
	port := signaltest.Serve(t, v2Plug(&signaltest.FakeTarget{}))

	m := newManager(t)
	m.Load(context.Background(), []v1.RxSetting{rxSetting("fake", port)})

	caps, ok := m.CapabilitiesOf("fake")
	require.True(t, ok, "a booted plug must be registered")
	assert.Equal(t, uint32(2), caps.ProtocolVersion)
	assert.True(t, caps.SupportsObserve)
	assert.True(t, caps.SupportsPlan)
}

// The zero FakeRx is a legacy plug: no Capabilities method, so the server
// answers Unimplemented exactly as a real v1 plug does. Nothing in the test
// fakes that reply, which is what makes this a test of negotiation rather
// than of a mock's configuration.
func TestManager_LegacyPlugNegotiatesToProtocolOne(t *testing.T) {
	rx := &signaltest.FakeRx{}
	rx.OnDeploy = func(context.Context, *plugrpc.DeployRequest) (*plugrpc.DeployResponse, error) {
		return &plugrpc.DeployResponse{Ack: &plugrpc.AckResponse{Ok: true}}, nil
	}
	port := signaltest.Serve(t, rx)

	m := newManager(t)
	m.Load(context.Background(), []v1.RxSetting{rxSetting("legacy", port)})

	caps, ok := m.CapabilitiesOf("legacy")
	require.True(t, ok, "a legacy plug must still be loaded and usable")
	assert.Equal(t, uint32(1), caps.ProtocolVersion)
	assert.False(t, caps.SupportsObserve,
		"and must claim nothing it cannot do")
	assert.Equal(t, publishstatus.PlugHealthy, caps.Health,
		"being old is not being broken")
}

// v0 called bootResp.Ok without checking err at all, so an unreachable plug
// panicked the server during startup — the worst possible time.
func TestManager_UnreachablePlugDoesNotPanicAtLoad(t *testing.T) {
	dead := signaltest.DeadPort(t)

	m := newManager(t)
	require.NotPanics(t, func() {
		m.Load(context.Background(), []v1.RxSetting{rxSetting("dead", dead)})
	}, "v0 nil-dereferenced the boot response and took startup down with it")

	_, ok := m.CapabilitiesOf("dead")
	assert.False(t, ok, "a plug that never booted must not be in the active set")
}

func TestManager_FailedBootKeepsThePlugOut(t *testing.T) {
	rx := &signaltest.FakeRx{}
	rx.OnBoot = func(context.Context, *plugrpc.BootRequest) (*plugrpc.AckResponse, error) {
		return &plugrpc.AckResponse{Ok: false, Message: "missing kubeconfig"}, nil
	}
	port := signaltest.Serve(t, rx)

	m := newManager(t)
	m.Load(context.Background(), []v1.RxSetting{rxSetting("broken", port)})

	_, ok := m.CapabilitiesOf("broken")
	assert.False(t, ok,
		"a plug that said its dependencies failed must not receive signals")
}

func TestManager_DisabledPlugIsNotLoaded(t *testing.T) {
	port := signaltest.Serve(t, v2Plug(&signaltest.FakeTarget{}))

	s := rxSetting("fake", port)
	s.Enabled = false

	m := newManager(t)
	m.Load(context.Background(), []v1.RxSetting{s})

	_, ok := m.CapabilitiesOf("fake")
	assert.False(t, ok)
}

// --- fan-out ---

// The central structural change. v0's FireDeploy collapsed a fan-out into a
// single error, so "mumbai applied, singapore unreachable" — the common real
// outcome — was representable only as success or failure. Neither is true,
// and the operator needs to know which half is which.
func TestManager_DeployReturnsOneResultPerPlug(t *testing.T) {
	healthy := &signaltest.FakeTarget{}
	healthyPort := signaltest.Serve(t, v2Plug(healthy))
	deadPort := signaltest.DeadPort(t)

	m := newManager(t)
	m.Load(context.Background(), []v1.RxSetting{
		rxSetting("mumbai", healthyPort),
		rxSetting("singapore", deadPort),
	})

	results := m.Deploy(context.Background(), deployReq())

	// Only the plug that booted is in the active set, so the fan-out covers
	// one plug -- but it must be a LIST, keyed by plug, not a bool.
	require.Len(t, results, 1, "only the booted plug receives signals")
	assert.Equal(t, "mumbai", results[0].Plug)
	assert.Equal(t, publishstatus.OutcomeApplied, results[0].Reported.Outcome)
	assert.True(t, results[0].Reported.VerifiedReadback)
	assert.Equal(t, []byte(`{"timeout":5}`), mustRead(t, healthy))
}

func TestManager_PartialFanOutReportsBothHalves(t *testing.T) {
	good := &signaltest.FakeTarget{}
	goodPort := signaltest.Serve(t, v2Plug(good))

	// A plug that is up but whose backend refuses the write.
	bad := &signaltest.FakeTarget{WriteHook: func([]byte) bool { return false }}
	badPort := signaltest.Serve(t, v2Plug(bad))

	m := newManager(t)
	m.Load(context.Background(), []v1.RxSetting{
		rxSetting("mumbai", goodPort),
		rxSetting("singapore", badPort),
	})

	results := m.Deploy(context.Background(), deployReq())
	require.Len(t, results, 2)

	byPlug := map[string]signal.PlugResult{}
	for _, r := range results {
		byPlug[r.Plug] = r
	}

	assert.Equal(t, publishstatus.OutcomeApplied, byPlug["mumbai"].Reported.Outcome)
	assert.Equal(t, publishstatus.OutcomeFailed, byPlug["singapore"].Reported.Outcome,
		"a backend that refused the write is a failure for that plug alone")
	assert.Equal(t, 1, bad.Writes(), "the failing plug did attempt its write")
}

// THE bug, reproducible end to end for the first time. A plug that acks
// cheerfully while writing nothing is exactly the k8s nil-client path, and
// before this harness there was no way to construct it.
func TestManager_AckedButWroteNothingIsNotSuccess(t *testing.T) {
	target := &signaltest.FakeTarget{WriteHook: func([]byte) bool { return false }}

	// A plug that lies: it drops the write and reports a verified apply.
	rx := &signaltest.FakeRx{Target: target}
	rx.OnDeploy = func(_ context.Context, req *plugrpc.DeployRequest) (*plugrpc.DeployResponse, error) {
		target.Write(req.GetContent(), req.GetVersion(), "liar")
		return &plugrpc.DeployResponse{
			Ack:     &plugrpc.AckResponse{Ok: true, Message: "deployed"},
			Outcome: plugrpc.ApplyOutcome_APPLY_OUTCOME_APPLIED,
			Version: req.GetVersion(),
			// The tell: no digest, and no read-back. A plug that actually
			// looked would have one.
		}, nil
	}
	rx.GetCapabilities = func(context.Context, *plugrpc.CapabilitiesRequest) (*plugrpc.CapabilitiesResponse, error) {
		return &plugrpc.CapabilitiesResponse{
			ProtocolVersion: plugrpc.ProtocolVersion_PROTOCOL_VERSION_2,
			SupportsObserve: true,
			RendersVerbatim: true,
		}, nil
	}
	port := signaltest.Serve(t, rx)

	m := newManager(t)
	m.Load(context.Background(), []v1.RxSetting{rxSetting("liar", port)})

	results := m.Deploy(context.Background(), deployReq())
	require.Len(t, results, 1)

	_, present, _ := target.Read()
	require.False(t, present, "the target genuinely holds nothing")

	caps, _ := m.CapabilitiesOf("liar")
	verdict := publishstatus.Derive(
		publishstatus.Desired{
			Known: true, Version: 3,
			PayloadDigest: publishstatus.Digest("sha256:whatever"),
			SetAt:         time.Now(),
		},
		results[0].Reported,
		publishstatus.Observed{},
		caps.Capability(),
		10*time.Minute, time.Now())

	assert.NotEqual(t, publishstatus.InSync, verdict.State,
		"a plug that claims APPLIED without a verified read-back cannot reach "+
			"in_sync on its own word -- an independent observation is the only "+
			"thing that gets a target to green, which is the entire point")
}

// A plug that panics mid-RPC must not take Sailor with it. Without the SDK's
// recovery interceptor the plug process dies and presents as "unreachable"
// with no diagnostic; either way Sailor must survive and report.
func TestManager_PanickingPlugDoesNotTakeSailorDown(t *testing.T) {
	rx := &signaltest.FakeRx{}
	rx.OnDeploy = func(context.Context, *plugrpc.DeployRequest) (*plugrpc.DeployResponse, error) {
		panic("plug author had a bad day")
	}
	port := signaltest.Serve(t, rx)

	m := newManager(t)
	m.Load(context.Background(), []v1.RxSetting{rxSetting("panicky", port)})

	var results []signal.PlugResult
	require.NotPanics(t, func() {
		results = m.Deploy(context.Background(), deployReq())
	})

	require.Len(t, results, 1)
	assert.NotEqual(t, publishstatus.OutcomeApplied, results[0].Reported.Outcome,
		"a panicking plug wrote nothing we can vouch for")
}

// C10: v0's unimplemented RPCs returned (nil, nil), which is not a legal gRPC
// result, and the caller dereferenced it. A plug that simply lacks the method
// returns Unimplemented instead, and the manager must take it in stride.
func TestManager_UnimplementedDeployIsSkippedNotFatal(t *testing.T) {
	rx := &signaltest.FakeRx{} // no OnDeploy at all
	port := signaltest.Serve(t, rx)

	m := newManager(t)
	m.Load(context.Background(), []v1.RxSetting{rxSetting("partial", port)})

	results := m.Deploy(context.Background(), deployReq())
	require.Len(t, results, 1)
	assert.Equal(t, publishstatus.OutcomeSkipped, results[0].Reported.Outcome)
	assert.Equal(t, publishstatus.PlugHealthy, results[0].Health,
		"not implementing an optional RPC is not ill health")
}

// A slow plug must not hold the fan-out open indefinitely. The deadline
// belongs to the caller's context, and the result is Indeterminate rather
// than Failed because the apply may still land after we stop listening.
func TestManager_SlowPlugHitsTheDeadlineAsIndeterminate(t *testing.T) {
	released := make(chan struct{})
	t.Cleanup(func() { close(released) })

	rx := &signaltest.FakeRx{}
	rx.OnDeploy = func(ctx context.Context, _ *plugrpc.DeployRequest) (*plugrpc.DeployResponse, error) {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-released:
			return &plugrpc.DeployResponse{Ack: &plugrpc.AckResponse{Ok: true}}, nil
		}
	}
	port := signaltest.Serve(t, rx)

	m := newManager(t)
	m.Load(context.Background(), []v1.RxSetting{rxSetting("slow", port)})

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	results := m.Deploy(ctx, deployReq())
	require.Len(t, results, 1)
	assert.True(t, results[0].Reported.Indeterminate,
		"we stopped waiting; that says nothing about whether the write landed")
	assert.NotEqual(t, publishstatus.OutcomeFailed, results[0].Reported.Outcome)
}

// One slow plug must not delay the others. Fan-out is concurrent, and a
// sequential implementation makes the slowest plug the publish latency for
// every region.
func TestManager_FanOutIsConcurrent(t *testing.T) {
	// EVERY plug is slow, and by the same amount. With one slow plug and one
	// fast one, sequential and concurrent both finish in roughly the slow
	// plug's time and the test cannot tell them apart — it passes either way,
	// which is worse than not having it.
	const delay = 300 * time.Millisecond

	slowPlug := func() *signaltest.FakeRx {
		rx := &signaltest.FakeRx{}
		rx.OnDeploy = func(ctx context.Context, _ *plugrpc.DeployRequest) (*plugrpc.DeployResponse, error) {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(delay):
				return &plugrpc.DeployResponse{
					Ack:     &plugrpc.AckResponse{Ok: true},
					Outcome: plugrpc.ApplyOutcome_APPLY_OUTCOME_APPLIED,
				}, nil
			}
		}
		return rx
	}

	const plugs = 4
	settings := make([]v1.RxSetting, plugs)
	for i := range plugs {
		settings[i] = rxSetting(
			string(rune('a'+i)), signaltest.Serve(t, slowPlug()))
	}

	m := newManager(t)
	m.Load(context.Background(), settings)

	start := time.Now()
	results := m.Deploy(context.Background(), deployReq())
	elapsed := time.Since(start)

	require.Len(t, results, plugs)
	// Sequential would be 4 x 300ms = 1.2s. Concurrent is ~300ms. The
	// midpoint leaves room for a loaded CI box without admitting the
	// sequential case.
	assert.Less(t, elapsed, 700*time.Millisecond,
		"%d plugs at %v each took %v, which is the sequential time; the slowest "+
			"region must not set the publish latency for every other one",
		plugs, delay, elapsed)
}

// The fan-out must bound itself. v0 passed context.TODO() to every plug call,
// so a wedged plug held the request open until the client gave up — and in
// the deploy path it held a database transaction open with it.
func TestManager_UndeadlinedCallerStillGetsADeadline(t *testing.T) {
	gotDeadline := make(chan bool, 1)

	rx := &signaltest.FakeRx{}
	rx.OnDeploy = func(ctx context.Context, _ *plugrpc.DeployRequest) (*plugrpc.DeployResponse, error) {
		_, ok := ctx.Deadline()
		gotDeadline <- ok
		return &plugrpc.DeployResponse{
			Ack:     &plugrpc.AckResponse{Ok: true},
			Outcome: plugrpc.ApplyOutcome_APPLY_OUTCOME_APPLIED,
		}, nil
	}
	port := signaltest.Serve(t, rx)

	m := newManager(t)
	m.Load(context.Background(), []v1.RxSetting{rxSetting("fake", port)})

	// context.Background() has no deadline. The manager must supply one.
	m.Deploy(context.Background(), deployReq())

	select {
	case ok := <-gotDeadline:
		assert.True(t, ok,
			"the plug received a context with no deadline, so a wedged plug "+
				"would block the publish indefinitely -- which is what v0's "+
				"context.TODO() did, with a database transaction held open")
	case <-time.After(5 * time.Second):
		t.Fatal("the plug was never called")
	}
}

// Results must come back in a stable order regardless of which plug answered
// first, or every log line and API response reshuffles between publishes.
func TestManager_ResultOrderIsStable(t *testing.T) {
	m := newManager(t)
	m.Load(context.Background(), []v1.RxSetting{
		rxSetting("zulu", signaltest.Serve(t, v2Plug(&signaltest.FakeTarget{}))),
		rxSetting("alpha", signaltest.Serve(t, v2Plug(&signaltest.FakeTarget{}))),
		rxSetting("mike", signaltest.Serve(t, v2Plug(&signaltest.FakeTarget{}))),
	})

	for range 5 {
		results := m.Deploy(context.Background(), deployReq())
		require.Len(t, results, 3)
		assert.Equal(t, []string{"alpha", "mike", "zulu"},
			[]string{results[0].Plug, results[1].Plug, results[2].Plug},
			"fan-out is concurrent but its report must not be")
	}
}

// --- observation ---

func TestManager_ObserveReadsTheTargetBack(t *testing.T) {
	target := &signaltest.FakeTarget{}
	rx := v2Plug(target)
	rx.DoObserve = func(context.Context, *plugrpc.ObserveRequest) (*plugrpc.ObserveResponse, error) {
		_, present, ok := target.Read()
		if !ok {
			return &plugrpc.ObserveResponse{
				Ack:   &plugrpc.AckResponse{Ok: false},
				State: plugrpc.ObservedState_OBSERVED_STATE_UNREADABLE,
			}, nil
		}
		if !present {
			return &plugrpc.ObserveResponse{
				Ack:   &plugrpc.AckResponse{Ok: true},
				State: plugrpc.ObservedState_OBSERVED_STATE_ABSENT,
			}, nil
		}
		return &plugrpc.ObserveResponse{
			Ack:           &plugrpc.AckResponse{Ok: true},
			State:         plugrpc.ObservedState_OBSERVED_STATE_PRESENT,
			PayloadDigest: &plugrpc.Digest{Algo: "sha256", Hex: target.Digest()},
			Version:       target.Version(),
			Target:        &plugrpc.TargetRef{Owner: target.Owner()},
		}, nil
	}
	port := signaltest.Serve(t, rx)

	m := newManager(t)
	m.Load(context.Background(), []v1.RxSetting{rxSetting("fake", port)})
	m.Deploy(context.Background(), deployReq())

	got, err := m.Observe(context.Background(), "fake", &plugrpc.ObserveRequest{
		Ns: "payments", App: "api", ResourceKey: "config",
	})
	require.NoError(t, err)
	assert.Equal(t, publishstatus.PresencePresent, got.Observed.Presence)
	assert.True(t, got.Succeeded)

	// Now somebody edits it by hand.
	target.Mutate([]byte(`{"timeout":999}`), "kubectl-edit")

	drifted, err := m.Observe(context.Background(), "fake", &plugrpc.ObserveRequest{
		Ns: "payments", App: "api", ResourceKey: "config",
	})
	require.NoError(t, err)
	assert.Equal(t, publishstatus.PresencePresent, drifted.Observed.Presence)
	assert.NotEqual(t, got.Observed.PayloadDigest, drifted.Observed.PayloadDigest,
		"the digest must follow the actual content, which is what makes a "+
			"hand-edit visible at all")
	assert.Equal(t, "kubectl-edit", drifted.Observed.Owner,
		"and the new owner tells a human edit apart from a fighting controller")

	// And now they delete it.
	target.Delete()

	gone, err := m.Observe(context.Background(), "fake", &plugrpc.ObserveRequest{
		Ns: "payments", App: "api", ResourceKey: "config",
	})
	require.NoError(t, err)
	assert.Equal(t, publishstatus.PresenceAbsent, gone.Observed.Presence)
	assert.True(t, gone.Succeeded,
		"confirming a target is gone is a successful observation, so the "+
			"reconciler keeps its fast cadence instead of backing off")
}

// A plug with no Observe method must be refused rather than silently treated
// as having observed nothing — which would read as absence.
func TestManager_ObserveOnALegacyPlugIsRefused(t *testing.T) {
	rx := &signaltest.FakeRx{}
	port := signaltest.Serve(t, rx)

	m := newManager(t)
	m.Load(context.Background(), []v1.RxSetting{rxSetting("legacy", port)})

	got, err := m.Observe(context.Background(), "legacy", &plugrpc.ObserveRequest{})
	require.NoError(t, err, "an unobservable plug is a known state, not an error")
	assert.Equal(t, publishstatus.PresenceUnsupported, got.Observed.Presence,
		"permanently unobservable, so the reconciler stops asking")
	assert.NotEqual(t, publishstatus.PresenceAbsent, got.Observed.Presence,
		"and emphatically not read as a deleted target")
}

func TestManager_ObserveOnAnUnknownPlugIsAnError(t *testing.T) {
	m := newManager(t)
	_, err := m.Observe(context.Background(), "nobody", &plugrpc.ObserveRequest{})
	require.Error(t, err, "asking a plug that was never loaded is a caller bug")
	assert.True(t, errors.Is(err, signal.ErrUnknownPlug))
}

func TestManager_ExpectedConsumersReturnsThePlugsList(t *testing.T) {
	rx := v2Plug(&signaltest.FakeTarget{})
	rx.ListExpectedConsumers = func(context.Context, *plugrpc.TargetsRequest) (*plugrpc.ExpectedConsumersResponse, error) {
		return &plugrpc.ExpectedConsumersResponse{
			Ack: &plugrpc.AckResponse{Ok: true}, ConsumerIds: []string{"pod-a", "pod-b"},
		}, nil
	}
	port := signaltest.Serve(t, rx)

	m := newManager(t)
	m.Load(context.Background(), []v1.RxSetting{rxSetting("fake", port)})

	got, err := m.ExpectedConsumers(context.Background(), "fake", &plugrpc.TargetsRequest{
		Ns: "payments", App: "api", ResourceKey: "config",
	})
	require.NoError(t, err)
	assert.False(t, got.Unsupported)
	assert.Equal(t, []string{"pod-a", "pod-b"}, got.ConsumerIDs)
}

// A plug with no ExpectedConsumers method must be refused rather than
// silently treated as "zero consumers expected", which would read as every
// consumer being unexpectedly absent.
func TestManager_ExpectedConsumersOnALegacyPlugIsUnsupported(t *testing.T) {
	rx := &signaltest.FakeRx{}
	port := signaltest.Serve(t, rx)

	m := newManager(t)
	m.Load(context.Background(), []v1.RxSetting{rxSetting("legacy", port)})

	got, err := m.ExpectedConsumers(context.Background(), "legacy", &plugrpc.TargetsRequest{})
	require.NoError(t, err, "an unsupported plug is a known state, not an error")
	assert.True(t, got.Unsupported)
	assert.Empty(t, got.ConsumerIDs)
}

func TestManager_ExpectedConsumersOnAnUnknownPlugIsAnError(t *testing.T) {
	m := newManager(t)
	_, err := m.ExpectedConsumers(context.Background(), "nobody", &plugrpc.TargetsRequest{})
	require.Error(t, err, "asking a plug that was never loaded is a caller bug")
	assert.True(t, errors.Is(err, signal.ErrUnknownPlug))
}

func mustRead(t *testing.T, target *signaltest.FakeTarget) []byte {
	t.Helper()
	content, present, ok := target.Read()
	require.True(t, ok, "read failed")
	require.True(t, present, "target holds nothing")
	return content
}

// --- plan ---

func TestManager_PlanReturnsOneResultPerPlug(t *testing.T) {
	kube1 := signaltest.Serve(t, planningPlug(t, nil))
	kube2 := signaltest.Serve(t, planningPlug(t, nil))

	m := newManager(t)
	m.Load(context.Background(), []v1.RxSetting{
		rxSetting("mumbai", kube1), rxSetting("singapore", kube2),
	})

	results := m.Plan(context.Background(), deployReq())
	require.Len(t, results, 2)
	assert.Equal(t, []string{"mumbai", "singapore"}, []string{results[0].Plug, results[1].Plug},
		"plan results come back in the same stable order as Deploy's")
	for _, r := range results {
		assert.True(t, r.OK)
	}
}

// TestManager_PlanSurfacesABlockingViolationFromOnePlug is the property the
// planner in internal/publish depends on directly: a required plug that
// cannot safely take this write must be visible per-plug, not averaged away
// into a single yes/no across the whole fan-out.
func TestManager_PlanSurfacesABlockingViolationFromOnePlug(t *testing.T) {
	blocking := []*plugrpc.Violation{{Code: "field_manager_conflict", Blocking: true, Message: "conflict"}}
	kubeOK := signaltest.Serve(t, planningPlug(t, nil))
	kubeBlocked := signaltest.Serve(t, planningPlug(t, blocking))

	m := newManager(t)
	m.Load(context.Background(), []v1.RxSetting{
		rxSetting("mumbai", kubeOK), rxSetting("singapore", kubeBlocked),
	})

	results := m.Plan(context.Background(), deployReq())
	require.Len(t, results, 2)

	byPlug := map[string]signal.PlanResult{}
	for _, r := range results {
		byPlug[r.Plug] = r
	}
	assert.True(t, byPlug["mumbai"].OK)
	assert.False(t, byPlug["singapore"].OK)
	require.Len(t, byPlug["singapore"].Violations, 1)
	assert.True(t, byPlug["singapore"].Violations[0].Blocking)
}

func TestManager_PlanOnALegacyPlugIsUnsupportedNotUnhealthy(t *testing.T) {
	rx := &signaltest.FakeRx{} // no DoDeployPlan at all
	port := signaltest.Serve(t, rx)

	m := newManager(t)
	m.Load(context.Background(), []v1.RxSetting{rxSetting("legacy", port)})

	results := m.Plan(context.Background(), deployReq())
	require.Len(t, results, 1)
	assert.True(t, results[0].Unsupported)
	assert.Equal(t, publishstatus.PlugHealthy, results[0].Health)
}

func TestManager_PanickingPlanDoesNotTakeSailorDown(t *testing.T) {
	rx := &signaltest.FakeRx{}
	rx.DoDeployPlan = func(context.Context, *plugrpc.DeployRequest) (*plugrpc.DeployPlanResponse, error) {
		panic("plan handler had a bad day")
	}
	port := signaltest.Serve(t, rx)

	m := newManager(t)
	m.Load(context.Background(), []v1.RxSetting{rxSetting("panicky", port)})

	var results []signal.PlanResult
	require.NotPanics(t, func() {
		results = m.Plan(context.Background(), deployReq())
	})
	require.Len(t, results, 1)
	assert.False(t, results[0].OK)
}

func planningPlug(t *testing.T, violations []*plugrpc.Violation) *signaltest.FakeRx {
	t.Helper()
	rx := &signaltest.FakeRx{}
	rx.DoDeployPlan = func(_ context.Context, req *plugrpc.DeployRequest) (*plugrpc.DeployPlanResponse, error) {
		ok := len(violations) == 0
		return &plugrpc.DeployPlanResponse{
			Ack:        &plugrpc.AckResponse{Ok: ok},
			Violations: violations,
			Targets:    []*plugrpc.TargetRef{{Uri: "fake://target", Kind: "configmap"}},
		}, nil
	}
	return rx
}
