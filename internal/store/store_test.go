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

package store_test

import (
	"testing"
	"time"

	"github.com/sailorhq/sailor/internal/publishstatus"
	"github.com/sailorhq/sailor/internal/store"
	"github.com/stretchr/testify/assert"
)

// ValidateSyncStateInvariant is the Go-level half of the guarantee pgstore's
// in_sync_requires_match and unknown_has_reason CHECK constraints also
// enforce at the row level. Two backstops, not one: an application bug and a
// hand-run UPDATE are different failure modes, and memstore has no CHECK
// constraints of its own to catch the first.

func TestValidateSyncStateInvariant_InSyncWithoutMatchingObservationIsRefused(t *testing.T) {
	err := store.ValidateSyncStateInvariant(store.PublishTarget{
		TargetURI: "k8s://x",
		Desired:   publishstatus.Desired{Known: true, Version: 1, PayloadDigest: "sha256:a"},
		SyncState: publishstatus.InSync,
		// Observed left entirely at its zero value.
	})
	assert.ErrorIs(t, err, store.ErrSyncStateInvariant)
}

func TestValidateSyncStateInvariant_InSyncRejectsEachMismatchIndependently(t *testing.T) {
	base := publishstatus.Desired{Known: true, Version: 3, PayloadDigest: "sha256:a"}
	now := time.Now().UTC()

	cases := map[string]publishstatus.Observed{
		"wrong presence": {
			Known: true, Presence: publishstatus.PresenceAbsent,
			Version: 3, PayloadDigest: "sha256:a", At: now,
		},
		"wrong digest": {
			Known: true, Presence: publishstatus.PresencePresent,
			Version: 3, PayloadDigest: "sha256:DIFFERENT", At: now,
		},
		"wrong version": {
			Known: true, Presence: publishstatus.PresencePresent,
			Version: 4, PayloadDigest: "sha256:a", At: now,
		},
		"zero observed-at": {
			Known: true, Presence: publishstatus.PresencePresent,
			Version: 3, PayloadDigest: "sha256:a", At: time.Time{},
		},
		"not known at all": {},
	}

	for name, observed := range cases {
		t.Run(name, func(t *testing.T) {
			err := store.ValidateSyncStateInvariant(store.PublishTarget{
				TargetURI: "k8s://x", Desired: base, Observed: observed,
				SyncState: publishstatus.InSync,
			})
			assert.ErrorIs(t, err, store.ErrSyncStateInvariant)
		})
	}
}

func TestValidateSyncStateInvariant_InSyncWithAMatchingObservationIsAccepted(t *testing.T) {
	now := time.Now().UTC()
	err := store.ValidateSyncStateInvariant(store.PublishTarget{
		TargetURI: "k8s://x",
		Desired:   publishstatus.Desired{Known: true, Version: 3, PayloadDigest: "sha256:a"},
		Observed: publishstatus.Observed{
			Known: true, Presence: publishstatus.PresencePresent,
			Version: 3, PayloadDigest: "sha256:a", At: now,
		},
		SyncState: publishstatus.InSync,
	})
	assert.NoError(t, err)
}

// TestValidateSyncStateInvariant_UnknownMustCarryAReason mirrors the plan's
// unknown_has_reason CHECK: "I don't know" is only actionable if it says
// what would make it knowable, so a bare Unknown with ReasonNone is just as
// much a lie as a false in_sync -- it claims uncertainty while discarding
// the one thing that would let an operator resolve it.
func TestValidateSyncStateInvariant_UnknownMustCarryAReason(t *testing.T) {
	err := store.ValidateSyncStateInvariant(store.PublishTarget{
		TargetURI:     "k8s://x",
		SyncState:     publishstatus.Unknown,
		UnknownReason: publishstatus.ReasonNone,
	})
	assert.ErrorIs(t, err, store.ErrSyncStateInvariant)
}

func TestValidateSyncStateInvariant_UnknownWithAReasonIsAccepted(t *testing.T) {
	err := store.ValidateSyncStateInvariant(store.PublishTarget{
		TargetURI:     "k8s://x",
		SyncState:     publishstatus.Unknown,
		UnknownReason: publishstatus.ReasonNeverObserved,
	})
	assert.NoError(t, err)
}

// TestValidateSyncStateInvariant_NonUnknownMustNotCarryAReason is the
// mirror case the CHECK's "=" (not just "->") catches: a reason attached to
// a state that isn't Unknown is stale data from a PREVIOUS verdict, left
// behind by a caller that updated SyncState without clearing it -- exactly
// the kind of thing a full-row upsert is supposed to make impossible, so the
// validator refuses to persist it rather than accept a row that is lying
// about which verdict it currently holds.
func TestValidateSyncStateInvariant_NonUnknownMustNotCarryAReason(t *testing.T) {
	err := store.ValidateSyncStateInvariant(store.PublishTarget{
		TargetURI:     "k8s://x",
		SyncState:     publishstatus.Pending,
		UnknownReason: publishstatus.ReasonPlugUnreachable,
	})
	assert.ErrorIs(t, err, store.ErrSyncStateInvariant)
}

func TestValidateSyncStateInvariant_NonUnknownWithNoReasonIsAccepted(t *testing.T) {
	err := store.ValidateSyncStateInvariant(store.PublishTarget{
		TargetURI: "k8s://x",
		SyncState: publishstatus.Pending,
	})
	assert.NoError(t, err)
}
