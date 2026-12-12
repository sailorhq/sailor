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

// Package publishstatus decides whether a publish target is in sync.
//
// It is the ONLY producer of SyncState in Sailor, it is pure, and it has no
// dependencies. Both properties are deliberate: the question "is what I
// published actually what's live?" has exactly one answer in the codebase,
// and that answer can be exhaustively tested without a database, a cluster or
// a clock.
//
// # The defect this package exists to prevent
//
// v0 carried the result of a publish in a two-valued ok flag. Two values
// cannot express three outcomes — succeeded, failed, and "I could not even
// try" — so the third collapsed into the cheapest neighbour. Concretely, the
// Kubernetes plug with a nil client logged "cannot deploy", wrote nothing,
// and returned ok=true; Sailor recorded a publish that moved zero bytes as a
// success and had no way of ever noticing.
//
// The fix is structural rather than careful:
//
//   - Every enum here has an UNSPECIFIED zero value that maps to Unknown. A
//     plug that forgets a field, or an old plug that has never heard of it,
//     lands on "I don't know" by default rather than on "it worked" by
//     accident.
//   - InSync has exactly one route through Derive: a fresh, present,
//     independently-read-back observation whose digest matches what Sailor
//     intended. There is no other arrow into it.
//   - Optimistic states decay with time; pessimistic ones do not. A stalled
//     reconciler therefore cannot leave stale green on screen, while a drift
//     finding persists until an observation contradicts it.
//
// The storage layer mirrors the second rule as an in_sync_requires_match
// CHECK constraint, so a false green is unrepresentable rather than merely
// unlikely.
package publishstatus

import (
	"fmt"
	"time"
)

// Digest is a content fingerprint in "sha256:<hex>" form. The empty string
// means "not known", which is distinct from "known to be empty".
type Digest string

// SyncState is the derived answer for one publish target.
type SyncState int

const (
	// Pending is the zero value: nothing is intended for this target yet, or
	// the plug disclaims it. Deliberately the zero value, so a half-built
	// struct is never mistaken for a verified one.
	Pending SyncState = iota
	// Applying is set by the publish layer while a dispatch is in flight.
	// Derive never returns it — it is not a function of the three facts.
	Applying
	// ReportedState means the plug said it wrote, and we have not yet looked
	// for ourselves. It is an optimistic state and is never green.
	ReportedState
	// InSync means an independent read-back matched what Sailor intended.
	// This is the only state that answers "yes" to "is it live?".
	InSync
	// Drifted means the target exists but holds something else.
	Drifted
	// Missing means the target is gone.
	Missing
	// Failed means the publish was attempted and definitively did not take.
	Failed
	// Unknown means Sailor cannot currently tell. Always carries a Reason.
	Unknown
)

var syncStateNames = map[SyncState]string{
	Pending: "pending", Applying: "applying", ReportedState: "reported",
	InSync: "in_sync", Drifted: "drifted", Missing: "missing",
	Failed: "failed", Unknown: "unknown",
}

// String returns the stable wire/storage name. These values are persisted as
// Postgres enum members and surfaced on the status API, so renaming one is
// both a migration and a wire change.
func (s SyncState) String() string {
	if n, ok := syncStateNames[s]; ok {
		return n
	}
	return fmt.Sprintf("syncstate(%d)", int(s))
}

// ParseSyncState is String's inverse, for reading a stored row back.
//
// An unrecognised string is an error rather than defaulting to Pending (the
// zero value): Pending is the specific, positive claim "nothing is intended
// for this target yet", and silently mapping a corrupted or future value
// onto it would make a decode failure indistinguishable from that claim.
func ParseSyncState(s string) (SyncState, error) {
	for state, n := range syncStateNames {
		if n == s {
			return state, nil
		}
	}
	return 0, fmt.Errorf("unknown SyncState %q", s)
}

// IsVerified reports whether this state means Sailor has independently
// confirmed the target. Only InSync qualifies — in particular ReportedState
// does not, because a plug's own word is not verification.
func (s SyncState) IsVerified() bool { return s == InSync }

// UnknownReason explains an Unknown verdict. "I don't know" is only
// actionable if it says what would make it knowable.
type UnknownReason int

const (
	ReasonNone UnknownReason = iota
	ReasonNeverObserved
	ReasonNoVerifyCapability
	ReasonPlugUnreachable
	ReasonPlugNotBooted
	ReasonObservationStale
	ReasonReadbackForbidden
	ReasonNoRenderDigest
	ReasonTargetUnsupported
	ReasonAckOnly
	ReasonIndeterminateWrite
)

var reasonNames = map[UnknownReason]string{
	ReasonNone: "none", ReasonNeverObserved: "never_observed",
	ReasonNoVerifyCapability: "no_verify_capability",
	ReasonPlugUnreachable:    "plug_unreachable", ReasonPlugNotBooted: "plug_not_booted",
	ReasonObservationStale: "observation_stale", ReasonReadbackForbidden: "readback_forbidden",
	ReasonNoRenderDigest: "no_render_digest", ReasonTargetUnsupported: "target_unsupported",
	ReasonAckOnly: "ack_only", ReasonIndeterminateWrite: "indeterminate_write",
}

func (r UnknownReason) String() string {
	if n, ok := reasonNames[r]; ok {
		return n
	}
	return fmt.Sprintf("unknownreason(%d)", int(r))
}

// ParseUnknownReason is String's inverse.
func ParseUnknownReason(s string) (UnknownReason, error) {
	for reason, n := range reasonNames {
		if n == s {
			return reason, nil
		}
	}
	return 0, fmt.Errorf("unknown UnknownReason %q", s)
}

// ApplyOutcome is what a plug reports about one apply.
//
// The zero value is Unspecified on purpose: a protocol-1 plug's bare ok=true
// arrives here as Unspecified and can only ever reach Unknown(ack_only).
type ApplyOutcome int

const (
	OutcomeUnspecified ApplyOutcome = iota
	OutcomeApplied
	OutcomeNoChange
	OutcomeRejected
	OutcomeFailed
	OutcomeSkipped
)

var applyOutcomeNames = map[ApplyOutcome]string{
	OutcomeUnspecified: "unspecified", OutcomeApplied: "applied",
	OutcomeNoChange: "no_change", OutcomeRejected: "rejected",
	OutcomeFailed: "failed", OutcomeSkipped: "skipped",
}

// String returns the stable name persisted as a Postgres column value.
// Renaming one is a migration, not a refactor.
func (o ApplyOutcome) String() string {
	if n, ok := applyOutcomeNames[o]; ok {
		return n
	}
	return fmt.Sprintf("applyoutcome(%d)", int(o))
}

// ParseApplyOutcome is String's inverse, for reading a stored row back.
//
// An unrecognised string is an ERROR, never OutcomeUnspecified by default:
// Unspecified already means "the plug said nothing", and silently mapping a
// corrupted or future value onto it would make a decode failure
// indistinguishable from that honest unknown.
func ParseApplyOutcome(s string) (ApplyOutcome, error) {
	for o, n := range applyOutcomeNames {
		if n == s {
			return o, nil
		}
	}
	return 0, fmt.Errorf("unknown ApplyOutcome %q", s)
}

// Presence is what an independent read-back found at the target.
type Presence int

const (
	PresenceUnspecified Presence = iota
	PresencePresent
	PresenceAbsent
	PresenceUnreadable
	PresenceUnsupported
)

var presenceNames = map[Presence]string{
	PresenceUnspecified: "unspecified", PresencePresent: "present",
	PresenceAbsent: "absent", PresenceUnreadable: "unreadable",
	PresenceUnsupported: "unsupported",
}

func (p Presence) String() string {
	if n, ok := presenceNames[p]; ok {
		return n
	}
	return fmt.Sprintf("presence(%d)", int(p))
}

// ParsePresence is String's inverse. An unrecognised string is an error, for
// the same reason ParseApplyOutcome is: the zero value already means
// something specific ("no observation was made"), and a silent default would
// make a decode failure look like a legitimate answer.
func ParsePresence(s string) (Presence, error) {
	for p, n := range presenceNames {
		if n == s {
			return p, nil
		}
	}
	return 0, fmt.Errorf("unknown Presence %q", s)
}

// PlugHealth is the publisher's view of a plug.
type PlugHealth int

const (
	PlugHealthUnknown PlugHealth = iota
	PlugHealthy
	PlugUnreachable
	PlugBootFailed
)

var plugHealthNames = map[PlugHealth]string{
	PlugHealthUnknown: "unknown", PlugHealthy: "healthy",
	PlugUnreachable: "unreachable", PlugBootFailed: "boot_failed",
}

func (h PlugHealth) String() string {
	if n, ok := plugHealthNames[h]; ok {
		return n
	}
	return fmt.Sprintf("plughealth(%d)", int(h))
}

// ParsePlugHealth is String's inverse.
func ParsePlugHealth(s string) (PlugHealth, error) {
	for h, n := range plugHealthNames {
		if n == s {
			return h, nil
		}
	}
	return 0, fmt.Errorf("unknown PlugHealth %q", s)
}

// DigestSource records whether Sailor computed the desired payload digest
// itself or had to trust the plug's rendering. Persisted so that "which of my
// targets are verified against a digest I computed?" is a query rather than
// an assumption.
type DigestSource int

const (
	DigestNone DigestSource = iota
	DigestSailorComputed
	DigestPlugPlanned
)

var digestSourceNames = map[DigestSource]string{
	DigestNone: "none", DigestSailorComputed: "sailor_computed",
	DigestPlugPlanned: "plug_planned",
}

func (d DigestSource) String() string {
	if n, ok := digestSourceNames[d]; ok {
		return n
	}
	return fmt.Sprintf("digestsource(%d)", int(d))
}

// ParseDigestSource is String's inverse.
func ParseDigestSource(s string) (DigestSource, error) {
	for d, n := range digestSourceNames {
		if n == s {
			return d, nil
		}
	}
	return 0, fmt.Errorf("unknown DigestSource %q", s)
}

// Desired is what Sailor intends the target to hold.
type Desired struct {
	Known         bool
	Version       uint32
	ContentDigest Digest
	PayloadDigest Digest
	DigestSource  DigestSource
	SetAt         time.Time
}

// Reported is what the plug claimed, at publish time.
type Reported struct {
	Known            bool
	Version          uint32
	PayloadDigest    Digest
	Outcome          ApplyOutcome
	VerifiedReadback bool
	// Indeterminate marks an apply that timed out or was abandoned: it may or
	// may not have landed. Calling that failed would be as wrong as calling
	// it succeeded.
	Indeterminate bool
	At            time.Time
}

// Observed is what an independent read-back actually found.
type Observed struct {
	Known         bool
	Presence      Presence
	Version       uint32
	PayloadDigest Digest
	// Owner is the field manager or object owner now holding the target, used
	// to tell "a human ran kubectl edit" apart from "another controller is
	// fighting us".
	Owner string
	At    time.Time
}

// Capability is what the plug behind this target can do.
type Capability struct {
	SupportsObserve bool
	SupportsPlan    bool
	RendersVerbatim bool
	Health          PlugHealth
}

// Verdict is the derived answer.
type Verdict struct {
	State  SyncState
	Reason UnknownReason
	Detail string
}

func verdict(s SyncState) Verdict { return Verdict{State: s} }

func unknown(r UnknownReason, detail string) Verdict {
	return Verdict{State: Unknown, Reason: r, Detail: detail}
}

// Derive computes the verdict for one publish target.
//
// Rules are ordered and the first match wins. The ordering encodes a
// precedence: what we cannot know outranks what we were told, and what we
// independently saw outranks both.
func Derive(d Desired, r Reported, o Observed, c Capability, ttl time.Duration, now time.Time) Verdict {
	// 1. Nothing intended yet.
	if !d.Known {
		return verdict(Pending)
	}

	// 2-3. We cannot learn anything through a plug that is down. This
	// outranks a previously-good observation on purpose: the question is
	// whether the target is live NOW, and through a dead plug we cannot say.
	switch c.Health {
	case PlugBootFailed:
		return unknown(ReasonPlugNotBooted,
			"the plug never booted successfully, so nothing it was asked to publish can be confirmed")
	case PlugUnreachable:
		return unknown(ReasonPlugUnreachable,
			"the plug is unreachable; the last observation, if any, is preserved with its age")
	case PlugHealthUnknown:
		// The zero value. A caller that never established the plug's health
		// has not earned a green target, however good the rest of the inputs
		// look. This is the same discipline as OutcomeUnspecified: a field
		// nobody set must read as "I don't know", never as "it worked".
		return unknown(ReasonPlugNotBooted,
			"the plug's health has not been established, so nothing it reports can be trusted yet")
	}

	// 4. An apply that timed out may or may not have landed.
	if r.Known && r.Indeterminate && o.Presence != PresencePresent {
		return unknown(ReasonIndeterminateWrite,
			"the apply did not complete within its deadline and may or may not have taken effect")
	}

	// 5-6. Definite negatives from the plug.
	switch r.Outcome {
	case OutcomeRejected, OutcomeFailed:
		return verdict(Failed)
	case OutcomeSkipped:
		// The plug is not responsible for this resource, so there is nothing
		// to be out of sync with.
		return verdict(Pending)
	}

	// 7-9. What we independently saw, where it is conclusive on its own.
	switch o.Presence {
	case PresenceAbsent:
		return verdict(Missing)
	case PresenceUnreadable:
		return unknown(ReasonReadbackForbidden,
			"the plug may write this target but is not permitted to read it back")
	case PresenceUnsupported:
		return unknown(ReasonTargetUnsupported,
			"this target kind cannot be read back at all")
	}

	// 10. A plug that cannot read back leaves its targets permanently
	// unverifiable. That is a standing defect in the estate, and it must be
	// visible rather than quietly green.
	if !c.SupportsObserve {
		return unknown(ReasonNoVerifyCapability,
			"the plug does not support read-back, so Sailor can never confirm this target; "+
				"upgrading the plug makes it verifiable")
	}

	// 11. We have a present observation: compare it.
	if o.Known && o.Presence == PresencePresent {
		if d.PayloadDigest == "" {
			return unknown(ReasonNoRenderDigest,
				"the plug does not render content verbatim and reported no planned digest, "+
					"so there is nothing to compare the observation against")
		}
		if o.PayloadDigest == "" {
			return unknown(ReasonAckOnly,
				"the observation carries no digest, so the target's presence is known but its content is not")
		}
		// Drift is checked BEFORE staleness, and the ordering is the whole
		// asymmetry of this package: optimistic states decay, pessimistic ones
		// do not. An old observation showing the wrong content is still
		// evidence of the wrong content — ageing it into "unknown" would
		// quietly retract a finding nothing has contradicted.
		if o.PayloadDigest != d.PayloadDigest {
			return verdict(Drifted)
		}
		// Version 0 means the target carries no version label, which is not
		// evidence of drift — the digest comparison above already proved the
		// content.
		if o.Version != 0 && o.Version != d.Version {
			return verdict(Drifted)
		}
		// Only green expires. Past the freshness window, "it matched when we
		// last looked" stops being an answer to "is it live now?".
		if now.Sub(o.At) > ttl {
			return unknown(ReasonObservationStale,
				"the last observation matched, but is older than this target's freshness window")
		}
		return verdict(InSync)
	}

	// 12. No usable observation yet. What the plug told us is the best we have,
	// and it is never green.
	if r.Known {
		switch r.Outcome {
		case OutcomeApplied, OutcomeNoChange:
			return verdict(ReportedState)
		case OutcomeUnspecified:
			return unknown(ReasonAckOnly,
				"the plug acknowledged the call but reported no outcome, which tells us the "+
					"request returned, not that the target holds our content")
		}
	}

	return verdict(Pending)
}
