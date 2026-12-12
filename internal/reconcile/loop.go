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
	"context"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"
)

// LoopConfig paces the outer driving loop.
type LoopConfig struct {
	// TickInterval is how often the leader calls Reconciler.Tick.
	TickInterval time.Duration
	// LeaseRetryInterval is how often a non-leader retries acquiring
	// leadership, and how long the leader waits before retrying after a
	// lease-acquisition error.
	LeaseRetryInterval time.Duration
}

// DefaultLoopConfig is a reasonable default for a single production
// instance: frequent enough that a target never waits long behind a replica
// restart, cheap enough to run forever.
func DefaultLoopConfig() LoopConfig {
	return LoopConfig{TickInterval: 15 * time.Second, LeaseRetryInterval: 15 * time.Second}
}

// leaseHandle is the narrow surface Run needs from a held Lease.
type leaseHandle interface {
	StillHeld(ctx context.Context) bool
	Release(ctx context.Context)
}

// leaseAcquirer is the narrow surface Run needs to attempt leadership --
// narrow enough that a test can fake it without a real Postgres connection.
type leaseAcquirer interface {
	TryAcquire(ctx context.Context) (leaseHandle, bool, error)
}

type pgLeaseAcquirer struct{ pool *pgxpool.Pool }

func (p pgLeaseAcquirer) TryAcquire(ctx context.Context) (leaseHandle, bool, error) {
	lease, ok, err := TryAcquireLease(ctx, p.pool)
	if lease == nil {
		// Explicit nil interface, not a non-nil interface wrapping a nil
		// *Lease -- the two compare unequal, and callers checking "is there
		// a handle" would be fooled by the latter.
		return nil, ok, err
	}
	return lease, ok, err
}

// Run drives Reconciler.Tick forever under Postgres-advisory-lock leader
// election, until ctx is cancelled. Safe to run on every replica: at most
// one ever becomes leader and ticks at a time, and a dropped connection
// hands leadership to whichever replica next calls TryAcquireLease.
func Run(ctx context.Context, pool *pgxpool.Pool, r *Reconciler, cfg LoopConfig) {
	run(ctx, pgLeaseAcquirer{pool}, r, cfg)
}

func run(ctx context.Context, acquirer leaseAcquirer, r *Reconciler, cfg LoopConfig) {
	for ctx.Err() == nil {
		lease, ok, err := acquirer.TryAcquire(ctx)
		if err != nil {
			r.Log.Error("acquiring reconciler leadership", zap.Error(err))
			if !sleepOrDone(ctx, cfg.LeaseRetryInterval) {
				return
			}
			continue
		}
		if !ok {
			// Someone else is leader -- the normal steady state for every
			// non-leader replica, not a failure worth logging every retry.
			if !sleepOrDone(ctx, cfg.LeaseRetryInterval) {
				return
			}
			continue
		}

		r.Log.Info("acquired reconciler leadership")
		runAsLeader(ctx, lease, r, cfg)
		lease.Release(ctx)
	}
}

func runAsLeader(ctx context.Context, lease leaseHandle, r *Reconciler, cfg LoopConfig) {
	for {
		// Re-verified before every tick: a dropped connection silently
		// releases the advisory lock at the server, so losing it here means
		// stopping immediately, not on whatever the next scheduled check
		// would have been.
		if !lease.StillHeld(ctx) {
			r.Log.Warn("lost reconciler leadership")
			return
		}
		if err := r.Tick(ctx); err != nil {
			r.Log.Error("reconciler tick failed", zap.Error(err))
		}
		if !sleepOrDone(ctx, cfg.TickInterval) {
			return
		}
	}
}

// sleepOrDone waits for d or ctx cancellation, reporting which happened.
func sleepOrDone(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
