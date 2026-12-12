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
	"fmt"
	"strings"
	"time"

	plugrpc "github.com/sailorhq/plug/sdk/proto"
	"github.com/sailorhq/sailor/internal/publishstatus"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// This file is the boundary where a plug's CLAIMS become the FACTS that
// publishstatus.Derive reasons over. Everything downstream — the in_sync
// CHECK constraint, the drift alarms, the console's badges — is only as
// honest as what happens here.
//
// Three rules it follows throughout:
//
//  1. Nothing optimistic is inferred. A field the plug did not set means the
//     plug said nothing, never that the answer is yes.
//  2. A contradiction resolves pessimistically AND is flagged. Believing the
//     favourable half of an incoherent response is how a false green gets in,
//     and the contradiction itself is a defect in that plug worth surfacing.
//  3. Nothing here panics on a malformed response. v0 dereferenced
//     resp.Ack.Ok without checking err, so any transport failure took the
//     whole server down; and its own unimplemented RPCs returned (nil, nil),
//     which is not a legal gRPC result at all.
//
// Everything is a pure function of its arguments plus an injected `now`. The
// one place in the system where "did this write land?" is decided should have
// no clients, no clock and no database, so that every answer it can give is
// reachable from a table.

// digestAlgo is the only hash Sailor compares. A digest in any other
// algorithm is not comparable and must not be made to look like it is.
const digestAlgo = "sha256"

// DeployResult is the normalised outcome of one apply.
type DeployResult struct {
	// Reported feeds publishstatus.Derive directly.
	Reported publishstatus.Reported
	// Health is what this exchange says about the plug itself, which is a
	// different question from what it says about the target.
	Health publishstatus.PlugHealth
	// Target is what the plug says it wrote to, empty when it did not say.
	Target TargetRef
	// Message is the plug's own words, surfaced to the operator verbatim.
	Message string
	// Violations ride along as warnings on a success, or as the explanation
	// on a rejection.
	Violations []Violation
	// Incoherent marks a response that contradicted itself or was malformed.
	// The result is still usable — resolved pessimistically — but the plug
	// has a bug and somebody should hear about it.
	Incoherent bool
	// Note explains Incoherent, for logs and the console.
	Note string
}

// TargetRef is the Sailor-side spelling of a plug's target identity.
type TargetRef struct {
	URI       string
	Kind      string
	Name      string
	Namespace string
	Owner     string
	Locator   map[string]string
}

// Violation is one reason a plan or apply was refused.
type Violation struct {
	Code     string
	Message  string
	Blocking bool
	Field    string
}

// NormalizeDeploy converts one OnDeploySignal/OnDeployPlan exchange into the
// facts the status model consumes.
//
// resp and err are exactly what the gRPC call returned, including the
// (nil, nil) that v0's unimplemented handlers produced.
func NormalizeDeploy(resp *plugrpc.DeployResponse, err error, now time.Time) DeployResult {
	out := DeployResult{
		Health:   publishstatus.PlugHealthy,
		Reported: publishstatus.Reported{At: now},
	}

	if err != nil {
		return normalizeDeployError(out, err, now)
	}

	if resp == nil {
		// (nil, nil): no response and no error. Not a legal gRPC result, and
		// exactly what v0's unimplemented RPCs returned before detonating
		// their caller (C10).
		out.Incoherent = true
		out.Note = "plug returned neither a response nor an error, which is not a " +
			"legal gRPC result"
		out.Health = publishstatus.PlugHealthUnknown
		out.Message = "plug returned an empty result"
		return out
	}

	out.Reported.Known = true
	out.Message = resp.GetAck().GetMessage()
	out.Violations = normalizeViolations(resp.GetViolations())

	if t := resp.GetTarget(); t != nil {
		out.Target = TargetRef{
			URI:       t.GetUri(),
			Kind:      t.GetKind(),
			Name:      t.GetName(),
			Namespace: t.GetNamespace(),
			Owner:     t.GetOwner(),
			Locator:   t.GetLocator(),
		}
	}

	out.Reported.Outcome = normalizeOutcome(resp.GetOutcome())
	out.Reported.Version = resp.GetVersion()

	// INDETERMINATE is modelled as a flag rather than an outcome, because it
	// is orthogonal to what was attempted: the question it leaves open is
	// "did it land", not "what was tried". Derive reads the flag first and
	// never lets an indeterminate write reach a terminal state in either
	// direction.
	if resp.GetOutcome() == plugrpc.ApplyOutcome_APPLY_OUTCOME_INDETERMINATE {
		out.Reported.Indeterminate = true
	}

	// A v1 plug has no outcome field, so this is where its bare ok=true lands:
	// Unspecified, which Derive can only turn into unknown(ack_only). The
	// safety lives in the zero value rather than in the plug's diligence,
	// which is the entire point of the protocol change.
	if out.Reported.Outcome == publishstatus.OutcomeUnspecified {
		// Deliberately NOT inferring Applied from ok=true. That inference is
		// precisely C2.
		out.Reported.VerifiedReadback = false
		out.Reported.Indeterminate = false
		return out
	}

	// A response that claims a successful outcome while its ack says
	// otherwise is self-contradictory. The pessimistic reading is the only
	// safe one; crediting the write on the strength of the half that suits us
	// is how a target goes green without anything having been written.
	//
	// An ABSENT ack is not a contradiction: a v2 plug need not populate the
	// v1 field at all. Only an ack that is present and explicitly not-ok
	// conflicts with a success claim.
	ackPresent := resp.GetAck() != nil
	ackOK := resp.GetAck().GetOk()
	if ackPresent && !ackOK && isSuccessOutcome(out.Reported.Outcome) {
		out.Incoherent = true
		out.Note = fmt.Sprintf("plug reported outcome %v with ack.ok=false; "+
			"resolved as failed", out.Reported.Outcome)
		out.Reported.Outcome = publishstatus.OutcomeFailed
		out.Reported.VerifiedReadback = false
		return out
	}

	// The digest is only carried when it is comparable. A hash in an
	// algorithm Sailor does not use cannot be compared against the desired
	// digest, and relabelling it would produce a permanent, inexplicable
	// mismatch that reads as drift forever.
	if d := resp.GetWrittenDigest(); d != nil {
		normalized, ok := normalizeDigest(d)
		if !ok {
			out.Incoherent = true
			out.Note = fmt.Sprintf("plug reported a %q digest, which Sailor cannot "+
				"compare against its own %s digests; treated as no digest at all",
				d.GetAlgo(), digestAlgo)
		} else {
			out.Reported.PayloadDigest = normalized
		}
	}

	// A read-back claim without a digest to show for it is not a verification
	// of anything.
	out.Reported.VerifiedReadback = resp.GetVerifiedReadback() &&
		out.Reported.PayloadDigest != ""
	if resp.GetVerifiedReadback() && out.Reported.PayloadDigest == "" {
		out.Incoherent = true
		out.Note = "plug claimed a verified read-back but reported no comparable " +
			"digest; there is nothing it could have verified against"
	}

	return out
}

// normalizeDeployError maps a transport failure onto the right kind of
// not-success. The distinctions here are the ones that matter operationally:
// "it definitely did not happen", "it may have happened", and "this plug does
// not do that".
func normalizeDeployError(out DeployResult, err error, now time.Time) DeployResult {
	out.Reported.Known = true
	out.Reported.At = now
	out.Message = err.Error()

	code := codes.Unknown
	if s, ok := status.FromError(err); ok {
		code = s.Code()
	}

	switch {
	case code == codes.Unimplemented:
		// An optional RPC this plug does not have. Being old is not being
		// broken, and marking it unhealthy would take a working legacy plug
		// out of rotation for no reason.
		out.Reported.Outcome = publishstatus.OutcomeSkipped
		out.Health = publishstatus.PlugHealthy
		return out

	case code == codes.DeadlineExceeded ||
		code == codes.Canceled ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, context.Canceled):
		// The request was sent and the answer never arrived. The write may
		// have landed. Calling it failed invites a retry that could
		// double-write; calling it applied leaves a target nobody checks.
		// Only the reconciler can resolve this, by looking.
		out.Reported.Indeterminate = true
		out.Reported.Outcome = publishstatus.OutcomeUnspecified
		out.Health = publishstatus.PlugHealthy
		return out

	case code == codes.Unavailable ||
		strings.Contains(err.Error(), "connection refused"):
		out.Reported.Outcome = publishstatus.OutcomeFailed
		out.Health = publishstatus.PlugUnreachable
		return out
	}

	// Anything else: the call failed and we have no reason to think the
	// write happened.
	out.Reported.Outcome = publishstatus.OutcomeFailed
	out.Health = publishstatus.PlugUnreachable
	return out
}

func normalizeOutcome(o plugrpc.ApplyOutcome) publishstatus.ApplyOutcome {
	switch o {
	case plugrpc.ApplyOutcome_APPLY_OUTCOME_APPLIED:
		return publishstatus.OutcomeApplied
	case plugrpc.ApplyOutcome_APPLY_OUTCOME_NO_CHANGE:
		return publishstatus.OutcomeNoChange
	case plugrpc.ApplyOutcome_APPLY_OUTCOME_REJECTED:
		return publishstatus.OutcomeRejected
	case plugrpc.ApplyOutcome_APPLY_OUTCOME_FAILED:
		return publishstatus.OutcomeFailed
	case plugrpc.ApplyOutcome_APPLY_OUTCOME_SKIPPED:
		return publishstatus.OutcomeSkipped
	default:
		// Includes UNSPECIFIED and any value added by a newer plug than this
		// Sailor knows about. An unrecognised outcome is not a success.
		return publishstatus.OutcomeUnspecified
	}
}

func isSuccessOutcome(o publishstatus.ApplyOutcome) bool {
	return o == publishstatus.OutcomeApplied || o == publishstatus.OutcomeNoChange
}

// normalizeDigest converts a wire digest to the store's "algo:hex" spelling,
// refusing anything Sailor cannot compare.
func normalizeDigest(d *plugrpc.Digest) (publishstatus.Digest, bool) {
	algo := strings.ToLower(strings.TrimSpace(d.GetAlgo()))
	hex := strings.ToLower(strings.TrimSpace(d.GetHex()))

	if hex == "" {
		return "", false
	}
	// An empty algo is read as sha256 rather than rejected: it is the only
	// hash in the protocol and a plug omitting the field is far more likely
	// to mean "the obvious one" than to mean something else.
	if algo == "" {
		algo = digestAlgo
	}
	if algo != digestAlgo {
		return "", false
	}
	return publishstatus.Digest(algo + ":" + hex), true
}

func normalizeViolations(vs []*plugrpc.Violation) []Violation {
	if len(vs) == 0 {
		return nil
	}
	out := make([]Violation, 0, len(vs))
	for _, v := range vs {
		if v == nil {
			continue
		}
		out = append(out, Violation{
			Code:     v.GetCode(),
			Message:  v.GetMessage(),
			Blocking: v.GetBlocking(),
			Field:    v.GetField(),
		})
	}
	return out
}

// --- capabilities ---

// Capabilities is what Sailor believes a plug can do.
type Capabilities struct {
	ProtocolVersion uint32
	SupportsPlan    bool
	SupportsObserve bool
	SupportsTargets bool
	RendersVerbatim bool
	SupportsDryRun  bool
	// SupportsConsumerEnumeration means the plug implements ExpectedConsumers
	// -- it can enumerate which consumer identities should currently be
	// reading a given target (e.g. the k8s plug, via PodSpec introspection).
	// This is what lets the reconciler answer "all N replicas confirmed" for
	// a target, rather than only "these consumers have self-reported" -- and
	// it is inherently plug-shape specific, never claimed by a plug with no
	// enumerable consumer set (S3, for instance).
	SupportsConsumerEnumeration bool
	PlugVersion                 string
	Health                      publishstatus.PlugHealth
	Incoherent                  bool
	Note                        string
}

// Capability projects onto what publishstatus.Derive needs.
func (c Capabilities) Capability() publishstatus.Capability {
	return publishstatus.Capability{
		SupportsObserve: c.SupportsObserve,
		SupportsPlan:    c.SupportsPlan,
		RendersVerbatim: c.RendersVerbatim,
		Health:          c.Health,
	}
}

// NormalizeCapabilities interprets a Capabilities exchange.
//
// Negotiation costs nothing because the absence of the RPC IS the answer: a
// plug that does not implement it returns codes.Unimplemented, which means
// protocol 1 with every capability false. No registry, no version header, no
// handshake to keep in sync.
func NormalizeCapabilities(resp *plugrpc.CapabilitiesResponse, err error) Capabilities {
	legacy := Capabilities{ProtocolVersion: 1, Health: publishstatus.PlugHealthy}

	if err != nil {
		code := codes.Unknown
		if s, ok := status.FromError(err); ok {
			code = s.Code()
		}
		if code == codes.Unimplemented {
			// A v1 plug. It keeps working; its targets are permanently
			// unknown(no_verify_capability), which is loud rather than
			// silent — and strictly better than treating its acks as proof.
			return legacy
		}

		// Could not be reached. Crucially NOT recorded as a v1 plug: doing so
		// would make an outage look like an old plug and hide it. The
		// capabilities are unknown, so nothing is claimed.
		legacy.ProtocolVersion = 0
		legacy.Health = publishstatus.PlugUnreachable
		legacy.Note = err.Error()
		return legacy
	}

	if resp == nil {
		legacy.Health = publishstatus.PlugHealthUnknown
		legacy.Incoherent = true
		legacy.Note = "plug returned neither a response nor an error"
		return legacy
	}

	out := Capabilities{
		ProtocolVersion: 1,
		PlugVersion:     resp.GetPlugVersion(),
		Health:          publishstatus.PlugHealthy,
	}

	if resp.GetProtocolVersion() != plugrpc.ProtocolVersion_PROTOCOL_VERSION_2 {
		// The plug answered but will not claim v2. Its v2 capability claims
		// are not believed: a plug that does not speak the protocol cannot be
		// asked the protocol's questions, whatever its bools say.
		if resp.GetSupportsPlan() || resp.GetSupportsObserve() || resp.GetSupportsTargets() ||
			resp.GetSupportsConsumerEnumeration() {
			out.Incoherent = true
			out.Note = fmt.Sprintf("plug reported protocol version %v while claiming "+
				"v2 capabilities; the claims are ignored",
				resp.GetProtocolVersion())
		}
		return out
	}

	out.ProtocolVersion = 2
	out.SupportsPlan = resp.GetSupportsPlan()
	out.SupportsObserve = resp.GetSupportsObserve()
	out.SupportsTargets = resp.GetSupportsTargets()
	out.RendersVerbatim = resp.GetRendersVerbatim()
	out.SupportsDryRun = resp.GetSupportsDryRun()
	out.SupportsConsumerEnumeration = resp.GetSupportsConsumerEnumeration()

	// Dry run is only reachable through OnDeployPlan. Believing the claim
	// without it would mean Sailor skips its own validation in favour of a
	// server-side check that cannot be invoked.
	if out.SupportsDryRun && !out.SupportsPlan {
		out.SupportsDryRun = false
		out.Incoherent = true
		out.Note = "plug claimed dry-run support without plan support; dry run is " +
			"only reachable through OnDeployPlan, so the claim is void"
	}

	return out
}

// --- observation ---

// ObserveResult is the normalised outcome of one read-back.
type ObserveResult struct {
	Observed publishstatus.Observed
	Health   publishstatus.PlugHealth
	// Succeeded reports whether the OBSERVATION worked, which is a different
	// question from whether it found what it hoped for. "The object is gone"
	// is a successful observation of a bad state, and the reconciler must
	// keep its fast cadence for it rather than backing off as it would after
	// a transport failure.
	Succeeded  bool
	Message    string
	Incoherent bool
	Note       string
}

// NormalizeObserve converts one Observe exchange into an observation.
func NormalizeObserve(resp *plugrpc.ObserveResponse, err error, now time.Time) ObserveResult {
	out := ObserveResult{Health: publishstatus.PlugHealthy}

	if err != nil {
		code := codes.Unknown
		if s, ok := status.FromError(err); ok {
			code = s.Code()
		}

		out.Message = err.Error()
		out.Observed = publishstatus.Observed{
			Known:    true,
			Presence: publishstatus.PresenceUnreadable,
			At:       now,
		}

		if code == codes.Unimplemented {
			// This plug cannot be asked. Permanent, not transient.
			out.Observed.Presence = publishstatus.PresenceUnsupported
			out.Succeeded = true
			return out
		}

		// Explicitly NOT absence. Conflating an unreachable plug with a
		// deleted target would raise a deletion alarm every time a plug
		// restarted.
		out.Health = publishstatus.PlugUnreachable
		return out
	}

	if resp == nil {
		out.Incoherent = true
		out.Note = "plug returned neither a response nor an error"
		out.Health = publishstatus.PlugHealthUnknown
		out.Observed = publishstatus.Observed{
			Known:    true,
			Presence: publishstatus.PresenceUnreadable,
			At:       now,
		}
		return out
	}

	out.Message = resp.GetAck().GetMessage()
	out.Observed = publishstatus.Observed{
		Known:   true,
		Version: resp.GetVersion(),
		At:      observedAt(resp.GetObservedAtUnixMs(), now, &out),
	}

	if t := resp.GetTarget(); t != nil {
		out.Observed.Owner = t.GetOwner()
	}

	switch resp.GetState() {
	case plugrpc.ObservedState_OBSERVED_STATE_PRESENT:
		out.Observed.Presence = publishstatus.PresencePresent
		out.Succeeded = true
		if d := resp.GetPayloadDigest(); d != nil {
			if normalized, ok := normalizeDigest(d); ok {
				out.Observed.PayloadDigest = normalized
			} else {
				out.Incoherent = true
				out.Note = fmt.Sprintf("plug reported a %q digest, which cannot be "+
					"compared against Sailor's %s digests", d.GetAlgo(), digestAlgo)
			}
		}

	case plugrpc.ObservedState_OBSERVED_STATE_ABSENT:
		// A successful observation of a bad state.
		out.Observed.Presence = publishstatus.PresenceAbsent
		out.Succeeded = true

	case plugrpc.ObservedState_OBSERVED_STATE_UNSUPPORTED:
		// Permanently unreadable. Definitive, so there is nothing to retry.
		out.Observed.Presence = publishstatus.PresenceUnsupported
		out.Succeeded = true

	case plugrpc.ObservedState_OBSERVED_STATE_UNREADABLE:
		out.Observed.Presence = publishstatus.PresenceUnreadable

	default:
		// UNSPECIFIED, or a state a newer plug knows and this Sailor does
		// not. Either way the plug has not told us the object is gone, and
		// reading it as absence would raise a false deletion alarm.
		out.Observed.Presence = publishstatus.PresenceUnreadable
		out.Incoherent = true
		out.Note = "plug answered without setting an observed state"
	}

	return out
}

// observedAt resolves the plug's timestamp, never trusting it past now.
//
// A future stamp would postpone staleness indefinitely, keeping a green badge
// on screen long after it stopped being true. Optimistic states are supposed
// to decay; a plug's clock must not be able to stop that.
func observedAt(unixMs int64, now time.Time, out *ObserveResult) time.Time {
	if unixMs <= 0 {
		// Receipt time is an upper bound on when the observation was true,
		// which is the safe direction to err in.
		return now
	}
	at := time.UnixMilli(unixMs).UTC()
	if at.After(now) {
		out.Incoherent = true
		out.Note = fmt.Sprintf("plug reported an observation time %s in the future; "+
			"clamped to now so the observation can still go stale", at.Sub(now))
		return now
	}
	return at
}

// --- consumer enumeration ---

// ExpectedConsumersResult is the normalised outcome of one ExpectedConsumers
// exchange.
type ExpectedConsumersResult struct {
	ConsumerIDs []string
	Health      publishstatus.PlugHealth
	// Unsupported marks a plug that does not implement ExpectedConsumers at
	// all (codes.Unimplemented) -- a capability gap, not a failure. Callers
	// should have already skipped this call based on
	// Capabilities.SupportsConsumerEnumeration; this is the same belt-and-
	// braces handling NormalizePlan gives OnDeployPlan.
	Unsupported bool
	Message     string
	Incoherent  bool
	Note        string
}

// NormalizeExpectedConsumers converts one ExpectedConsumers exchange into the
// facts a caller cross-references consumer sightings against.
func NormalizeExpectedConsumers(resp *plugrpc.ExpectedConsumersResponse, err error) ExpectedConsumersResult {
	if err != nil {
		code := codes.Unknown
		if s, ok := status.FromError(err); ok {
			code = s.Code()
		}
		if code == codes.Unimplemented {
			return ExpectedConsumersResult{Health: publishstatus.PlugHealthy, Unsupported: true}
		}
		return ExpectedConsumersResult{Health: publishstatus.PlugUnreachable, Message: err.Error()}
	}

	if resp == nil {
		return ExpectedConsumersResult{
			Health:     publishstatus.PlugHealthUnknown,
			Incoherent: true,
			Note:       "plug returned neither a response nor an error",
		}
	}

	out := ExpectedConsumersResult{Health: publishstatus.PlugHealthy, ConsumerIDs: resp.GetConsumerIds()}
	if !resp.GetAck().GetOk() {
		out.Incoherent = true
		out.Message = resp.GetAck().GetMessage()
		out.Note = "plug answered ExpectedConsumers with ack.ok=false"
	}
	return out
}

// --- deploy plan ---

// PlanResponse is the normalised outcome of one OnDeployPlan exchange.
type PlanResponse struct {
	// OK mirrors the plug's own Ack.Ok, with the pessimistic corrections
	// NormalizeDeploy already applies: a response with a blocking violation
	// is never OK regardless of what Ack says.
	OK             bool
	Violations     []Violation
	Targets        []TargetRef
	RenderedDigest publishstatus.Digest
	Health         publishstatus.PlugHealth
	Message        string
	// Unsupported marks a plug that does not implement OnDeployPlan at all
	// (codes.Unimplemented) -- distinct from Incoherent, which marks a plug
	// that DOES implement it but answered with something malformed. The
	// planner needs to tell these apart: an unsupported plug is a capability
	// gap to report once at boot, a plan that comes back wrong every time is
	// a bug in that plug worth surfacing on every call.
	Unsupported bool
	Incoherent  bool
	Note        string
}

// NormalizePlan converts one OnDeployPlan exchange into the facts a planner
// reasons over.
//
// A transport failure here is NOT silently skipped the way Capabilities'
// Unimplemented is. OnDeployPlan exists specifically to prove a write is
// safe before anything happens; a plug that could not even be asked must
// surface as a synthetic BLOCKING violation, because treating "I could not
// reach this plug" as "this plug has nothing to object to" would let an
// unsafe write through for exactly the reason most worth catching.
func NormalizePlan(resp *plugrpc.DeployPlanResponse, err error) PlanResponse {
	if err != nil {
		code := codes.Unknown
		if s, ok := status.FromError(err); ok {
			code = s.Code()
		}

		if code == codes.Unimplemented {
			// An optional RPC this plug does not have. Being old is not
			// being broken, and the caller decides separately what "cannot
			// be planned against" means for a plug that is required.
			return PlanResponse{Health: publishstatus.PlugHealthy, Unsupported: true}
		}

		return PlanResponse{
			Health:  publishstatus.PlugUnreachable,
			Message: err.Error(),
			Violations: []Violation{{
				Code:     "plan_unavailable",
				Message:  fmt.Sprintf("could not obtain a plan from this plug: %v", err),
				Blocking: true,
			}},
		}
	}

	if resp == nil {
		// (nil, nil): not a legal gRPC result. See NormalizeDeploy's
		// identical handling of C10.
		return PlanResponse{
			Health:     publishstatus.PlugHealthUnknown,
			Incoherent: true,
			Note:       "plug returned neither a response nor an error, which is not a legal gRPC result",
			Message:    "plug returned an empty result",
		}
	}

	out := PlanResponse{
		Health:     publishstatus.PlugHealthy,
		OK:         resp.GetAck().GetOk(),
		Message:    resp.GetAck().GetMessage(),
		Violations: normalizeViolations(resp.GetViolations()),
	}

	for _, blocking := range out.Violations {
		if blocking.Blocking {
			out.OK = false
			break
		}
	}

	for _, t := range resp.GetTargets() {
		out.Targets = append(out.Targets, TargetRef{
			URI: t.GetUri(), Kind: t.GetKind(), Name: t.GetName(),
			Namespace: t.GetNamespace(), Owner: t.GetOwner(), Locator: t.GetLocator(),
		})
	}

	if d := resp.GetRenderedDigest(); d != nil {
		if normalized, ok := normalizeDigest(d); ok {
			out.RenderedDigest = normalized
		} else {
			out.Incoherent = true
			out.Note = fmt.Sprintf("plug reported a %q rendered_digest, which Sailor cannot "+
				"compare against its own %s digests", d.GetAlgo(), digestAlgo)
		}
	}

	return out
}
