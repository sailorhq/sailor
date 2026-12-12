package publishstatus

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const ttl = 10 * time.Minute

var (
	now      = time.Date(2026, 10, 22, 12, 0, 0, 0, time.UTC)
	digestA  = Digest("sha256:" + "aa" + "00000000000000000000000000000000000000000000000000000000000000")
	digestB  = Digest("sha256:" + "bb" + "00000000000000000000000000000000000000000000000000000000000000")
	fresh    = now.Add(-1 * time.Minute)
	stale    = now.Add(-30 * time.Minute)
	verifies = Capability{SupportsObserve: true, Health: PlugHealthy}
)

// healthyDesired is a target Sailor intends to hold digestA at version 7.
func healthyDesired() Desired {
	return Desired{
		Known:         true,
		Version:       7,
		ContentDigest: digestA,
		PayloadDigest: digestA,
		DigestSource:  DigestSailorComputed,
		SetAt:         now.Add(-5 * time.Minute),
	}
}

func appliedReport() Reported {
	return Reported{
		Known:            true,
		Version:          7,
		PayloadDigest:    digestA,
		Outcome:          OutcomeApplied,
		VerifiedReadback: true,
		At:               now.Add(-4 * time.Minute),
	}
}

func matchingObservation() Observed {
	return Observed{
		Known:         true,
		Presence:      PresencePresent,
		Version:       7,
		PayloadDigest: digestA,
		Owner:         "sailor.sailorhq.dev/publisher",
		At:            fresh,
	}
}

// ---------------------------------------------------------------------------
// The property that decision 7 rests on
// ---------------------------------------------------------------------------

// TestDerive_InSyncRequiresAMatchingPresentObservation is the single most
// important test in the rewrite.
//
// v0's defect was that a two-valued ok flag let "I could not even try" collapse
// into "succeeded". v1's answer is that InSync has exactly one route: a fresh,
// present, independently-read-back observation whose digest matches what Sailor
// intended. This enumerates the cross-product of every input dimension and
// asserts that nothing else EVER reaches InSync.
//
// If this test is ever weakened, Sailor has stopped being able to answer
// "is what I published actually what's live?" honestly.
func TestDerive_InSyncRequiresAMatchingPresentObservation(t *testing.T) {
	outcomes := []ApplyOutcome{
		OutcomeUnspecified, OutcomeApplied, OutcomeNoChange,
		OutcomeRejected, OutcomeFailed, OutcomeSkipped,
	}
	presences := []Presence{
		PresenceUnspecified, PresencePresent, PresenceAbsent,
		PresenceUnreadable, PresenceUnsupported,
	}
	healths := []PlugHealth{PlugHealthUnknown, PlugHealthy, PlugUnreachable, PlugBootFailed}
	digests := []Digest{"", digestA, digestB}
	observedAts := map[string]time.Time{"fresh": fresh, "stale": stale}

	for _, outcome := range outcomes {
		for _, presence := range presences {
			for _, health := range healths {
				for _, obsDigest := range digests {
					for _, obsVersion := range []uint32{0, 7, 9} {
						for label, obsAt := range observedAts {
							for _, supportsObserve := range []bool{true, false} {
								d := healthyDesired()
								r := appliedReport()
								r.Outcome = outcome

								o := Observed{
									Known:         presence != PresenceUnspecified,
									Presence:      presence,
									Version:       obsVersion,
									PayloadDigest: obsDigest,
									At:            obsAt,
								}
								c := Capability{SupportsObserve: supportsObserve, Health: health}

								v := Derive(d, r, o, c, ttl, now)
								if v.State != InSync {
									continue
								}

								// Reaching InSync is only legitimate under all
								// of these simultaneously.
								assert.Equal(t, PresencePresent, presence,
									"InSync requires a PRESENT observation")
								assert.Equal(t, digestA, obsDigest,
									"InSync requires the observed digest to match desired")
								assert.Equal(t, "fresh", label,
									"InSync requires a fresh observation")
								assert.True(t, supportsObserve,
									"InSync requires a plug that can actually read back")
								assert.Equal(t, PlugHealthy, health,
									"InSync requires a healthy plug")
								assert.NotEqual(t, OutcomeRejected, outcome,
									"a rejected apply can never be InSync")
								assert.NotEqual(t, OutcomeFailed, outcome,
									"a failed apply can never be InSync")
								assert.Contains(t, []uint32{0, 7}, obsVersion,
									"a version mismatch is drift, not sync")
							}
						}
					}
				}
			}
		}
	}
}

// TestDerive_LegacyAckNeverReachesInSync pins the exact v0 bug.
//
// A protocol-1 plug returns a bare Ok:true, which arrives as
// OutcomeUnspecified because the enum's zero value is deliberately
// "unspecified" rather than "applied". Whatever else is true, that must not
// become a green target.
func TestDerive_LegacyAckNeverReachesInSync(t *testing.T) {
	d := healthyDesired()
	r := Reported{Known: true, Version: 7, Outcome: OutcomeUnspecified, At: now.Add(-time.Minute)}

	t.Run("with no observation", func(t *testing.T) {
		v := Derive(d, r, Observed{}, verifies, ttl, now)
		assert.Equal(t, Unknown, v.State)
		assert.Equal(t, ReasonAckOnly, v.Reason,
			"a bare ok tells us the call returned, not that the target holds our content")
	})

	t.Run("with an observation carrying no digest", func(t *testing.T) {
		o := Observed{Known: true, Presence: PresencePresent, Version: 7, At: fresh}
		v := Derive(d, r, o, verifies, ttl, now)
		assert.Equal(t, Unknown, v.State)
		assert.Equal(t, ReasonAckOnly, v.Reason,
			"an observation with no digest cannot confirm anything")
	})
}

// TestDerive_NilTargetIsFailedNotUnknown — BREAK-001. A plug that could not
// even reach its target reports OutcomeFailed, and that is a definite negative,
// not an absence of knowledge.
func TestDerive_NilTargetIsFailedNotUnknown(t *testing.T) {
	r := Reported{Known: true, Outcome: OutcomeFailed, At: now.Add(-time.Minute)}
	v := Derive(healthyDesired(), r, Observed{}, verifies, ttl, now)

	assert.Equal(t, Failed, v.State,
		"a publish that wrote nothing is a failure; v0 reported it as success (BREAK-001)")
	assert.Equal(t, ReasonNone, v.Reason, "a definite failure carries no unknown-reason")
}

// ---------------------------------------------------------------------------
// Rule-by-rule
// ---------------------------------------------------------------------------

func TestDerive_Rules(t *testing.T) {
	tests := []struct {
		name       string
		desired    Desired
		reported   Reported
		observed   Observed
		capability Capability
		wantState  SyncState
		wantReason UnknownReason
		why        string
	}{
		{
			name:      "nothing intended yet",
			desired:   Desired{},
			wantState: Pending,
			why:       "a target with no desired version has nothing to be out of sync with",
		},
		{
			name:       "plug failed to boot",
			desired:    healthyDesired(),
			capability: Capability{Health: PlugBootFailed},
			wantState:  Unknown,
			wantReason: ReasonPlugNotBooted,
			why:        "a plug that never booted cannot have published anything",
		},
		{
			name:       "plug unreachable outranks a stale green",
			desired:    healthyDesired(),
			reported:   appliedReport(),
			observed:   matchingObservation(),
			capability: Capability{SupportsObserve: true, Health: PlugUnreachable},
			wantState:  Unknown,
			wantReason: ReasonPlugUnreachable,
			why:        "we cannot confirm anything through a plug we cannot reach, even if the last look was good",
		},
		{
			name:       "rejected apply",
			desired:    healthyDesired(),
			reported:   Reported{Known: true, Outcome: OutcomeRejected, At: fresh},
			capability: verifies,
			wantState:  Failed,
			why:        "the target refused the write; nothing was changed",
		},
		{
			name:       "skipped: plug disclaims this resource",
			desired:    healthyDesired(),
			reported:   Reported{Known: true, Outcome: OutcomeSkipped, At: fresh},
			capability: verifies,
			wantState:  Pending,
			why:        "a plug that is not responsible for a resource leaves it un-published, not failed",
		},
		{
			name:       "target deleted",
			desired:    healthyDesired(),
			reported:   appliedReport(),
			observed:   Observed{Known: true, Presence: PresenceAbsent, At: fresh},
			capability: verifies,
			wantState:  Missing,
			why:        "the object we published is gone; that is a definite answer, not an unknown",
		},
		{
			name:       "read-back forbidden",
			desired:    healthyDesired(),
			reported:   appliedReport(),
			observed:   Observed{Known: true, Presence: PresenceUnreadable, At: fresh},
			capability: verifies,
			wantState:  Unknown,
			wantReason: ReasonReadbackForbidden,
			why:        "a cluster may allow patch but deny get; we must say we do not know",
		},
		{
			name:       "target kind cannot be read back at all",
			desired:    healthyDesired(),
			reported:   appliedReport(),
			observed:   Observed{Known: true, Presence: PresenceUnsupported, At: fresh},
			capability: verifies,
			wantState:  Unknown,
			wantReason: ReasonTargetUnsupported,
		},
		{
			name:       "plug cannot verify",
			desired:    healthyDesired(),
			reported:   appliedReport(),
			capability: Capability{SupportsObserve: false, Health: PlugHealthy},
			wantState:  Unknown,
			wantReason: ReasonNoVerifyCapability,
			why:        "a protocol-1 plug's targets are permanently unverifiable, and that must be visible",
		},
		{
			name:       "applied but not yet observed",
			desired:    healthyDesired(),
			reported:   appliedReport(),
			capability: verifies,
			wantState:  ReportedState,
			why:        "the plug says it wrote; we have not independently looked yet",
		},
		{
			name:       "content drift",
			desired:    healthyDesired(),
			reported:   appliedReport(),
			observed:   Observed{Known: true, Presence: PresencePresent, Version: 7, PayloadDigest: digestB, At: fresh},
			capability: verifies,
			wantState:  Drifted,
			why:        "somebody edited the target out from under us",
		},
		{
			name:       "version drift",
			desired:    healthyDesired(),
			reported:   appliedReport(),
			observed:   Observed{Known: true, Presence: PresencePresent, Version: 9, PayloadDigest: digestA, At: fresh},
			capability: verifies,
			wantState:  Drifted,
			why:        "the digest matches but the version label does not; something else is managing this object",
		},
		{
			name:       "stale observation decays out of green",
			desired:    healthyDesired(),
			reported:   appliedReport(),
			observed:   Observed{Known: true, Presence: PresencePresent, Version: 7, PayloadDigest: digestA, At: stale},
			capability: verifies,
			wantState:  Unknown,
			wantReason: ReasonObservationStale,
			why:        "optimistic states must decay with time, or a stalled reconciler leaves stale green on screen",
		},
		{
			name: "no render digest from a non-verbatim plug",
			desired: Desired{
				Known: true, Version: 7, ContentDigest: digestA,
				PayloadDigest: "", DigestSource: DigestPlugPlanned,
			},
			reported:   appliedReport(),
			observed:   matchingObservation(),
			capability: Capability{SupportsObserve: true, Health: PlugHealthy},
			wantState:  Unknown,
			wantReason: ReasonNoRenderDigest,
			why:        "without a desired digest there is nothing to compare against",
		},
		{
			name:       "indeterminate write",
			desired:    healthyDesired(),
			reported:   Reported{Known: true, Outcome: OutcomeUnspecified, Indeterminate: true, At: fresh},
			capability: verifies,
			wantState:  Unknown,
			wantReason: ReasonIndeterminateWrite,
			why:        "a timed-out apply may or may not have landed; calling it failed would be the same lie in the other direction",
		},
		{
			name:       "healthy, verified, in sync",
			desired:    healthyDesired(),
			reported:   appliedReport(),
			observed:   matchingObservation(),
			capability: verifies,
			wantState:  InSync,
			why:        "the one legitimate route to green",
		},
		{
			name:       "no-change apply is still success",
			desired:    healthyDesired(),
			reported:   Reported{Known: true, Version: 7, PayloadDigest: digestA, Outcome: OutcomeNoChange, At: fresh},
			observed:   matchingObservation(),
			capability: verifies,
			wantState:  InSync,
			why:        "an idempotent re-apply that changed nothing is a successful publish",
		},
		{
			name:       "observed version 0 is not drift",
			desired:    healthyDesired(),
			reported:   appliedReport(),
			observed:   Observed{Known: true, Presence: PresencePresent, Version: 0, PayloadDigest: digestA, At: fresh},
			capability: verifies,
			wantState:  InSync,
			why:        "a target with no version label still verifies by digest; 0 means 'not reported'",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			v := Derive(tc.desired, tc.reported, tc.observed, tc.capability, ttl, now)
			assert.Equal(t, tc.wantState, v.State, tc.why)
			assert.Equal(t, tc.wantReason, v.Reason, "unknown-reason mismatch: %s", tc.why)
		})
	}
}

// ---------------------------------------------------------------------------
// Invariants
// ---------------------------------------------------------------------------

// TestDerive_UnknownAlwaysCarriesAReasonAndOthersNever mirrors the
// unknown_has_reason CHECK constraint in the schema. "I don't know" is only
// actionable if it says why.
func TestDerive_UnknownAlwaysCarriesAReasonAndOthersNever(t *testing.T) {
	for _, outcome := range []ApplyOutcome{
		OutcomeUnspecified, OutcomeApplied, OutcomeNoChange, OutcomeRejected, OutcomeFailed, OutcomeSkipped,
	} {
		for _, presence := range []Presence{
			PresenceUnspecified, PresencePresent, PresenceAbsent, PresenceUnreadable, PresenceUnsupported,
		} {
			for _, health := range []PlugHealth{PlugHealthUnknown, PlugHealthy, PlugUnreachable, PlugBootFailed} {
				for _, supportsObserve := range []bool{true, false} {
					r := appliedReport()
					r.Outcome = outcome
					o := Observed{Known: presence != PresenceUnspecified, Presence: presence,
						Version: 7, PayloadDigest: digestA, At: fresh}
					c := Capability{SupportsObserve: supportsObserve, Health: health}

					v := Derive(healthyDesired(), r, o, c, ttl, now)

					if v.State == Unknown {
						require.NotEqual(t, ReasonNone, v.Reason,
							"Unknown with no reason is unactionable (outcome=%v presence=%v health=%v observe=%v)",
							outcome, presence, health, supportsObserve)
					} else {
						require.Equal(t, ReasonNone, v.Reason,
							"a non-Unknown state must not carry an unknown-reason (state=%v)", v.State)
					}
				}
			}
		}
	}
}

// TestDerive_IsPure guards the property the whole design leans on: the same
// inputs always give the same verdict, with no hidden clock or global state.
func TestDerive_IsPure(t *testing.T) {
	d, r, o := healthyDesired(), appliedReport(), matchingObservation()
	first := Derive(d, r, o, verifies, ttl, now)
	for i := 0; i < 50; i++ {
		assert.Equal(t, first, Derive(d, r, o, verifies, ttl, now),
			"Derive must be a pure function of its arguments")
	}
}

// TestDerive_PessimisticStatesDoNotDecay — the asymmetry that keeps the model
// honest. Optimistic states expire with time; negative findings persist until
// a new observation contradicts them.
func TestDerive_PessimisticStatesDoNotDecay(t *testing.T) {
	drift := Observed{Known: true, Presence: PresencePresent, Version: 7, PayloadDigest: digestB, At: stale}
	v := Derive(healthyDesired(), appliedReport(), drift, verifies, ttl, now)
	assert.Equal(t, Drifted, v.State,
		"a stale drift finding is still a drift finding; only green expires")

	missing := Observed{Known: true, Presence: PresenceAbsent, At: stale}
	v = Derive(healthyDesired(), appliedReport(), missing, verifies, ttl, now)
	assert.Equal(t, Missing, v.State, "a stale missing finding is still missing")
}

func TestDerive_VerdictCarriesDetailForUnknown(t *testing.T) {
	v := Derive(healthyDesired(), appliedReport(), Observed{},
		Capability{SupportsObserve: false, Health: PlugHealthy}, ttl, now)
	require.Equal(t, Unknown, v.State)
	assert.NotEmpty(t, v.Detail,
		"an operator reading 'unknown' needs a sentence explaining what would make it knowable")
}

// ---------------------------------------------------------------------------
// Enum hygiene
// ---------------------------------------------------------------------------

// TestZeroValuesAreTheSafeOnes is the structural lesson of BREAK-001: a
// forgotten field must land on "I don't know", never on "it worked".
func TestZeroValuesAreTheSafeOnes(t *testing.T) {
	assert.Equal(t, OutcomeUnspecified, ApplyOutcome(0),
		"a plug that forgets to set Outcome must not be read as success")
	assert.Equal(t, PresenceUnspecified, Presence(0))
	assert.Equal(t, PlugHealthUnknown, PlugHealth(0))
	assert.Equal(t, DigestNone, DigestSource(0))

	var v Verdict
	assert.Equal(t, Pending, v.State, "the zero Verdict must not be InSync")
}

func TestStateAndReasonStringsAreStable(t *testing.T) {
	// These strings are persisted as Postgres enum values and surfaced on the
	// status API, so renaming one is a migration and a wire change.
	assert.Equal(t, "in_sync", InSync.String())
	assert.Equal(t, "drifted", Drifted.String())
	assert.Equal(t, "missing", Missing.String())
	assert.Equal(t, "failed", Failed.String())
	assert.Equal(t, "unknown", Unknown.String())
	assert.Equal(t, "pending", Pending.String())
	assert.Equal(t, "reported", ReportedState.String())

	assert.Equal(t, "no_verify_capability", ReasonNoVerifyCapability.String())
	assert.Equal(t, "observation_stale", ReasonObservationStale.String())
	assert.Equal(t, "ack_only", ReasonAckOnly.String())
	assert.Equal(t, "indeterminate_write", ReasonIndeterminateWrite.String())
	assert.Equal(t, "none", ReasonNone.String())
}

func TestSyncState_IsVerified(t *testing.T) {
	assert.True(t, InSync.IsVerified())
	for _, s := range []SyncState{Pending, Applying, ReportedState, Drifted, Missing, Failed, Unknown} {
		assert.False(t, s.IsVerified(),
			"%s must not count as verified; only an InSync target has been independently confirmed", s)
	}
}

// TestApplyOutcomeStringsAreStable, like the SyncState/UnknownReason strings
// above, pins values a store backend persists as text -- renaming one is a
// migration, not a refactor.
func TestApplyOutcomeStringsAreStable(t *testing.T) {
	assert.Equal(t, "unspecified", OutcomeUnspecified.String())
	assert.Equal(t, "applied", OutcomeApplied.String())
	assert.Equal(t, "no_change", OutcomeNoChange.String())
	assert.Equal(t, "rejected", OutcomeRejected.String())
	assert.Equal(t, "failed", OutcomeFailed.String())
	assert.Equal(t, "skipped", OutcomeSkipped.String())
}

func TestParseApplyOutcome_RoundTripsEveryValue(t *testing.T) {
	for _, o := range []ApplyOutcome{
		OutcomeUnspecified, OutcomeApplied, OutcomeNoChange,
		OutcomeRejected, OutcomeFailed, OutcomeSkipped,
	} {
		got, err := ParseApplyOutcome(o.String())
		require.NoError(t, err)
		assert.Equal(t, o, got)
	}
}

// TestParseApplyOutcome_UnknownStringIsAnError matters specifically because
// the zero value, Unspecified, is the "I don't know" state -- so a decode
// failure silently defaulting to it would turn a corrupted or unrecognised
// row into something indistinguishable from "the plug said nothing", rather
// than visibly failing the read.
func TestParseApplyOutcome_UnknownStringIsAnError(t *testing.T) {
	_, err := ParseApplyOutcome("not-a-real-outcome")
	require.Error(t, err)
}

func TestPresenceStringsAreStable(t *testing.T) {
	assert.Equal(t, "unspecified", PresenceUnspecified.String())
	assert.Equal(t, "present", PresencePresent.String())
	assert.Equal(t, "absent", PresenceAbsent.String())
	assert.Equal(t, "unreadable", PresenceUnreadable.String())
	assert.Equal(t, "unsupported", PresenceUnsupported.String())
}

func TestParsePresence_RoundTripsEveryValue(t *testing.T) {
	for _, p := range []Presence{
		PresenceUnspecified, PresencePresent, PresenceAbsent,
		PresenceUnreadable, PresenceUnsupported,
	} {
		got, err := ParsePresence(p.String())
		require.NoError(t, err)
		assert.Equal(t, p, got)
	}
}

func TestParsePresence_UnknownStringIsAnError(t *testing.T) {
	_, err := ParsePresence("not-a-real-presence")
	require.Error(t, err)
}

func TestPlugHealthStringsAreStable(t *testing.T) {
	assert.Equal(t, "unknown", PlugHealthUnknown.String())
	assert.Equal(t, "healthy", PlugHealthy.String())
	assert.Equal(t, "unreachable", PlugUnreachable.String())
	assert.Equal(t, "boot_failed", PlugBootFailed.String())
}

func TestParsePlugHealth_RoundTripsEveryValue(t *testing.T) {
	for _, h := range []PlugHealth{
		PlugHealthUnknown, PlugHealthy, PlugUnreachable, PlugBootFailed,
	} {
		got, err := ParsePlugHealth(h.String())
		require.NoError(t, err)
		assert.Equal(t, h, got)
	}
}

func TestDigestSourceStringsAreStable(t *testing.T) {
	assert.Equal(t, "none", DigestNone.String())
	assert.Equal(t, "sailor_computed", DigestSailorComputed.String())
	assert.Equal(t, "plug_planned", DigestPlugPlanned.String())
}

func TestParseDigestSource_RoundTripsEveryValue(t *testing.T) {
	for _, d := range []DigestSource{DigestNone, DigestSailorComputed, DigestPlugPlanned} {
		got, err := ParseDigestSource(d.String())
		require.NoError(t, err)
		assert.Equal(t, d, got)
	}
}

func TestParseDigestSource_UnknownStringIsAnError(t *testing.T) {
	_, err := ParseDigestSource("not-a-real-source")
	require.Error(t, err)
}

func TestParseSyncState_RoundTripsEveryValue(t *testing.T) {
	for _, s := range []SyncState{
		Pending, Applying, ReportedState, InSync, Drifted, Missing, Failed, Unknown,
	} {
		got, err := ParseSyncState(s.String())
		require.NoError(t, err)
		assert.Equal(t, s, got)
	}
}

// TestParseSyncState_UnknownStringIsAnError matters even more here than for
// the other enums: Pending is the zero value, and silently defaulting an
// unrecognised string to it would make a corrupted or truncated row read
// back as "nothing is intended for this target yet" -- a specific, false
// claim, not a neutral default.
func TestParseSyncState_UnknownStringIsAnError(t *testing.T) {
	_, err := ParseSyncState("not-a-real-state")
	require.Error(t, err)
}

func TestParseUnknownReason_RoundTripsEveryValue(t *testing.T) {
	for _, r := range []UnknownReason{
		ReasonNone, ReasonNeverObserved, ReasonNoVerifyCapability, ReasonPlugUnreachable,
		ReasonPlugNotBooted, ReasonObservationStale, ReasonReadbackForbidden,
		ReasonNoRenderDigest, ReasonTargetUnsupported, ReasonAckOnly, ReasonIndeterminateWrite,
	} {
		got, err := ParseUnknownReason(r.String())
		require.NoError(t, err)
		assert.Equal(t, r, got)
	}
}

func TestParseUnknownReason_UnknownStringIsAnError(t *testing.T) {
	_, err := ParseUnknownReason("not-a-real-reason")
	require.Error(t, err)
}
