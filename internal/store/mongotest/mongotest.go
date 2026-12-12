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

// Package mongotest provides a MongoDB replica set for tests, mirroring
// internal/store/pgtest's design exactly: one container per test package
// run, with each individual test getting its own freshly-migrated,
// uniquely-named database inside it, so tests can run under t.Parallel()
// with no shared state.
//
// Docker is not a hard requirement: SAILOR_TEST_MONGO_URI points at any
// already-running replica-set Mongo, and the container is only started when
// it is unset.
package mongotest

import (
	"context"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/sailorhq/sailor/internal/store/mongostore"
	"github.com/testcontainers/testcontainers-go/modules/mongodb"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

// DSNEnv names an existing replica-set Mongo to use instead of starting a
// container.
const DSNEnv = "SAILOR_TEST_MONGO_URI"

// SkipEnv disables these tests entirely, for an environment with neither.
const SkipEnv = "SAILOR_SKIP_MONGO_TESTS"

var (
	once     sync.Once
	adminURI string
	// directConnect is true only for a container we started ourselves. A
	// single-node replica set's own rs.initiate() advertises the member at
	// the CONTAINER's internal Docker IP, not localhost -- fine for another
	// container on the same network, unreachable from this host process.
	// Direct connection skips topology discovery/redirection and talks to
	// the one published address directly, which is correct and sufficient
	// for a single-member replica set (there is only one node to reach
	// anyway). A user-supplied SAILOR_TEST_MONGO_URI may be a real,
	// multi-node cluster, where forcing direct connection would be actively
	// wrong -- so this never applies to that path.
	directConnect bool
	setupErr      error
	dbCounter     atomic64
)

// atomic64 is a tiny monotonic counter for unique database names, matching
// pgtest's own.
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

// ensure resolves a usable replica-set Mongo exactly once per test binary
// run.
func ensure(ctx context.Context) (string, error) {
	once.Do(func() {
		if uri := envURI(); uri != "" {
			adminURI = uri
			return
		}

		c, err := mongodb.Run(ctx, "mongo:7", mongodb.WithReplicaSet("rs0"))
		if err != nil {
			setupErr = err
			return
		}
		// Deliberately no t.Cleanup here -- ensure runs once per package via
		// sync.Once with no *testing.T in scope. The container is torn down
		// when the test binary process exits; a leaked container in CI costs
		// nothing a leaked throwaway Postgres database didn't already cost
		// in pgtest, for the same reason: it is never anything but
		// disposable local/CI state.
		uri, err := c.ConnectionString(ctx)
		if err != nil {
			setupErr = err
			return
		}
		adminURI = uri
		directConnect = true
	})
	return adminURI, setupErr
}

// NewDatabase hands out an exclusive, freshly-migrated, empty logical
// database on a replica-set Mongo.
//
// Unlike pgtest's CREATE DATABASE, Mongo creates a database lazily on first
// write -- there is no separate "create" step, only a unique name and a
// Migrate call before handing it to the test.
//
// Skips rather than fails when no Mongo is reachable, same rationale as
// pgtest.NewPool: a clean clone with no Docker is a legitimate state.
func NewDatabase(t *testing.T) *mongo.Database {
	t.Helper()

	if envSkip() {
		t.Skipf("%s is set; skipping MongoDB-backed tests", SkipEnv)
	}

	ctx := context.Background()

	uri, err := ensure(ctx)
	if err != nil {
		t.Skipf("no MongoDB replica set available (%v).\n"+
			"  Set %s to an existing replica-set instance, or make Docker available for testcontainers,\n"+
			"  or set %s to skip these deliberately.", err, DSNEnv, SkipEnv)
	}

	clientOpts := mongostore.ClientOptions(uri)
	if directConnect {
		clientOpts = clientOpts.SetDirect(true)
	}
	client, err := mongo.Connect(clientOpts)
	if err != nil {
		t.Skipf("cannot connect to MongoDB at %s: %v", redactURI(uri), err)
	}

	pingCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := client.Ping(pingCtx, nil); err != nil {
		_ = client.Disconnect(ctx)
		t.Skipf("MongoDB at %s is not reachable: %v", redactURI(uri), err)
	}

	dbName := fmt.Sprintf("sailor_t%d_%d", time.Now().UnixNano()%1e9, dbCounter.next())
	db := client.Database(dbName)

	if err := mongostore.Migrate(ctx, db); err != nil {
		_ = client.Disconnect(ctx)
		t.Fatalf("migrating test database: %v", err)
	}

	t.Cleanup(func() {
		dropCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		// Best-effort: a leaked database in a throwaway container costs
		// nothing, and failing cleanup would mask the test's own result.
		_ = db.Drop(dropCtx)
		_ = client.Disconnect(context.Background())
	})

	return db
}

func envURI() string {
	return os.Getenv(DSNEnv)
}

func envSkip() bool {
	return os.Getenv(SkipEnv) != ""
}

// redactURI strips credentials before a URI reaches a test log.
func redactURI(uri string) string {
	// mongodb://user:pass@host/... -- find the last '@' before the host and
	// blank out everything between the scheme and it.
	const scheme = "mongodb://"
	if len(uri) < len(scheme) || uri[:len(scheme)] != scheme {
		return uri
	}
	rest := uri[len(scheme):]
	for i := 0; i < len(rest); i++ {
		if rest[i] == '@' {
			return scheme + "***@" + rest[i+1:]
		}
		if rest[i] == '/' {
			break
		}
	}
	return uri
}
