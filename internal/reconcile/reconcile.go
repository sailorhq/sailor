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

// Package reconcile answers "is what Sailor published actually what's
// live?" by independently re-reading each publish target on its own
// schedule and comparing what it finds against what was intended.
//
// It never writes to a target. That is not a convention this package
// happens to follow -- it is structural, enforced three ways, none of them
// discipline:
//
//  1. Observer, the only plug-facing type this package holds, has no write
//     method at all. Deploy and Plan are not on it; a caller here cannot
//     reach a target even by mistake, because the Go type it is handed
//     simply does not expose a way to.
//  2. TestImportBan asserts `go list -deps` of this package never contains
//     internal/publish or internal/api -- the packages that CAN write.
//  3. In production, the database role this package connects as has no
//     grant on publish_intent or publish_dispatch at all (see
//     internal/store/pgstore/reconciler_role.sql) -- even a bug that somehow
//     constructed the wrong call would be refused by Postgres itself.
//
// The comparison core is publishstatus.Derive, already exhaustively tested
// on its own; this package's job is entirely the orchestration around it:
// deciding what is due, backing off an unreachable plug, and turning a
// transition into a drift event.
package reconcile

import (
	"context"
	"strings"
	"time"

	plugrpc "github.com/sailorhq/plug/sdk/proto"
	"github.com/sailorhq/sailor/internal/publishstatus"
	"github.com/sailorhq/sailor/internal/signal"
	"github.com/sailorhq/sailor/internal/store"
	"go.uber.org/zap"
)

// Observer is the read-only plug-facing surface this package is allowed to
// hold -- see the package doc's first enforcement point.
type Observer interface {
	Observe(ctx context.Context, plug string, req *plugrpc.ObserveRequest) (signal.ObserveResult, error)
	CapabilitiesOf(plug string) (signal.Capabilities, bool)
}

// Reconciler ticks over every publish target that is due, observes it
// through Observer, and persists what it found.
type Reconciler struct {
	Store    store.Store
	Observer Observer
	Breaker  *Breaker
	Log      *zap.Logger

	// TTL overrides DefaultTTL in tests; zero means DefaultTTL.
	TTL time.Duration
	// Now is injectable for tests; nil means time.Now.
	Now func() time.Time

	// OnTick, when set, is called once after every Tick completes --
	// regardless of its error. Deliberately a plain func, not a dependency
	// on internal/metrics: this package stays unaware of how, or whether,
	// its activity is observed. A caller wanting a tick counter sets
	// OnTick to increment one of its own.
	OnTick func()
}

func (r *Reconciler) ttl() time.Duration {
	if r.TTL > 0 {
		return r.TTL
	}
	return DefaultTTL
}

func (r *Reconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now().UTC()
}

// Tick processes every due target across every project exactly once. It
// does not sleep or loop itself -- see loop.go for what drives it on a
// schedule and under leader election.
func (r *Reconciler) Tick(ctx context.Context) error {
	if r.OnTick != nil {
		defer r.OnTick()
	}

	now := r.now()

	var projects []store.Project
	if err := r.Store.Begin(ctx, func(tx store.Tx) error {
		var err error
		projects, err = tx.ListProjects()
		return err
	}); err != nil {
		return err
	}

	for _, p := range projects {
		key := p.Key()

		var resources []string
		if err := r.Store.Begin(ctx, func(tx store.Tx) error {
			var err error
			resources, err = tx.ListResourceNames(key)
			return err
		}); err != nil {
			r.Log.Error("listing resources", zap.String("project", string(key)), zap.Error(err))
			continue
		}

		for _, resource := range resources {
			r.tickResource(ctx, key, resource, now)
		}
	}
	return nil
}

func (r *Reconciler) tickResource(ctx context.Context, key store.ProjectKey, resource string, now time.Time) {
	var targets []store.PublishTarget
	if err := r.Store.Begin(ctx, func(tx store.Tx) error {
		var err error
		targets, err = tx.ListPublishTargets(key, resource)
		return err
	}); err != nil {
		r.Log.Error("listing targets",
			zap.String("project", string(key)), zap.String("resource", resource), zap.Error(err))
		return
	}

	for _, target := range targets {
		if !IsDue(target, now) {
			continue
		}
		if r.Breaker.Open(target.Plug) {
			continue
		}
		r.observeAndRecord(ctx, key, resource, target, now)
	}
}

func (r *Reconciler) observeAndRecord(
	ctx context.Context, key store.ProjectKey, resource string, target store.PublishTarget, now time.Time,
) {
	caps, known := r.Observer.CapabilitiesOf(target.Plug)
	capability := caps.Capability()

	if !known {
		capability.Health = publishstatus.PlugHealthUnknown
	} else if !caps.SupportsObserve {
		// No RPC issued at all: Derive resolves this to
		// unknown(no_verify_capability) regardless of what Observed holds,
		// and CadenceFor already gives it the slowest (hourly) cadence --
		// see loop.go for the capability re-probe that is the only thing
		// that can ever move this target off this path. target.Observed is
		// carried forward UNCHANGED, not blanked out: there was no fresh
		// observation attempt, so there is nothing to overwrite it with.
		outcome := Evaluate(target, target.Observed, capability, r.ttl(), now)
		r.persist(ctx, key, outcome)
		return
	}

	ns, app, _ := strings.Cut(string(key), "_")
	result, err := r.Observer.Observe(ctx, target.Plug, &plugrpc.ObserveRequest{
		Ns: ns, App: app, ResourceKey: resource,
		Target: &plugrpc.TargetRef{Uri: target.TargetURI, Kind: target.Kind},
	})

	if err != nil || !result.Succeeded {
		// A transport failure, not a successful observation of a bad state
		// -- the breaker backs off, and the target's own SyncState reflects
		// "the plug is unreachable", not "the target is missing". Observed
		// is carried forward UNCHANGED: the last good observation's age is
		// exactly what lets the status API say "last confirmed in sync 6m
		// ago; cannot confirm now" instead of losing that fact the moment
		// the plug drops off.
		r.Breaker.RecordFailure(target.Plug)
		capability.Health = publishstatus.PlugUnreachable
		outcome := Evaluate(target, target.Observed, capability, r.ttl(), now)
		r.persist(ctx, key, outcome)
		return
	}

	r.Breaker.RecordSuccess(target.Plug)
	capability.Health = result.Health

	outcome := Evaluate(target, result.Observed, capability, r.ttl(), now)
	r.persist(ctx, key, outcome)
}

func (r *Reconciler) persist(ctx context.Context, key store.ProjectKey, outcome Outcome) {
	err := r.Store.Begin(ctx, func(tx store.Tx) error {
		if outcome.DriftEvent != nil {
			if err := tx.AppendDriftEvent(key, *outcome.DriftEvent); err != nil {
				return err
			}
		}
		return tx.UpsertPublishTarget(key, outcome.Target)
	})
	if err != nil {
		r.Log.Error("persisting reconciliation outcome",
			zap.String("project", string(key)), zap.String("target", outcome.Target.TargetURI), zap.Error(err))
	}
}
