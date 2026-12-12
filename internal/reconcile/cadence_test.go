package reconcile_test

import (
	"testing"
	"time"

	"github.com/sailorhq/sailor/internal/publishstatus"
	"github.com/sailorhq/sailor/internal/reconcile"
	"github.com/sailorhq/sailor/internal/store"
	"github.com/stretchr/testify/assert"
)

func TestCadenceFor(t *testing.T) {
	tests := []struct {
		name   string
		state  publishstatus.SyncState
		reason publishstatus.UnknownReason
		want   time.Duration
	}{
		{"in_sync", publishstatus.InSync, publishstatus.ReasonNone, reconcile.CadenceInSync},
		{"drifted", publishstatus.Drifted, publishstatus.ReasonNone, reconcile.CadenceDriftedOrMissing},
		{"missing", publishstatus.Missing, publishstatus.ReasonNone, reconcile.CadenceDriftedOrMissing},
		{"failed", publishstatus.Failed, publishstatus.ReasonNone, reconcile.CadenceDriftedOrMissing},
		{"unknown no_verify_capability", publishstatus.Unknown, publishstatus.ReasonNoVerifyCapability, reconcile.CadenceUnverifiable},
		{"unknown plug_unreachable", publishstatus.Unknown, publishstatus.ReasonPlugUnreachable, reconcile.CadenceDriftedOrMissing},
		{"pending", publishstatus.Pending, publishstatus.ReasonNone, reconcile.CadenceAwaitingFirst},
		{"reported", publishstatus.ReportedState, publishstatus.ReasonNone, reconcile.CadenceAwaitingFirst},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, reconcile.CadenceFor(tc.state, tc.reason))
		})
	}
}

func TestIsDue_NeverObservedIsAlwaysDue(t *testing.T) {
	target := store.PublishTarget{SyncState: publishstatus.InSync}
	assert.True(t, reconcile.IsDue(target, time.Now()))
}

func TestIsDue_InSyncIsNotDueBeforeItsCadence(t *testing.T) {
	now := time.Now()
	target := store.PublishTarget{
		SyncState: publishstatus.InSync,
		Observed:  publishstatus.Observed{At: now.Add(-1 * time.Minute)},
	}
	assert.False(t, reconcile.IsDue(target, now), "1m < the 5m in_sync cadence")
}

func TestIsDue_InSyncIsDueAfterItsCadence(t *testing.T) {
	now := time.Now()
	target := store.PublishTarget{
		SyncState: publishstatus.InSync,
		Observed:  publishstatus.Observed{At: now.Add(-6 * time.Minute)},
	}
	assert.True(t, reconcile.IsDue(target, now), "6m > the 5m in_sync cadence")
}

func TestIsDue_DriftedChecksFasterThanInSync(t *testing.T) {
	now := time.Now()
	target := store.PublishTarget{
		SyncState: publishstatus.Drifted,
		Observed:  publishstatus.Observed{At: now.Add(-90 * time.Second)},
	}
	assert.True(t, reconcile.IsDue(target, now), "90s > the 60s drifted cadence")
}
