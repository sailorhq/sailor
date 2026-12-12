package reconcile_test

import (
	"testing"
	"time"

	"github.com/sailorhq/sailor/internal/publishstatus"
	"github.com/sailorhq/sailor/internal/reconcile"
	"github.com/sailorhq/sailor/internal/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func healthyCapability() publishstatus.Capability {
	return publishstatus.Capability{SupportsObserve: true, SupportsPlan: true, Health: publishstatus.PlugHealthy}
}

func desiredAt(digest string, version uint32, at time.Time) publishstatus.Desired {
	return publishstatus.Desired{
		Known: true, Version: version,
		PayloadDigest: publishstatus.Digest(digest), DigestSource: publishstatus.DigestSailorComputed, SetAt: at,
	}
}

func TestEvaluate_MatchingObservationIsInSyncNoDriftEvent(t *testing.T) {
	now := time.Now()
	target := store.PublishTarget{
		Resource: "config", TargetURI: "k8s://mumbai/config",
		Desired: desiredAt("sha256:abc", 3, now.Add(-time.Hour)),
	}
	observed := publishstatus.Observed{
		Known: true, Presence: publishstatus.PresencePresent,
		Version: 3, PayloadDigest: "sha256:abc", At: now,
	}

	out := reconcile.Evaluate(target, observed, healthyCapability(), reconcile.DefaultTTL, now)

	assert.Equal(t, publishstatus.InSync, out.Target.SyncState)
	assert.Nil(t, out.DriftEvent, "a matching observation is not a drift finding")
}

func TestEvaluate_MismatchedContentIsDriftedAndEmitsOneEvent(t *testing.T) {
	now := time.Now()
	target := store.PublishTarget{
		Resource: "config", TargetURI: "k8s://mumbai/config",
		Desired: desiredAt("sha256:abc", 3, now.Add(-time.Hour)),
	}
	observed := publishstatus.Observed{
		Known: true, Presence: publishstatus.PresencePresent,
		Version: 3, PayloadDigest: "sha256:DIFFERENT", Owner: "kubectl-client-side-apply", At: now,
	}

	out := reconcile.Evaluate(target, observed, healthyCapability(), reconcile.DefaultTTL, now)

	assert.Equal(t, publishstatus.Drifted, out.Target.SyncState)
	require.NotNil(t, out.DriftEvent, "a content mismatch IS a drift finding")
	assert.Equal(t, store.DriftKindDrifted, out.DriftEvent.Kind)
	assert.Contains(t, out.DriftEvent.Detail, "kubectl-client-side-apply",
		"the field manager/owner must be captured so a hand-edit is distinguishable from another controller")
}

func TestEvaluate_AbsentTargetIsMissingAndEmitsOneEvent(t *testing.T) {
	now := time.Now()
	target := store.PublishTarget{
		Resource: "config", TargetURI: "k8s://mumbai/config",
		Desired: desiredAt("sha256:abc", 3, now.Add(-time.Hour)),
	}
	observed := publishstatus.Observed{Known: true, Presence: publishstatus.PresenceAbsent, At: now}

	out := reconcile.Evaluate(target, observed, healthyCapability(), reconcile.DefaultTTL, now)

	assert.Equal(t, publishstatus.Missing, out.Target.SyncState)
	require.NotNil(t, out.DriftEvent)
	assert.Equal(t, store.DriftKindMissing, out.DriftEvent.Kind)
}

// TestEvaluate_RepeatedDriftedObservationEmitsNoSecondEvent is the
// "heartbeat, not an event" rule: the SAME bad state found again is not a
// new finding.
func TestEvaluate_RepeatedDriftedObservationEmitsNoSecondEvent(t *testing.T) {
	now := time.Now()
	target := store.PublishTarget{
		Resource: "config", TargetURI: "k8s://mumbai/config",
		Desired:   desiredAt("sha256:abc", 3, now.Add(-time.Hour)),
		SyncState: publishstatus.Drifted, // already recorded as drifted
	}
	observed := publishstatus.Observed{
		Known: true, Presence: publishstatus.PresencePresent,
		Version: 3, PayloadDigest: "sha256:DIFFERENT", At: now,
	}

	out := reconcile.Evaluate(target, observed, healthyCapability(), reconcile.DefaultTTL, now)

	assert.Equal(t, publishstatus.Drifted, out.Target.SyncState)
	assert.Nil(t, out.DriftEvent, "the same already-recorded bad state must not re-fire")
}

// TestEvaluate_TransitionBetweenTwoBadStatesEmitsANewEvent: Drifted ->
// Missing is still a transition -- a materially different fact (the wrong
// content got deleted) than the one already on record.
func TestEvaluate_TransitionBetweenTwoBadStatesEmitsANewEvent(t *testing.T) {
	now := time.Now()
	target := store.PublishTarget{
		Resource: "config", TargetURI: "k8s://mumbai/config",
		Desired:   desiredAt("sha256:abc", 3, now.Add(-time.Hour)),
		SyncState: publishstatus.Drifted,
	}
	observed := publishstatus.Observed{Known: true, Presence: publishstatus.PresenceAbsent, At: now}

	out := reconcile.Evaluate(target, observed, healthyCapability(), reconcile.DefaultTTL, now)

	assert.Equal(t, publishstatus.Missing, out.Target.SyncState)
	require.NotNil(t, out.DriftEvent, "a transition to a DIFFERENT bad state is still a new finding")
	assert.Equal(t, store.DriftKindMissing, out.DriftEvent.Kind)
}

func TestEvaluate_RecoveryFromDriftedToInSyncEmitsNoEvent(t *testing.T) {
	now := time.Now()
	target := store.PublishTarget{
		Resource: "config", TargetURI: "k8s://mumbai/config",
		Desired:   desiredAt("sha256:abc", 3, now.Add(-time.Hour)),
		SyncState: publishstatus.Drifted,
	}
	observed := publishstatus.Observed{
		Known: true, Presence: publishstatus.PresencePresent,
		Version: 3, PayloadDigest: "sha256:abc", At: now,
	}

	out := reconcile.Evaluate(target, observed, healthyCapability(), reconcile.DefaultTTL, now)

	assert.Equal(t, publishstatus.InSync, out.Target.SyncState)
	assert.Nil(t, out.DriftEvent, "recovering to in_sync is good news, not a drift finding")
}

func TestEvaluate_UnreachablePlugPreservesLastGoodObservationAsUnknown(t *testing.T) {
	now := time.Now()
	lastGood := publishstatus.Observed{
		Known: true, Presence: publishstatus.PresencePresent,
		Version: 3, PayloadDigest: "sha256:abc", At: now.Add(-10 * time.Minute),
	}
	target := store.PublishTarget{
		Resource: "config", TargetURI: "k8s://mumbai/config",
		Desired:   desiredAt("sha256:abc", 3, now.Add(-time.Hour)),
		SyncState: publishstatus.InSync,
		Observed:  lastGood,
	}

	// Observe() was not even attempted here -- the caller
	// (Reconciler.observeAndRecord) passes target.Observed UNCHANGED on a
	// transport failure, with the plug's Health marked Unreachable, so the
	// last good observation's age survives rather than being blanked out.
	out := reconcile.Evaluate(target, lastGood,
		publishstatus.Capability{SupportsObserve: true, Health: publishstatus.PlugUnreachable},
		reconcile.DefaultTTL, now)

	assert.Equal(t, publishstatus.Unknown, out.Target.SyncState)
	assert.Equal(t, publishstatus.ReasonPlugUnreachable, out.Target.UnknownReason)
	assert.Nil(t, out.DriftEvent, "an unreachable plug is not itself a drift finding")
	assert.Equal(t, lastGood.At, out.Target.Observed.At,
		"the last good observation's age must survive a transport failure, not be blanked out")
}
