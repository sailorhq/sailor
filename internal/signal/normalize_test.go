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

package signal

import (
	"context"
	"errors"
	"testing"
	"time"

	plugrpc "github.com/sailorhq/plug/sdk/proto"
	"github.com/sailorhq/sailor/internal/publishstatus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Normalize is the boundary where a plug's claims stop being claims and
// become the inputs publishstatus.Derive reasons over. Everything downstream
// -- the in_sync CHECK constraint, the drift alarms, the console's badges --
// is only as honest as this function.
//
// It is pure on purpose. The one place in the system where "did this write
// land?" is decided should be a function with no clients, no clock and no
// database, so that every answer it can give is reachable from a table.

var fixedNow = time.Date(2025, 3, 4, 5, 6, 7, 0, time.UTC)

func digest(hex string) *plugrpc.Digest {
	return &plugrpc.Digest{Algo: "sha256", Hex: hex}
}

// --- the collapse this exists to prevent ---

// C2, exactly. The k8s plug's nil-client path logs "cannot deploy" and
// returns Ack.Ok=true, and a passing v0 test asserts that behaviour. A
// publish that wrote nothing was recorded as a success.
//
// v1 cannot express that: a bare ok=true carries no outcome, and no outcome
// means unknown. The plug does not have to be fixed for this to hold -- that
// is the point of putting the safety in the zero value rather than in the
// plug's diligence.
func TestNormalize_LegacyAckIsUnknownNotSuccess(t *testing.T) {
	got := NormalizeDeploy(&plugrpc.DeployResponse{
		Ack: &plugrpc.AckResponse{Ok: true, Message: "deployed"},
	}, nil, fixedNow)

	assert.Equal(t, publishstatus.OutcomeUnspecified, got.Reported.Outcome,
		"a v1 plug's ok=true says the call returned, not that the write landed")
	assert.False(t, got.Reported.VerifiedReadback,
		"and it certainly did not verify a read-back")
	assert.True(t, got.Reported.Known,
		"the plug did respond, so something IS known -- just not the outcome")

	// The end-to-end property: run it through Derive and confirm it cannot
	// reach a green state. Asserting on Reported alone would leave open the
	// possibility that Derive rescues it into success anyway.
	//
	// SupportsObserve is true here deliberately. Without it the verdict would
	// be unknown(no_verify_capability), which is a correct answer to a
	// different question — and would let this test pass even if the ack were
	// being credited, because the capability gate would be doing the work.
	// Giving the plug every capability isolates the ack itself as the only
	// thing standing between this target and a green badge.
	verdict := publishstatus.Derive(
		publishstatus.Desired{Known: true, Version: 3, PayloadDigest: "sha256:abc", SetAt: fixedNow},
		got.Reported,
		publishstatus.Observed{},
		publishstatus.Capability{
			Health:          publishstatus.PlugHealthy,
			SupportsObserve: true,
			SupportsPlan:    true,
			RendersVerbatim: true,
		},
		10*time.Minute, fixedNow)

	assert.NotEqual(t, publishstatus.InSync, verdict.State,
		"an unverified ack must never reach in_sync")
	assert.Equal(t, publishstatus.Unknown, verdict.State)
	assert.Equal(t, publishstatus.ReasonAckOnly, verdict.Reason,
		"and the reason must name what is actually missing")
}

// A plug that reports FAILED is believed. This is the nil-client case once
// the k8s plug is fixed (BREAK-001) and it must be distinguishable from the
// unknown above -- "I know I did not write" and "I cannot tell you whether I
// wrote" call for different operator responses.
func TestNormalize_ExplicitFailureIsFailedNotUnknown(t *testing.T) {
	got := NormalizeDeploy(&plugrpc.DeployResponse{
		Ack:     &plugrpc.AckResponse{Ok: false, Message: "kubernetes client is not configured"},
		Outcome: plugrpc.ApplyOutcome_APPLY_OUTCOME_FAILED,
	}, nil, fixedNow)

	assert.Equal(t, publishstatus.OutcomeFailed, got.Reported.Outcome)
	assert.False(t, got.Reported.Indeterminate,
		"the plug knows it did not write, so this is not a maybe")
	assert.Contains(t, got.Message, "kubernetes client is not configured",
		"the plug's own message must survive; it is what the operator reads")
}

// --- transport failures ---

// C11: v0 dereferenced resp.Ack.Ok without checking err, so any transport
// failure under FailurePolicy: Ignore panicked the server. A nil response is
// the normal shape of an RPC error and must be handled as data.
func TestNormalize_TransportErrorWithNilResponseDoesNotPanic(t *testing.T) {
	require.NotPanics(t, func() {
		got := NormalizeDeploy(nil, errors.New("connection refused"), fixedNow)

		assert.Equal(t, publishstatus.OutcomeFailed, got.Reported.Outcome)
		assert.Equal(t, publishstatus.PlugUnreachable, got.Health,
			"a connection that could not be made is an unreachable plug, "+
				"not a target that rejected the write")
	}, "v0 nil-dereferenced here and took the whole server down with it")
}

// A deadline exceeded is the one case where the answer genuinely is "maybe".
// The request was sent; the response was not received. Calling it failed
// would be as wrong as calling it applied, and both wrong answers lead
// somewhere bad: "failed" invites a retry that may double-write, "applied"
// leaves a target nobody checks.
func TestNormalize_DeadlineExceededIsIndeterminate(t *testing.T) {
	got := NormalizeDeploy(nil, status.Error(codes.DeadlineExceeded, "context deadline exceeded"), fixedNow)

	assert.True(t, got.Reported.Indeterminate,
		"the apply may have landed after we stopped listening")
	assert.NotEqual(t, publishstatus.OutcomeFailed, got.Reported.Outcome,
		"a timeout is not a failure; it is an unanswered question")

	verdict := publishstatus.Derive(
		publishstatus.Desired{Known: true, Version: 3, PayloadDigest: "sha256:abc", SetAt: fixedNow},
		got.Reported,
		publishstatus.Observed{},
		publishstatus.Capability{
			Health:          publishstatus.PlugHealthy,
			SupportsObserve: true,
			SupportsPlan:    true,
			RendersVerbatim: true,
		},
		10*time.Minute, fixedNow)

	assert.Equal(t, publishstatus.Unknown, verdict.State)
	assert.Equal(t, publishstatus.ReasonIndeterminateWrite, verdict.Reason)
}

// context.Canceled means Sailor stopped waiting, usually because it is
// shutting down. Same shape as a deadline: the write may have landed.
func TestNormalize_CancellationIsIndeterminate(t *testing.T) {
	got := NormalizeDeploy(nil, context.Canceled, fixedNow)
	assert.True(t, got.Reported.Indeterminate,
		"we stopped listening; that says nothing about what the plug did")
}

// An Unimplemented RPC is a protocol-1 plug, not a broken one. It must not
// mark the plug unhealthy -- doing so would take a working legacy plug out
// of rotation for the crime of being old.
func TestNormalize_UnimplementedIsNotAnUnhealthyPlug(t *testing.T) {
	got := NormalizeDeploy(nil, status.Error(codes.Unimplemented, "unknown method"), fixedNow)

	assert.Equal(t, publishstatus.PlugHealthy, got.Health,
		"a plug that does not implement an optional RPC is old, not sick")
	assert.False(t, got.Reported.Indeterminate,
		"an Unimplemented reply is a definite answer: nothing was attempted")
	assert.Equal(t, publishstatus.OutcomeSkipped, got.Reported.Outcome)
}

// --- a plug that did the work properly ---

func TestNormalize_VerifiedApplyCarriesEverythingDeriveNeeds(t *testing.T) {
	got := NormalizeDeploy(&plugrpc.DeployResponse{
		Ack:              &plugrpc.AckResponse{Ok: true},
		Outcome:          plugrpc.ApplyOutcome_APPLY_OUTCOME_APPLIED,
		WrittenDigest:    digest("abc123"),
		VerifiedReadback: true,
		Target: &plugrpc.TargetRef{
			Uri:   "k8s://prod/payments/configmap/api-config",
			Owner: "sailor.sailorhq.dev/publisher",
		},
	}, nil, fixedNow)

	assert.Equal(t, publishstatus.OutcomeApplied, got.Reported.Outcome)
	assert.True(t, got.Reported.VerifiedReadback)
	assert.Equal(t, publishstatus.Digest("sha256:abc123"), got.Reported.PayloadDigest,
		"the digest must be normalised to the store's algo:hex spelling, "+
			"or every comparison against a desired digest fails")
	assert.Equal(t, "k8s://prod/payments/configmap/api-config", got.Target.URI)
	assert.Equal(t, fixedNow, got.Reported.At)
}

// NO_CHANGE is a success. A plug that reports it for an idempotent retry is
// behaving correctly, and treating it as anything less would make every
// retry look like a problem.
func TestNormalize_NoChangeIsASuccessfulOutcome(t *testing.T) {
	got := NormalizeDeploy(&plugrpc.DeployResponse{
		Ack:              &plugrpc.AckResponse{Ok: true},
		Outcome:          plugrpc.ApplyOutcome_APPLY_OUTCOME_NO_CHANGE,
		WrittenDigest:    digest("abc123"),
		VerifiedReadback: true,
	}, nil, fixedNow)

	assert.Equal(t, publishstatus.OutcomeNoChange, got.Reported.Outcome)
	assert.False(t, got.Reported.Indeterminate)
}

// --- incoherent responses ---

// A plug claiming APPLIED while its ack says not-ok is self-contradictory.
// Believing the optimistic half is how a false green gets in. The pessimistic
// reading is the only safe one, and the contradiction is worth surfacing
// because it means that plug has a bug.
func TestNormalize_ContradictoryResponseResolvesPessimistically(t *testing.T) {
	got := NormalizeDeploy(&plugrpc.DeployResponse{
		Ack:     &plugrpc.AckResponse{Ok: false, Message: "quota exceeded"},
		Outcome: plugrpc.ApplyOutcome_APPLY_OUTCOME_APPLIED,
	}, nil, fixedNow)

	assert.NotEqual(t, publishstatus.OutcomeApplied, got.Reported.Outcome,
		"ok=false and APPLIED cannot both be true; the write must not be "+
			"credited on the strength of the half that suits us")
	assert.True(t, got.Incoherent,
		"and the contradiction must be reported: it is a defect in that plug")
}

// A nil Ack inside a non-nil response. Legal on the wire -- proto3 message
// fields are optional -- and v0 dereferenced it without checking.
func TestNormalize_NilAckDoesNotPanic(t *testing.T) {
	require.NotPanics(t, func() {
		got := NormalizeDeploy(&plugrpc.DeployResponse{
			Outcome: plugrpc.ApplyOutcome_APPLY_OUTCOME_APPLIED,
		}, nil, fixedNow)
		assert.Equal(t, publishstatus.OutcomeApplied, got.Reported.Outcome,
			"an absent ack with an explicit outcome is readable: v2 plugs need "+
				"not populate the v1 field")
	})
}

// C10: v0's unimplemented plug RPCs returned (nil, nil) -- no response AND no
// error. The caller then dereferenced the nil response. Nothing about this is
// a legal gRPC reply, so Normalize must treat it as the plug defect it is
// rather than crashing on it.
func TestNormalize_NilResponseWithNilErrorIsAPlugDefect(t *testing.T) {
	require.NotPanics(t, func() {
		got := NormalizeDeploy(nil, nil, fixedNow)

		assert.Equal(t, publishstatus.OutcomeUnspecified, got.Reported.Outcome)
		assert.True(t, got.Incoherent,
			"(nil, nil) is not a legal gRPC result; the plug returning it is broken")
		assert.NotEqual(t, publishstatus.PlugHealthy, got.Health,
			"and a plug that returns it cannot be trusted to report its own health")
	}, "v0's (nil, nil) returns detonated the caller")
}

// A digest with an algorithm Sailor does not know must not be silently
// reformatted into one it does. Comparing a sha512 against a sha256 by
// relabelling it would produce a mismatch that reads as drift forever.
func TestNormalize_UnknownDigestAlgorithmIsRejectedNotRelabelled(t *testing.T) {
	got := NormalizeDeploy(&plugrpc.DeployResponse{
		Ack:              &plugrpc.AckResponse{Ok: true},
		Outcome:          plugrpc.ApplyOutcome_APPLY_OUTCOME_APPLIED,
		WrittenDigest:    &plugrpc.Digest{Algo: "md5", Hex: "abc123"},
		VerifiedReadback: true,
	}, nil, fixedNow)

	assert.Empty(t, got.Reported.PayloadDigest,
		"an uncomparable digest must be absent, not coerced into looking comparable")
	assert.True(t, got.Incoherent)
}

// --- capability negotiation ---

func TestNormalizeCapabilities_UnimplementedMeansProtocolOne(t *testing.T) {
	got := NormalizeCapabilities(nil, status.Error(codes.Unimplemented, "unknown method"))

	assert.Equal(t, uint32(1), got.ProtocolVersion,
		"a plug that cannot answer Capabilities is a v1 plug")
	assert.False(t, got.SupportsObserve)
	assert.False(t, got.SupportsPlan)
	assert.Equal(t, publishstatus.PlugHealthy, got.Health,
		"being old is not being broken: a v1 plug must stay in rotation")
}

// The consequence of the above, stated as the property that actually matters:
// a plug that cannot be asked what is live can never confirm anything is
// live, and that must be structural rather than remembered.
func TestNormalizeCapabilities_NoObserveMeansNeverInSync(t *testing.T) {
	caps := NormalizeCapabilities(nil, status.Error(codes.Unimplemented, "unknown method"))

	verdict := publishstatus.Derive(
		publishstatus.Desired{Known: true, Version: 3, PayloadDigest: "sha256:abc", SetAt: fixedNow},
		publishstatus.Reported{
			Known: true, Version: 3, PayloadDigest: "sha256:abc",
			Outcome: publishstatus.OutcomeApplied, VerifiedReadback: true, At: fixedNow,
		},
		publishstatus.Observed{},
		caps.Capability(),
		10*time.Minute, fixedNow)

	assert.Equal(t, publishstatus.Unknown, verdict.State,
		"even a plug claiming a verified read-back cannot reach in_sync when "+
			"Sailor has no way to check it independently")
	assert.Equal(t, publishstatus.ReasonNoVerifyCapability, verdict.Reason)
}

func TestNormalizeCapabilities_TransportFailureIsNotAVersionOne(t *testing.T) {
	got := NormalizeCapabilities(nil, errors.New("connection refused"))

	assert.Equal(t, publishstatus.PlugUnreachable, got.Health,
		"a plug that cannot be reached has not told us it is version 1; "+
			"recording it as a v1 plug would make an outage look like an "+
			"old plug and hide it")
	assert.False(t, got.SupportsObserve)
}

func TestNormalizeCapabilities_FullV2PlugIsTakenAtItsWord(t *testing.T) {
	got := NormalizeCapabilities(&plugrpc.CapabilitiesResponse{
		ProtocolVersion:             plugrpc.ProtocolVersion_PROTOCOL_VERSION_2,
		SupportsPlan:                true,
		SupportsObserve:             true,
		SupportsTargets:             true,
		RendersVerbatim:             true,
		SupportsDryRun:              true,
		SupportsConsumerEnumeration: true,
		PlugVersion:                 "k8s/1.4.0",
	}, nil)

	assert.Equal(t, uint32(2), got.ProtocolVersion)
	assert.True(t, got.SupportsObserve)
	assert.True(t, got.SupportsPlan)
	assert.True(t, got.RendersVerbatim)
	assert.True(t, got.SupportsConsumerEnumeration)
	assert.Equal(t, "k8s/1.4.0", got.PlugVersion)
	assert.Equal(t, publishstatus.PlugHealthy, got.Health)
}

// A plug claiming dry-run support without plan support is incoherent: dry run
// is only reachable through OnDeployPlan. Trusting the claim would mean
// Sailor skips its own validation for a plug that has none.
func TestNormalizeCapabilities_DryRunWithoutPlanIsRejected(t *testing.T) {
	got := NormalizeCapabilities(&plugrpc.CapabilitiesResponse{
		ProtocolVersion: plugrpc.ProtocolVersion_PROTOCOL_VERSION_2,
		SupportsPlan:    false,
		SupportsDryRun:  true,
	}, nil)

	assert.False(t, got.SupportsDryRun,
		"dry run is only reachable through OnDeployPlan, so the claim is void "+
			"without it")
	assert.True(t, got.Incoherent)
}

// A plug that answers Capabilities but reports version 1 (or says nothing
// about its version) must not have its v2 capability claims believed.
func TestNormalizeCapabilities_VersionOneCannotClaimV2Features(t *testing.T) {
	got := NormalizeCapabilities(&plugrpc.CapabilitiesResponse{
		ProtocolVersion: plugrpc.ProtocolVersion_PROTOCOL_VERSION_UNSPECIFIED,
		SupportsObserve: true,
		SupportsPlan:    true,
	}, nil)

	assert.Equal(t, uint32(1), got.ProtocolVersion,
		"an unspecified version is version 1")
	assert.False(t, got.SupportsObserve,
		"a plug that will not say it speaks v2 cannot be asked v2 questions")
	assert.False(t, got.SupportsPlan)
	assert.True(t, got.Incoherent)
}

// A plug that will not claim protocol 2 cannot be believed about consumer
// enumeration either -- the same rule TestNormalizeCapabilities_
// VersionOneCannotClaimV2Features already pins for Plan/Observe.
func TestNormalizeCapabilities_VersionOneCannotClaimConsumerEnumeration(t *testing.T) {
	got := NormalizeCapabilities(&plugrpc.CapabilitiesResponse{
		ProtocolVersion:             plugrpc.ProtocolVersion_PROTOCOL_VERSION_UNSPECIFIED,
		SupportsConsumerEnumeration: true,
	}, nil)

	assert.False(t, got.SupportsConsumerEnumeration)
	assert.True(t, got.Incoherent)
}

// --- observation ---

func TestNormalizeObserve_PresentCarriesDigestAndOwner(t *testing.T) {
	got := NormalizeObserve(&plugrpc.ObserveResponse{
		Ack:           &plugrpc.AckResponse{Ok: true},
		State:         plugrpc.ObservedState_OBSERVED_STATE_PRESENT,
		PayloadDigest: digest("abc123"),
		Version:       3,
		Target: &plugrpc.TargetRef{
			Uri:   "k8s://prod/payments/configmap/api-config",
			Owner: "kubectl-edit",
		},
		ObservedAtUnixMs: fixedNow.UnixMilli(),
	}, nil, fixedNow)

	assert.Equal(t, publishstatus.PresencePresent, got.Observed.Presence)
	assert.Equal(t, publishstatus.Digest("sha256:abc123"), got.Observed.PayloadDigest)
	assert.Equal(t, uint32(3), got.Observed.Version)
	assert.Equal(t, "kubectl-edit", got.Observed.Owner,
		"the field manager is what tells a human edit apart from a fighting "+
			"controller, and the two need different responses")
	assert.True(t, got.Observed.Known)
}

// "The object is not there" is a SUCCESSFUL observation of a bad state. The
// distinction drives the reconciler's cadence: a missing target keeps its
// fast poll, while an unreachable plug backs off.
func TestNormalizeObserve_AbsentIsAnAnswerNotAFailure(t *testing.T) {
	got := NormalizeObserve(&plugrpc.ObserveResponse{
		Ack:   &plugrpc.AckResponse{Ok: true},
		State: plugrpc.ObservedState_OBSERVED_STATE_ABSENT,
	}, nil, fixedNow)

	assert.Equal(t, publishstatus.PresenceAbsent, got.Observed.Presence)
	assert.True(t, got.Observed.Known,
		"we looked and we found nothing; that is knowledge")
	assert.True(t, got.Succeeded,
		"the observation itself worked, so the reconciler must not back off")
}

// A transport failure is NOT absence. Conflating them would raise a deletion
// alarm every time a plug restarted.
func TestNormalizeObserve_TransportErrorIsNotAbsence(t *testing.T) {
	got := NormalizeObserve(nil, errors.New("connection refused"), fixedNow)

	assert.NotEqual(t, publishstatus.PresenceAbsent, got.Observed.Presence,
		"an unreachable plug must never be read as a deleted target")
	assert.Equal(t, publishstatus.PresenceUnreadable, got.Observed.Presence)
	assert.False(t, got.Succeeded,
		"the observation failed, so the reconciler should back off")
	assert.Equal(t, publishstatus.PlugUnreachable, got.Health)
}

// An empty state field from a plug that answered must not read as absent
// either -- same reasoning, different cause.
func TestNormalizeObserve_UnspecifiedStateIsUnreadableNotAbsent(t *testing.T) {
	got := NormalizeObserve(&plugrpc.ObserveResponse{
		Ack: &plugrpc.AckResponse{Ok: true},
	}, nil, fixedNow)

	assert.Equal(t, publishstatus.PresenceUnreadable, got.Observed.Presence,
		"a plug that said nothing about the state has not told us it is gone")
	assert.True(t, got.Incoherent)
}

// A write-only target is permanently unreadable, not transiently. The
// reconciler must stop asking rather than retry forever.
func TestNormalizeObserve_UnsupportedIsPermanent(t *testing.T) {
	got := NormalizeObserve(&plugrpc.ObserveResponse{
		Ack:   &plugrpc.AckResponse{Ok: true},
		State: plugrpc.ObservedState_OBSERVED_STATE_UNSUPPORTED,
	}, nil, fixedNow)

	assert.Equal(t, publishstatus.PresenceUnsupported, got.Observed.Presence)
	assert.True(t, got.Succeeded,
		"the plug answered definitively; there is nothing to retry")
}

// A plug reporting an observation timestamp far in the future would let a
// stale observation outlive its TTL indefinitely, keeping a green badge on
// screen long after it stopped being true.
func TestNormalizeObserve_FutureTimestampIsClampedToNow(t *testing.T) {
	got := NormalizeObserve(&plugrpc.ObserveResponse{
		Ack:              &plugrpc.AckResponse{Ok: true},
		State:            plugrpc.ObservedState_OBSERVED_STATE_PRESENT,
		PayloadDigest:    digest("abc123"),
		ObservedAtUnixMs: fixedNow.Add(72 * time.Hour).UnixMilli(),
	}, nil, fixedNow)

	assert.False(t, got.Observed.At.After(fixedNow),
		"a plug's clock must not be able to postpone staleness: an observation "+
			"stamped in the future would never age out of in_sync")
	assert.True(t, got.Incoherent)
}

// An absent timestamp falls back to when Sailor received the answer, which is
// an upper bound on when the observation was true.
func TestNormalizeObserve_MissingTimestampFallsBackToReceipt(t *testing.T) {
	got := NormalizeObserve(&plugrpc.ObserveResponse{
		Ack:           &plugrpc.AckResponse{Ok: true},
		State:         plugrpc.ObservedState_OBSERVED_STATE_PRESENT,
		PayloadDigest: digest("abc123"),
	}, nil, fixedNow)

	assert.Equal(t, fixedNow, got.Observed.At)
}

// --- plan ---

func TestNormalizePlan_SuccessCarriesTargetsAndRenderedDigest(t *testing.T) {
	got := NormalizePlan(&plugrpc.DeployPlanResponse{
		Ack:            &plugrpc.AckResponse{Ok: true},
		Targets:        []*plugrpc.TargetRef{{Uri: "k8s://c/ns/configmap/name", Kind: "configmap"}},
		RenderedDigest: digest("abc123"),
	}, nil)

	assert.True(t, got.OK)
	require.Len(t, got.Targets, 1)
	assert.Equal(t, "k8s://c/ns/configmap/name", got.Targets[0].URI)
	assert.Equal(t, publishstatus.Digest("sha256:abc123"), got.RenderedDigest)
	assert.Equal(t, publishstatus.PlugHealthy, got.Health)
}

func TestNormalizePlan_BlockingViolationIsNotOK(t *testing.T) {
	got := NormalizePlan(&plugrpc.DeployPlanResponse{
		Ack: &plugrpc.AckResponse{Ok: false, Message: "owned by someone else"},
		Violations: []*plugrpc.Violation{
			{Code: "field_manager_conflict", Blocking: true, Message: "owned by someone else"},
		},
	}, nil)

	assert.False(t, got.OK)
	require.Len(t, got.Violations, 1)
	assert.True(t, got.Violations[0].Blocking)
	assert.Equal(t, "field_manager_conflict", got.Violations[0].Code)
}

// TestNormalizePlan_UnimplementedIsNotAnUnhealthyPlugOrABlock mirrors
// NormalizeDeploy's Unimplemented handling: a plug that does not support
// OnDeployPlan at all is old, not sick, and its absence of an opinion must
// not itself read as a safety problem -- the planner's caller decides
// separately what "this plug cannot be planned against" means for a required
// plug.
// TestNormalizePlan_BlockingViolationOverridesAnIncoherentOK is the case
// TestNormalizePlan_BlockingViolationIsNotOK does not cover: a plug that
// lists a blocking violation but ALSO claims Ack.Ok=true anyway. The blocking
// violation must win regardless of what the plug's own Ok says, the same
// pessimistic-resolution principle NormalizeDeploy applies to a contradictory
// response.
func TestNormalizePlan_BlockingViolationOverridesAnIncoherentOK(t *testing.T) {
	got := NormalizePlan(&plugrpc.DeployPlanResponse{
		Ack:        &plugrpc.AckResponse{Ok: true},
		Violations: []*plugrpc.Violation{{Code: "size_limit_exceeded", Blocking: true}},
	}, nil)

	assert.False(t, got.OK, "a blocking violation must never be waved through by Ok=true")
}

func TestNormalizePlan_UnimplementedIsNotAnUnhealthyPlugOrABlock(t *testing.T) {
	got := NormalizePlan(nil, status.Error(codes.Unimplemented, "unknown method"))

	assert.Equal(t, publishstatus.PlugHealthy, got.Health)
	assert.False(t, got.OK, "no plan was actually produced")
	assert.Empty(t, got.Violations, "absence of support is not itself a named violation")
	assert.True(t, got.Unsupported, "the caller needs to tell this apart from a plug that tried and failed")
}

// TestNormalizePlan_TransportFailureIsASyntheticBlockingViolation is the
// property the planner actually depends on: OnDeployPlan exists specifically
// to prove a write is safe before anything happens, so a plug that could not
// even be asked must not be silently skipped -- that would let an unsafe
// write through for the one reason (the plug being unreachable) that most
// needs catching.
func TestNormalizePlan_TransportFailureIsASyntheticBlockingViolation(t *testing.T) {
	got := NormalizePlan(nil, errors.New("connection refused"))

	assert.False(t, got.OK)
	assert.Equal(t, publishstatus.PlugUnreachable, got.Health)
	require.Len(t, got.Violations, 1)
	assert.True(t, got.Violations[0].Blocking)
	assert.Equal(t, "plan_unavailable", got.Violations[0].Code)
}

func TestNormalizePlan_NilResponseWithNilErrorIsIncoherent(t *testing.T) {
	require.NotPanics(t, func() {
		got := NormalizePlan(nil, nil)
		assert.True(t, got.Incoherent)
		assert.False(t, got.OK)
	})
}
