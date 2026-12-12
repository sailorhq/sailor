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
package reconcile

import (
	"time"

	"github.com/sailorhq/sailor/internal/publishstatus"
	"github.com/sailorhq/sailor/internal/store"
)

// Cadences, per the design notes. A target's current SyncState decides how
// soon it comes due again -- NOT a fixed global interval -- because the cost
// of being wrong differs by state: a stale in_sync is a false green sitting
// on a dashboard, while a target nobody has looked at yet (Pending/
// ReportedState) should be confirmed almost immediately.
const (
	CadenceInSync           = 5 * time.Minute
	CadenceAwaitingFirst    = 15 * time.Second
	CadenceDriftedOrMissing = 60 * time.Second
	CadenceUnverifiable     = time.Hour

	// DefaultTTL is how long an in_sync verdict stays green before
	// publishstatus.Derive ages it into unknown(observation_stale) on its
	// own. Independent of CadenceInSync: the cadence is how often THIS
	// reconciler re-checks; the TTL is how stale a check is allowed to look
	// to anyone reading the row, including a reconciler that has stopped
	// ticking entirely.
	DefaultTTL = 10 * time.Minute
)

// CadenceFor returns how soon a target in this state should be checked
// again. Unverifiable (no_verify_capability) gets the slowest cadence of
// all: no RPC this package issues will ever change that target's SyncState,
// so checking it hourly is purely to self-heal once Capabilities reports an
// upgraded plug (see loop.go) -- not because the target itself needs
// re-confirming.
func CadenceFor(state publishstatus.SyncState, reason publishstatus.UnknownReason) time.Duration {
	switch state {
	case publishstatus.InSync:
		return CadenceInSync
	case publishstatus.Drifted, publishstatus.Missing, publishstatus.Failed:
		return CadenceDriftedOrMissing
	case publishstatus.Unknown:
		if reason == publishstatus.ReasonNoVerifyCapability {
			return CadenceUnverifiable
		}
		return CadenceDriftedOrMissing
	default:
		// Pending, Applying, ReportedState: awaiting a first (or next)
		// confirmation, checked fastest of all.
		return CadenceAwaitingFirst
	}
}

// IsDue reports whether target's last observation is old enough that it
// should be checked again now. A target never yet observed is always due.
func IsDue(target store.PublishTarget, now time.Time) bool {
	if target.Observed.At.IsZero() {
		return true
	}
	return now.Sub(target.Observed.At) >= CadenceFor(target.SyncState, target.UnknownReason)
}
