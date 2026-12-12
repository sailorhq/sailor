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

// Package pgtest provides a Postgres database for tests.
//
// One container per package, with each test getting its own freshly-migrated
// DATABASE inside it. Per-database isolation rather than per-schema or
// per-transaction is what lets every test run with t.Parallel() and still
// see a world of its own — and, more importantly, it lets a test COMMIT.
// A rollback-per-test design cannot verify "an aborted transaction leaves no
// partial write", which is exactly the property the contract suite cares
// about most.
//
// Docker is not a hard requirement: SAILOR_TEST_PG_DSN points at any
// Postgres, and the container is only started when it is unset.
package pgtest

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/sailorhq/sailor/internal/store/pgstore"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"
)

// DSNEnv names an existing Postgres to use instead of starting a container.
const DSNEnv = "SAILOR_TEST_PG_DSN"

// SkipEnv disables these tests entirely, for an environment with neither.
const SkipEnv = "SAILOR_SKIP_PG_TESTS"

var (
	once      sync.Once
	adminDSN  string
	setupErr  error
	container testcontainers.Container
	dbCounter atomic64
)

// atomic64 is a tiny monotonic counter for unique database names.
type atomic64 struct {
	mu sync.Mutex
	n  int
}

func (a *atomic64) next() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.n++
	return a.n
}

// ensure resolves a usable Postgres exactly once per package run.
func ensure(ctx context.Context) (string, error) {
	once.Do(func() {
		if dsn := os.Getenv(DSNEnv); dsn != "" {
			adminDSN = dsn
			return
		}

		c, err := postgres.Run(ctx,
			"postgres:17-alpine",
			postgres.WithDatabase("sailor_test"),
			postgres.WithUsername("sailor"),
			postgres.WithPassword("sailor"),
			testcontainers.WithWaitStrategy(
				wait.ForLog("database system is ready to accept connections").
					WithOccurrence(2).
					WithStartupTimeout(60*time.Second)),
		)
		if err != nil {
			setupErr = err
			return
		}
		container = c

		dsn, err := c.ConnectionString(ctx, "sslmode=disable")
		if err != nil {
			setupErr = err
			return
		}
		adminDSN = dsn
	})
	return adminDSN, setupErr
}

// NewPool hands out an exclusive, freshly-migrated, empty database.
//
// Safe under t.Parallel(): every caller gets its own database, so there is no
// shared state at all — not even a shared schema.
//
// Skips rather than fails when no Postgres is reachable. A clean clone with
// no Docker is a legitimate state, and a suite that cannot run there is one
// people stop running.
func NewPool(t *testing.T) *pgxpool.Pool {
	t.Helper()

	if os.Getenv(SkipEnv) != "" {
		t.Skipf("%s is set; skipping Postgres-backed tests", SkipEnv)
	}

	ctx := context.Background()

	admin, err := ensure(ctx)
	if err != nil {
		t.Skipf("no Postgres available (%v).\n"+
			"  Set %s to an existing instance, or make Docker available for testcontainers,\n"+
			"  or set %s to skip these deliberately.", err, DSNEnv, SkipEnv)
	}

	adminPool, err := pgxpool.New(ctx, admin)
	if err != nil {
		t.Skipf("cannot connect to Postgres at %s: %v", redactDSN(admin), err)
	}
	defer adminPool.Close()

	if err := adminPool.Ping(ctx); err != nil {
		t.Skipf("Postgres at %s is not reachable: %v", redactDSN(admin), err)
	}

	dbName := fmt.Sprintf("sailor_t%d_%d", time.Now().UnixNano()%1e9, dbCounter.next())
	if _, err := adminPool.Exec(ctx, `CREATE DATABASE `+dbName); err != nil {
		t.Fatalf("creating test database: %v", err)
	}

	pool, err := pgxpool.New(ctx, swapDatabase(admin, dbName))
	if err != nil {
		t.Fatalf("connecting to test database: %v", err)
	}

	if err := pgstore.Migrate(ctx, pool); err != nil {
		pool.Close()
		t.Fatalf("migrating test database: %v", err)
	}

	t.Cleanup(func() {
		pool.Close()

		// Best-effort drop. A leaked database in a throwaway container costs
		// nothing, and failing cleanup would mask the test's own result.
		cleanupPool, err := pgxpool.New(context.Background(), admin)
		if err != nil {
			return
		}
		defer cleanupPool.Close()
		_, _ = cleanupPool.Exec(context.Background(), `DROP DATABASE IF EXISTS `+dbName)
	})

	return pool
}

// swapDatabase rewrites the database component of a DSN.
func swapDatabase(dsn, dbName string) string {
	// postgres://user:pass@host:port/dbname?params
	schemeEnd := strings.Index(dsn, "://")
	if schemeEnd < 0 {
		return dsn
	}
	rest := dsn[schemeEnd+3:]

	slash := strings.Index(rest, "/")
	if slash < 0 {
		return dsn + "/" + dbName
	}

	hostPart := rest[:slash]
	tail := rest[slash+1:]

	params := ""
	if q := strings.Index(tail, "?"); q >= 0 {
		params = tail[q:]
	}

	return dsn[:schemeEnd+3] + hostPart + "/" + dbName + params
}

// redactDSN strips credentials before a DSN reaches a test log.
func redactDSN(dsn string) string {
	at := strings.LastIndex(dsn, "@")
	schemeEnd := strings.Index(dsn, "://")
	if at < 0 || schemeEnd < 0 || at < schemeEnd {
		return dsn
	}
	return dsn[:schemeEnd+3] + "***@" + dsn[at+1:]
}
