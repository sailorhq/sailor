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

// Package deploy holds Sailor's version algebra: what it means to activate a
// version, when that is a rollback, and when it is refused.
//
// The rules here are not obvious and were reverse-engineered from v0's
// behaviour rather than invented, because every one of them is observable
// through the API and relied on by the console. The three that cost the most
// to get wrong:
//
//   - A rollback is decided against the ACTIVE version, never the highest.
//     Activating version 3 while 2 is live and 4 exists is a forward
//     promotion, not a rollback.
//   - A rollback APPENDS a new version rather than rewinding in place, and
//     that version is numbered from the HIGHEST existing version while its
//     RollbackFrom label names the ACTIVE one. Those two differ whenever
//     newer unreleased versions exist, and numbering from the active version
//     would collide with them.
//   - Rolling back twice to the same target is refused, but only when the
//     ACTIVE release is itself a rollback to exactly that target. Any
//     intervening activation makes the target requestable again.
//
// Everything in this package operates inside a caller-supplied transaction,
// so an activation composes atomically with whatever validation the caller
// runs around it — a Gatekeeper rejection after the fact leaves nothing
// behind.
package deploy

import (
	"fmt"

	"github.com/sailorhq/sailor/internal/contract"
	"github.com/sailorhq/sailor/internal/store"
)

// Decision is what an activation request resolved to.
type Decision int

const (
	// Forward moves the active pointer and appends nothing. Covers promoting
	// a newer version, promoting an unreleased middle version, and
	// re-activating the version that is already live.
	Forward Decision = iota

	// Rollback appends a new version mirroring the target's content and
	// activates that.
	Rollback
)

// String makes failures readable.
func (d Decision) String() string {
	switch d {
	case Forward:
		return "forward"
	case Rollback:
		return "rollback"
	}
	return fmt.Sprintf("decision(%d)", int(d))
}

// NoOpRollbackError is returned when the active release is already a rollback
// to the requested target. The handler answers HTTP 409 and surfaces Error()
// verbatim.
//
// It is a distinct type rather than a sentinel because the caller needs the
// target version to format the response, and because answering 409 for this
// and 400 for everything else is the difference between the console showing
// "nothing to do" and showing a failure.
type NoOpRollbackError struct {
	Target uint32
}

func (e *NoOpRollbackError) Error() string {
	return fmt.Sprintf(contract.MsgRollbackNoOpFmt, fmt.Sprint(e.Target))
}

// Result describes what an activation did.
type Result struct {
	Decision Decision
	// ActiveVersion is the version live after the call. For a rollback this
	// is the appended version, not the requested target.
	ActiveVersion uint32
	// AppendedVersion is non-zero only for a rollback.
	AppendedVersion uint32
	IsRollback      bool
	// RollbackFrom is the version that was live before the call.
	RollbackFrom uint32
	// RollbackTo is the version whose content was restored.
	RollbackTo uint32
}

// Activate publishes a version, resolving forward-vs-rollback and refusing a
// repeated rollback.
//
// It must be called inside a transaction. On any error it has written
// nothing — the caller's transaction is still free to commit other work or
// abort entirely.
func Activate(
	tx store.Tx, key store.ProjectKey, resource string, target uint32, by string,
) (Result, error) {
	if target == 0 {
		// 0 is the "nothing is active" sentinel, so it can never be a target.
		// Letting it through would silently unpublish a resource.
		return Result{}, fmt.Errorf("%w: version 0 is not a deployable version",
			store.ErrNotFound)
	}

	// Existence is checked first so an unknown version is rejected before any
	// decision is made about it.
	if _, err := tx.GetRelease(key, resource, target); err != nil {
		return Result{}, err
	}

	active, err := tx.ActiveVersion(key, resource)
	if err != nil {
		return Result{}, err
	}

	// Rollback is decided against the ACTIVE version. Nothing live means
	// nothing to roll back from, and re-activating the live version is an
	// idempotent forward activation rather than a conflict.
	if active == 0 || target >= active {
		return activateForward(tx, key, resource, target, by)
	}

	return activateRollback(tx, key, resource, target, active, by)
}

func activateForward(
	tx store.Tx, key store.ProjectKey, resource string, target uint32, by string,
) (Result, error) {
	if err := tx.SetActiveVersion(key, resource, target); err != nil {
		return Result{}, err
	}
	if err := tx.AppendDeploymentHistory(key, resource, store.DeploymentHistoryEntry{
		Version:    target,
		DeployedBy: by,
	}); err != nil {
		return Result{}, err
	}
	return Result{Decision: Forward, ActiveVersion: target}, nil
}

func activateRollback(
	tx store.Tx, key store.ProjectKey, resource string, target, active uint32, by string,
) (Result, error) {
	// Refuse a repeated rollback. The test is specifically "the ACTIVE
	// release is a rollback to THIS target" — not merely "the active release
	// is a rollback" — so any intervening activation makes the target
	// requestable again.
	activeRelease, err := tx.GetRelease(key, resource, active)
	if err != nil {
		return Result{}, err
	}
	if activeRelease.IsRollback && activeRelease.RollbackTo == target {
		return Result{}, &NoOpRollbackError{Target: target}
	}

	targetRelease, err := tx.GetRelease(key, resource, target)
	if err != nil {
		return Result{}, err
	}

	// Numbered from the HIGHEST existing version, not the active one: with
	// newer unreleased versions around, active+1 would collide with a version
	// that already exists.
	latest, err := tx.LatestVersion(key, resource)
	if err != nil {
		return Result{}, err
	}

	appended, err := tx.CreateRelease(key, resource, latest, store.Release{
		Description: fmt.Sprintf("Rollback from ver. %d to ver. %d", active, target),
		Content:     targetRelease.Content,
		IsRollback:  true,
		// RollbackFrom labels the version that WAS live, which is not
		// necessarily the version the new number was derived from.
		RollbackFrom: active,
		RollbackTo:   target,
		CreatedBy:    by,
	})
	if err != nil {
		return Result{}, err
	}

	if err := tx.SetActiveVersion(key, resource, appended.Version); err != nil {
		return Result{}, err
	}
	if err := tx.AppendDeploymentHistory(key, resource, store.DeploymentHistoryEntry{
		Version:      appended.Version,
		DeployedBy:   by,
		IsRollback:   true,
		RollbackFrom: active,
		RollbackTo:   target,
	}); err != nil {
		return Result{}, err
	}

	return Result{
		Decision:        Rollback,
		ActiveVersion:   appended.Version,
		AppendedVersion: appended.Version,
		IsRollback:      true,
		RollbackFrom:    active,
		RollbackTo:      target,
	}, nil
}
