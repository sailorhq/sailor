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
package publish_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	plugrpc "github.com/sailorhq/plug/sdk/proto"
	"github.com/sailorhq/sailor/internal/publish"
	"github.com/sailorhq/sailor/internal/publishstatus"
	"github.com/sailorhq/sailor/internal/signal"
	"github.com/sailorhq/sailor/internal/signal/signaltest"
	"github.com/sailorhq/sailor/internal/store"
	"github.com/sailorhq/sailor/internal/store/memstore"
	v1 "github.com/sailorhq/sailor/pkg/core/v1"
	"github.com/sailorhq/sailor/pkg/vault"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"
)

const (
	testNs       = "payments"
	testApp      = "api"
	testResource = "config"
)

func testInput(content string) publish.Input {
	return publish.Input{Ns: testNs, App: testApp, Resource: testResource, Version: 1, Content: []byte(content)}
}

func newManager(t *testing.T) *signal.PlugManager {
	t.Helper()
	return signal.NewPlugManager(zaptest.NewLogger(t))
}

// observantManager loads a single plug under name with full v2 capabilities,
// for tests that hand-construct a plan.Result and need CapabilitiesOf(name)
// to answer with something real.
func observantManager(t *testing.T, name string) *signal.PlugManager {
	t.Helper()
	rx := &signaltest.FakeRx{}
	rx.GetCapabilities = func(context.Context, *plugrpc.CapabilitiesRequest) (*plugrpc.CapabilitiesResponse, error) {
		return &plugrpc.CapabilitiesResponse{
			ProtocolVersion: plugrpc.ProtocolVersion_PROTOCOL_VERSION_2,
			SupportsPlan:    true, SupportsObserve: true, RendersVerbatim: true, SupportsDryRun: true,
		}, nil
	}
	port := signaltest.Serve(t, rx)
	m := newManager(t)
	m.Load(context.Background(), []v1.RxSetting{rxSetting(name, port, signal.FailurePolicyIgnore)})
	return m
}

func rxSetting(name, port, failurePolicy string) v1.RxSetting {
	return v1.RxSetting{
		Name: name, Port: port, Enabled: true,
		FailurePolicy: v1.PlugFailurePolicy{Signal: v1.SignalFailurePolicy{OnDeploy: failurePolicy}},
	}
}

// --- Decrypt ---

func TestDecrypt_ReconstructsPlaintextAsJSON(t *testing.T) {
	masterKey := make([]byte, 32)
	for i := range masterKey {
		masterKey[i] = byte(i + 1)
	}
	scope := "project:payments_api/resource:secrets"

	encrypted, err := vault.SealScoped(masterKey, scope, []byte(`{"api_key":"shh"}`))
	require.NoError(t, err)

	plain, err := publish.Decrypt(encrypted, masterKey, scope)
	require.NoError(t, err)
	assert.JSONEq(t, `{"api_key":"shh"}`, string(plain))
}

func TestDecrypt_WrongKeyOrScopeFails(t *testing.T) {
	masterKey := make([]byte, 32)
	wrongKey := make([]byte, 32)
	wrongKey[0] = 99
	scope := "project:payments_api/resource:secrets"

	encrypted, err := vault.SealScoped(masterKey, scope, []byte(`{"api_key":"shh"}`))
	require.NoError(t, err)

	_, err = publish.Decrypt(encrypted, wrongKey, scope)
	assert.Error(t, err)

	_, err = publish.Decrypt(encrypted, masterKey, "project:other_app/resource:secrets")
	assert.Error(t, err)
}

// --- Plan ---

func TestPlan_NilPlugManagerIsANoOp(t *testing.T) {
	result, err := publish.Plan(context.Background(), nil, testInput(`{"n":1}`))
	require.NoError(t, err)
	assert.Empty(t, result.Plugs)
}

func TestPlan_ZeroConfiguredPlugsIsANoOp(t *testing.T) {
	m := newManager(t)
	result, err := publish.Plan(context.Background(), m, testInput(`{"n":1}`))
	require.NoError(t, err)
	assert.Empty(t, result.Plugs)
}

func TestPlan_RequiredPlugBlockingViolationAborts(t *testing.T) {
	rx := planningPlug(t, []*plugrpc.Violation{{Code: "quota", Message: "over quota", Blocking: true}})
	port := signaltest.Serve(t, rx)

	m := newManager(t)
	m.Load(context.Background(), []v1.RxSetting{rxSetting("k8s", port, signal.FailurePolicyFail)})

	_, err := publish.Plan(context.Background(), m, testInput(`{"n":1}`))
	require.Error(t, err)

	var rejected *publish.PlanRejectedError
	require.ErrorAs(t, err, &rejected)
	assert.Equal(t, "k8s", rejected.Plug)
	assert.Contains(t, rejected.Message, "over quota")
}

func TestPlan_IgnorePolicyPlugBlockingViolationDoesNotAbort(t *testing.T) {
	rx := planningPlug(t, []*plugrpc.Violation{{Code: "quota", Message: "over quota", Blocking: true}})
	port := signaltest.Serve(t, rx)

	m := newManager(t)
	m.Load(context.Background(), []v1.RxSetting{rxSetting("k8s", port, signal.FailurePolicyIgnore)})

	result, err := publish.Plan(context.Background(), m, testInput(`{"n":1}`))
	require.NoError(t, err)
	require.Len(t, result.Plugs, 1)
	assert.False(t, result.Plugs[0].OK)
}

func TestPlan_LegacyPlugDoesNotAbortEvenWithFailPolicy(t *testing.T) {
	rx := &signaltest.FakeRx{} // no DoDeployPlan at all -- Unsupported, not a violation
	port := signaltest.Serve(t, rx)

	m := newManager(t)
	m.Load(context.Background(), []v1.RxSetting{rxSetting("legacy", port, signal.FailurePolicyFail)})

	result, err := publish.Plan(context.Background(), m, testInput(`{"n":1}`))
	require.NoError(t, err)
	require.Len(t, result.Plugs, 1)
	assert.True(t, result.Plugs[0].Unsupported)
}

// --- RecordIntent ---

func newIntentIDFunc() func() string {
	var n int64
	return func() string {
		return "intent-" + time.Now().Format("150405") + "-" + itoa(atomic.AddInt64(&n, 1))
	}
}

func itoa(n int64) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

func seed(t *testing.T) (store.Store, store.ProjectKey) {
	t.Helper()
	s := memstore.New()
	t.Cleanup(func() { _ = s.Close() })
	key := store.NewProjectKey(testNs, testApp)
	require.NoError(t, s.Begin(context.Background(), func(tx store.Tx) error {
		if err := tx.CreateProject(store.Project{Ns: testNs, App: testApp}); err != nil {
			return err
		}
		return tx.CreateResource(key, store.Resource{Name: testResource, Lang: "json"})
	}))
	return s, key
}

func TestRecordIntent_NoPlugsWritesNothing(t *testing.T) {
	s, key := seed(t)

	var intentID string
	require.NoError(t, s.Begin(context.Background(), func(tx store.Tx) error {
		var err error
		intentID, err = publish.RecordIntent(tx, key, testResource, 1, "tester", time.Now(),
			newIntentIDFunc(), nil, publish.Result{})
		return err
	}))

	assert.Empty(t, intentID)

	require.NoError(t, s.Begin(context.Background(), func(tx store.Tx) error {
		targets, err := tx.ListPublishTargets(key, testResource)
		require.NoError(t, err)
		assert.Empty(t, targets)
		return nil
	}))
}

func TestRecordIntent_WritesDispatchAndDesiredTargetPerPlannedPlug(t *testing.T) {
	s, key := seed(t)
	m := observantManager(t, "k8s")

	plan := publish.Result{
		Digest: publishstatus.Digest("sha256:deadbeef"),
		Plugs: []signal.PlanResult{
			{
				Plug: "k8s",
				PlanResponse: signal.PlanResponse{
					OK:     true,
					Health: publishstatus.PlugHealthy,
					Targets: []signal.TargetRef{
						{URI: "k8s://payments/api/config", Kind: "configmap"},
					},
				},
			},
		},
	}

	var intentID string
	require.NoError(t, s.Begin(context.Background(), func(tx store.Tx) error {
		var err error
		intentID, err = publish.RecordIntent(tx, key, testResource, 1, "tester", time.Now(),
			newIntentIDFunc(), m, plan)
		return err
	}))
	require.NotEmpty(t, intentID)

	require.NoError(t, s.Begin(context.Background(), func(tx store.Tx) error {
		dispatches, err := tx.ListPublishDispatches(key, intentID)
		require.NoError(t, err)
		require.Len(t, dispatches, 1)
		assert.Equal(t, "k8s", dispatches[0].Plug)
		assert.Equal(t, store.DispatchPending, dispatches[0].Status)

		targets, err := tx.ListPublishTargets(key, testResource)
		require.NoError(t, err)
		require.Len(t, targets, 1)
		assert.Equal(t, "k8s://payments/api/config", targets[0].TargetURI)
		assert.True(t, targets[0].Desired.Known)
		assert.Equal(t, uint32(1), targets[0].Desired.Version)
		assert.Equal(t, publishstatus.DigestSailorComputed, targets[0].Desired.DigestSource)
		assert.Equal(t, publishstatus.Pending, targets[0].SyncState,
			"nothing has been attempted yet, so the target is merely pending")
		return nil
	}))
}

func TestRecordIntent_SkipsUnsupportedLegacyPlugs(t *testing.T) {
	s, key := seed(t)

	plan := publish.Result{
		Plugs: []signal.PlanResult{
			{Plug: "legacy", PlanResponse: signal.PlanResponse{Unsupported: true}},
		},
	}

	var intentID string
	require.NoError(t, s.Begin(context.Background(), func(tx store.Tx) error {
		var err error
		intentID, err = publish.RecordIntent(tx, key, testResource, 1, "tester", time.Now(),
			newIntentIDFunc(), nil, plan)
		return err
	}))
	require.NotEmpty(t, intentID, "there WAS a planned plug, so an intent is still recorded")

	require.NoError(t, s.Begin(context.Background(), func(tx store.Tx) error {
		dispatches, err := tx.ListPublishDispatches(key, intentID)
		require.NoError(t, err)
		assert.Empty(t, dispatches, "a legacy plug gets no dispatch row -- it will never be applied either")
		return nil
	}))
}

func TestRecordIntent_UsesPlugPlannedDigestWhenRendersDiffer(t *testing.T) {
	s, key := seed(t)
	m := observantManager(t, "k8s")

	plan := publish.Result{
		Digest: publishstatus.Digest("sha256:sailor-computed"),
		Plugs: []signal.PlanResult{
			{
				Plug: "k8s",
				PlanResponse: signal.PlanResponse{
					OK:             true,
					Health:         publishstatus.PlugHealthy,
					RenderedDigest: publishstatus.Digest("sha256:server-mutated"),
					Targets:        []signal.TargetRef{{URI: "k8s://payments/api/config"}},
				},
			},
		},
	}

	require.NoError(t, s.Begin(context.Background(), func(tx store.Tx) error {
		_, err := publish.RecordIntent(tx, key, testResource, 1, "tester", time.Now(), newIntentIDFunc(), m, plan)
		return err
	}))

	require.NoError(t, s.Begin(context.Background(), func(tx store.Tx) error {
		targets, err := tx.ListPublishTargets(key, testResource)
		require.NoError(t, err)
		require.Len(t, targets, 1)
		assert.Equal(t, publishstatus.Digest("sha256:server-mutated"), targets[0].Desired.PayloadDigest)
		assert.Equal(t, publishstatus.DigestPlugPlanned, targets[0].Desired.DigestSource)
		return nil
	}))
}

// --- Dispatch: the designated Phase 7 gate, partial fan-out accounting ---

func applyingPlug(t *testing.T, target *signaltest.FakeTarget, uri string) *signaltest.FakeRx {
	t.Helper()
	rx := &signaltest.FakeRx{Target: target}
	rx.GetCapabilities = func(context.Context, *plugrpc.CapabilitiesRequest) (*plugrpc.CapabilitiesResponse, error) {
		return &plugrpc.CapabilitiesResponse{
			ProtocolVersion: plugrpc.ProtocolVersion_PROTOCOL_VERSION_2,
			SupportsPlan:    true, SupportsObserve: true, RendersVerbatim: true, SupportsDryRun: true,
		}, nil
	}
	rx.DoDeployPlan = func(_ context.Context, req *plugrpc.DeployRequest) (*plugrpc.DeployPlanResponse, error) {
		return &plugrpc.DeployPlanResponse{
			Ack:     &plugrpc.AckResponse{Ok: true},
			Targets: []*plugrpc.TargetRef{{Uri: uri, Kind: "configmap"}},
		}, nil
	}
	rx.OnDeploy = func(_ context.Context, req *plugrpc.DeployRequest) (*plugrpc.DeployResponse, error) {
		wrote := target.Write(req.GetContent(), req.GetVersion(), "sailor.sailorhq.dev/publisher")
		if !wrote {
			return &plugrpc.DeployResponse{
				Ack: &plugrpc.AckResponse{Ok: false}, Outcome: plugrpc.ApplyOutcome_APPLY_OUTCOME_FAILED,
			}, nil
		}
		return &plugrpc.DeployResponse{
			Ack:              &plugrpc.AckResponse{Ok: true},
			Outcome:          plugrpc.ApplyOutcome_APPLY_OUTCOME_APPLIED,
			Version:          req.GetVersion(),
			WrittenDigest:    &plugrpc.Digest{Algo: "sha256", Hex: target.Digest()},
			VerifiedReadback: true,
			Target:           &plugrpc.TargetRef{Uri: uri, Kind: "configmap"},
		}, nil
	}
	return rx
}

func planAndRecord(t *testing.T, s store.Store, key store.ProjectKey, m *signal.PlugManager, in publish.Input) string {
	t.Helper()
	plan, err := publish.Plan(context.Background(), m, in)
	require.NoError(t, err)

	var intentID string
	require.NoError(t, s.Begin(context.Background(), func(tx store.Tx) error {
		var err error
		intentID, err = publish.RecordIntent(tx, key, in.Resource, in.Version, "tester", time.Now(), newIntentIDFunc(), m, plan)
		return err
	}))
	return intentID
}

func TestDispatch_AppliedPlugReachesReportedState(t *testing.T) {
	s, key := seed(t)

	port := signaltest.Serve(t, applyingPlug(t, &signaltest.FakeTarget{}, "k8s://payments/api/config"))
	m := newManager(t)
	m.Load(context.Background(), []v1.RxSetting{rxSetting("k8s", port, signal.FailurePolicyFail)})

	in := testInput(`{"n":1}`)
	intentID := planAndRecord(t, s, key, m, in)
	require.NotEmpty(t, intentID)

	reports, err := publish.Dispatch(context.Background(), m, s, key, intentID, in, time.Now())
	require.NoError(t, err)
	require.Len(t, reports, 1)
	assert.Equal(t, publishstatus.OutcomeApplied, reports[0].Outcome)

	require.NoError(t, s.Begin(context.Background(), func(tx store.Tx) error {
		dispatches, err := tx.ListPublishDispatches(key, intentID)
		require.NoError(t, err)
		require.Len(t, dispatches, 1)
		assert.Equal(t, store.DispatchReported, dispatches[0].Status)
		assert.Equal(t, publishstatus.OutcomeApplied, dispatches[0].Reported.Outcome)

		targets, err := tx.ListPublishTargets(key, testResource)
		require.NoError(t, err)
		require.Len(t, targets, 1)
		assert.Equal(t, publishstatus.ReportedState, targets[0].SyncState,
			"applied but not yet independently observed -- optimistic, never green")
		return nil
	}))
}

// TestDispatch_PartialFanOutKeepsEachPlugsOutcomeIndependent is the Phase 7
// gate: "k8s-mumbai applied, k8s-singapore unreachable" must be exactly what
// gets recorded, not collapsed into one shared verdict.
func TestDispatch_PartialFanOutKeepsEachPlugsOutcomeIndependent(t *testing.T) {
	s, key := seed(t)

	goodPort := signaltest.Serve(t, applyingPlug(t, &signaltest.FakeTarget{}, "k8s://mumbai/config"))
	badRx := applyingPlug(t, &signaltest.FakeTarget{}, "k8s://singapore/config")
	badRx.OnDeploy = func(context.Context, *plugrpc.DeployRequest) (*plugrpc.DeployResponse, error) {
		return &plugrpc.DeployResponse{
			Ack:     &plugrpc.AckResponse{Ok: false, Message: "connection refused"},
			Outcome: plugrpc.ApplyOutcome_APPLY_OUTCOME_FAILED,
		}, nil
	}
	badPort := signaltest.Serve(t, badRx)

	m := newManager(t)
	m.Load(context.Background(), []v1.RxSetting{
		rxSetting("mumbai", goodPort, signal.FailurePolicyIgnore),
		rxSetting("singapore", badPort, signal.FailurePolicyIgnore),
	})

	in := testInput(`{"n":1}`)
	intentID := planAndRecord(t, s, key, m, in)
	require.NotEmpty(t, intentID)

	reports, err := publish.Dispatch(context.Background(), m, s, key, intentID, in, time.Now())
	require.NoError(t, err)
	require.Len(t, reports, 2)

	byPlug := map[string]publish.DispatchReport{}
	for _, r := range reports {
		byPlug[r.Plug] = r
	}
	assert.Equal(t, publishstatus.OutcomeApplied, byPlug["mumbai"].Outcome)
	assert.Equal(t, publishstatus.OutcomeFailed, byPlug["singapore"].Outcome)

	require.NoError(t, s.Begin(context.Background(), func(tx store.Tx) error {
		dispatches, err := tx.ListPublishDispatches(key, intentID)
		require.NoError(t, err)
		require.Len(t, dispatches, 2)

		targets, err := tx.ListPublishTargets(key, testResource)
		require.NoError(t, err)
		require.Len(t, targets, 2)

		byURI := map[string]store.PublishTarget{}
		for _, tg := range targets {
			byURI[tg.TargetURI] = tg
		}
		assert.Equal(t, publishstatus.ReportedState, byURI["k8s://mumbai/config"].SyncState)
		assert.Equal(t, publishstatus.Failed, byURI["k8s://singapore/config"].SyncState)
		return nil
	}))
}

func TestDispatch_EmptyIntentIDIsANoOp(t *testing.T) {
	s, key := seed(t)
	m := newManager(t)

	reports, err := publish.Dispatch(context.Background(), m, s, key, "", testInput(`{"n":1}`), time.Now())
	require.NoError(t, err)
	assert.Empty(t, reports)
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
