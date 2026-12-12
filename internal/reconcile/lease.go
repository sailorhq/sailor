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

	"github.com/jackc/pgx/v5/pgxpool"
)

// Advisory lock key, split into class and object ids per convention (both
// fit in an int32). 0x5A11 reads as "SAIL".
const (
	advisoryLockClass  = 0x5A11
	advisoryLockObject = 0x0001
)

// Lease is leadership, held as long as its underlying connection lives.
//
// Advisory locks are SESSION-scoped in Postgres: the lock belongs to the
// connection that took it, not to any query or transaction. A pooled
// connection that gets handed back and reused by another goroutine would
// silently transfer leadership with it, so Lease holds one *pgxpool.Conn
// acquired out of the pool and never returns it to circulation until
// Release.
type Lease struct {
	conn *pgxpool.Conn
}

// TryAcquireLease attempts to become leader. ok=false (with a nil error)
// means another instance already holds it -- the normal steady state for
// every non-leader replica, not a failure.
func TryAcquireLease(ctx context.Context, pool *pgxpool.Pool) (*Lease, bool, error) {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return nil, false, err
	}

	var acquired bool
	err = conn.QueryRow(ctx, "SELECT pg_try_advisory_lock($1, $2)", advisoryLockClass, advisoryLockObject).
		Scan(&acquired)
	if err != nil {
		conn.Release()
		return nil, false, err
	}
	if !acquired {
		conn.Release()
		return nil, false, nil
	}
	return &Lease{conn: conn}, true, nil
}

// StillHeld re-verifies the lease's connection is alive, and must be called
// before every tick: a dropped connection silently releases the advisory
// lock at the server, so losing the connection means losing leadership
// immediately, whether or not anything has noticed yet.
func (l *Lease) StillHeld(ctx context.Context) bool {
	var one int
	return l.conn.QueryRow(ctx, "SELECT 1").Scan(&one) == nil
}

// Release gives up leadership explicitly. A crash releases it anyway --
// the lock dies with the connection -- so this is purely for a clean
// shutdown to hand leadership to another replica promptly instead of
// waiting for this process's connection to be torn down.
func (l *Lease) Release(ctx context.Context) {
	_, _ = l.conn.Exec(ctx, "SELECT pg_advisory_unlock($1, $2)", advisoryLockClass, advisoryLockObject)
	l.conn.Release()
}
