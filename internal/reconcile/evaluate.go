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

// Outcome is what evaluating one fresh observation against a target
// produced: the row to persist, and -- only on a genuine transition -- a
// drift event to append.
type Outcome struct {
	Target     store.PublishTarget
	DriftEvent *store.DriftEvent
}

// Evaluate is the comparison core: pure, no I/O, the thing a table-driven
// test can cover exhaustively without a database, a plug or a clock anyone
// has to fake beyond the `now` argument. publishstatus.Derive is the actual
// comparison -- this package does not reimplement it, only decides what
// ELSE a transition into a bad state implies: a drift event.
//
// An event is written only on a TRANSITION into Drifted or Missing, never on
// every tick that still finds the same bad state -- an event means "this
// started happening", not a repeating heartbeat of an already-known
// condition. Moving from one bad state to a DIFFERENT bad one (Drifted ->
// Missing, say: the wrong content got deleted) is still a transition and
// still gets its own event, because it is a different fact than the one
// already recorded.
func Evaluate(
	target store.PublishTarget, observed publishstatus.Observed,
	capability publishstatus.Capability, ttl time.Duration, now time.Time,
) Outcome {
	verdict := publishstatus.Derive(target.Desired, target.Reported, observed, capability, ttl, now)

	updated := target
	updated.Observed = observed
	updated.SyncState = verdict.State
	updated.UnknownReason = verdict.Reason

	return Outcome{Target: updated, DriftEvent: driftEventFor(target, verdict, observed, now)}
}

func driftEventFor(
	target store.PublishTarget, verdict publishstatus.Verdict, observed publishstatus.Observed, now time.Time,
) *store.DriftEvent {
	var kind store.DriftKind
	switch verdict.State {
	case publishstatus.Drifted:
		kind = store.DriftKindDrifted
	case publishstatus.Missing:
		kind = store.DriftKindMissing
	default:
		return nil
	}

	if target.SyncState == verdict.State {
		// Already recorded as exactly this -- not a new finding.
		return nil
	}

	detail := verdict.Detail
	if detail == "" && observed.Owner != "" {
		// The field manager/owner is what tells "a human ran kubectl edit"
		// apart from "another controller is fighting us" -- worth keeping
		// even when Derive itself had nothing else to say.
		detail = "owner: " + observed.Owner
	}

	return &store.DriftEvent{
		Resource:   target.Resource,
		TargetURI:  target.TargetURI,
		Kind:       kind,
		Detail:     detail,
		DetectedAt: now,
	}
}
