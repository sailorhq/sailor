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

// Package storetest is the behavioural contract every store.Store must
// satisfy, expressed once and run against every implementation.
//
// It is what licenses the fast in-memory store to stand in for Postgres in
// the rest of the suite. v0's handler tests deliberately used a real bbolt
// file, with a comment explaining that "the correctness being tested is
// precisely how these handlers read/write that storage". That instinct is
// right, and this suite is how it survives the move: the fake is only
// trustworthy because it passes, assertion for assertion, the same contract
// the production store passes.
package storetest

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/sailorhq/sailor/internal/publishstatus"
	"github.com/sailorhq/sailor/internal/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Factory returns a fresh, empty Store. Cleanup is registered on t.
type Factory func(t *testing.T) store.Store

// Run executes the full contract against one implementation.
func Run(t *testing.T, name string, newStore Factory) {
	t.Run(name, func(t *testing.T) {
		t.Run("Projects", func(t *testing.T) { testProjects(t, newStore) })
		t.Run("Resources", func(t *testing.T) { testResources(t, newStore) })
		t.Run("Releases", func(t *testing.T) { testReleases(t, newStore) })
		t.Run("ActiveVersion", func(t *testing.T) { testActiveVersion(t, newStore) })
		t.Run("History", func(t *testing.T) { testHistory(t, newStore) })
		t.Run("GatekeeperHistory", func(t *testing.T) { testGatekeeperHistory(t, newStore) })
		t.Run("Users", func(t *testing.T) { testUsers(t, newStore) })
		t.Run("Settings", func(t *testing.T) { testSettings(t, newStore) })
		t.Run("Audit", func(t *testing.T) { testAudit(t, newStore) })
		t.Run("AppTokens", func(t *testing.T) { testAppTokens(t, newStore) })
		t.Run("Atomicity", func(t *testing.T) { testAtomicity(t, newStore) })
		t.Run("Publishing", func(t *testing.T) { testPublishing(t, newStore) })
		t.Run("ConsumerSightings", func(t *testing.T) { testConsumerSightings(t, newStore) })
	})
}

// --- helpers ---

const (
	ns   = "payments"
	app  = "checkout"
	res  = "config"
	user = "capture@sailor.local"
)

func key() store.ProjectKey { return store.NewProjectKey(ns, app) }

func seed(t *testing.T, s store.Store) {
	t.Helper()
	require.NoError(t, s.Begin(context.Background(), func(tx store.Tx) error {
		if err := tx.CreateProject(store.Project{Ns: ns, App: app}); err != nil {
			return err
		}
		return tx.CreateResource(key(), store.Resource{Name: res, Lang: "json"})
	}))
}

// release appends a version, failing the test on error.
func release(t *testing.T, s store.Store, expectedLatest uint32, content, desc string) store.Release {
	t.Helper()
	return releaseFrom(t, s, expectedLatest, store.Release{
		Description: desc,
		Content:     []byte(content),
		CreatedBy:   user,
	})
}

func releaseFrom(t *testing.T, s store.Store, expectedLatest uint32, r store.Release) store.Release {
	t.Helper()
	var out store.Release
	require.NoError(t, s.Begin(context.Background(), func(tx store.Tx) error {
		var err error
		out, err = tx.CreateRelease(key(), res, expectedLatest, r)
		return err
	}))
	return out
}

func read[T any](t *testing.T, s store.Store, fn func(store.Tx) (T, error)) T {
	t.Helper()
	var out T
	require.NoError(t, s.Begin(context.Background(), func(tx store.Tx) error {
		var err error
		out, err = fn(tx)
		return err
	}))
	return out
}

// --- projects ---

func testProjects(t *testing.T, newStore Factory) {
	s := newStore(t)
	ctx := context.Background()

	t.Run("create then get", func(t *testing.T) {
		require.NoError(t, s.Begin(ctx, func(tx store.Tx) error {
			return tx.CreateProject(store.Project{Ns: ns, App: app})
		}))

		got := read(t, s, func(tx store.Tx) (store.Project, error) { return tx.GetProject(key()) })
		assert.Equal(t, ns, got.Ns)
		assert.Equal(t, app, got.App)
	})

	t.Run("duplicate is rejected", func(t *testing.T) {
		err := s.Begin(ctx, func(tx store.Tx) error {
			return tx.CreateProject(store.Project{Ns: ns, App: app})
		})
		assert.ErrorIs(t, err, store.ErrAlreadyExists)
	})

	t.Run("missing project is ErrNotFound", func(t *testing.T) {
		err := s.Begin(ctx, func(tx store.Tx) error {
			_, err := tx.GetProject(store.NewProjectKey("nope", "nope"))
			return err
		})
		assert.ErrorIs(t, err, store.ErrNotFound)
	})
}

// --- resources ---

func testResources(t *testing.T, newStore Factory) {
	s := newStore(t)
	seed(t, s)
	ctx := context.Background()

	t.Run("get returns what was created", func(t *testing.T) {
		got := read(t, s, func(tx store.Tx) (store.Resource, error) { return tx.GetResource(key(), res) })
		assert.Equal(t, res, got.Name)
		assert.Equal(t, "json", got.Lang)
		assert.False(t, got.Encrypted)
	})

	t.Run("duplicate is rejected", func(t *testing.T) {
		err := s.Begin(ctx, func(tx store.Tx) error {
			return tx.CreateResource(key(), store.Resource{Name: res})
		})
		assert.ErrorIs(t, err, store.ErrAlreadyExists)
	})

	// Encrypted decides whether content is envelope-encrypted and whether the
	// k8s plug shapes the target as a Secret. Flipping it on a resource that
	// already has releases would reinterpret existing stored bytes, so v0
	// offers no endpoint to change it and the store refuses outright.
	t.Run("encrypted is immutable after creation", func(t *testing.T) {
		err := s.Begin(ctx, func(tx store.Tx) error {
			return tx.PutResource(key(), store.Resource{Name: res, Lang: "json", Encrypted: true})
		})
		require.Error(t, err, "flipping Encrypted would reinterpret every existing release")
	})

	t.Run("put updates the gatekeeper script", func(t *testing.T) {
		require.NoError(t, s.Begin(ctx, func(tx store.Tx) error {
			return tx.PutResource(key(), store.Resource{
				Name: res, Lang: "json", GatekeeperScript: "required.on('a', rs.a);",
			})
		}))
		got := read(t, s, func(tx store.Tx) (store.Resource, error) { return tx.GetResource(key(), res) })
		assert.Equal(t, "required.on('a', rs.a);", got.GatekeeperScript)
	})

	t.Run("list names", func(t *testing.T) {
		require.NoError(t, s.Begin(ctx, func(tx store.Tx) error {
			return tx.CreateResource(key(), store.Resource{Name: "notes.txt", Lang: "text"})
		}))
		names := read(t, s, func(tx store.Tx) ([]string, error) { return tx.ListResourceNames(key()) })
		assert.ElementsMatch(t, []string{res, "notes.txt"}, names)
	})

	t.Run("resource in an unknown project is ErrNotFound", func(t *testing.T) {
		err := s.Begin(ctx, func(tx store.Tx) error {
			_, err := tx.GetResource(store.NewProjectKey("nope", "nope"), res)
			return err
		})
		assert.ErrorIs(t, err, store.ErrNotFound)
	})

	// SettingRaw has nowhere else to live: Signals (per-plug signal
	// suppression) isn't modelled as its own column, and defaulting it to ""
	// would hand back invalid JSON to a caller that always expects an object.
	t.Run("setting raw defaults to an empty object", func(t *testing.T) {
		require.NoError(t, s.Begin(ctx, func(tx store.Tx) error {
			return tx.CreateResource(key(), store.Resource{Name: "defaultsetting", Lang: "json"})
		}))
		got := read(t, s, func(tx store.Tx) (store.Resource, error) {
			return tx.GetResource(key(), "defaultsetting")
		})
		assert.Equal(t, "{}", got.SettingRaw,
			"an unset setting block must still decode as an object")
	})

	t.Run("setting raw round-trips through create and put", func(t *testing.T) {
		require.NoError(t, s.Begin(ctx, func(tx store.Tx) error {
			return tx.CreateResource(key(), store.Resource{
				Name: "withsetting", Lang: "json",
				SettingRaw: `{"lang":"json","signals":{"k8s":{"deploy":true}}}`,
			})
		}))
		got := read(t, s, func(tx store.Tx) (store.Resource, error) {
			return tx.GetResource(key(), "withsetting")
		})
		assert.JSONEq(t, `{"lang":"json","signals":{"k8s":{"deploy":true}}}`, got.SettingRaw)

		require.NoError(t, s.Begin(ctx, func(tx store.Tx) error {
			got.SettingRaw = `{"lang":"json","signals":{}}`
			return tx.PutResource(key(), got)
		}))
		updated := read(t, s, func(tx store.Tx) (store.Resource, error) {
			return tx.GetResource(key(), "withsetting")
		})
		assert.JSONEq(t, `{"lang":"json","signals":{}}`, updated.SettingRaw,
			"PutResource must carry SettingRaw through exactly as the gatekeeper script does")
	})
}

// --- releases ---

func testReleases(t *testing.T, newStore Factory) {
	t.Run("versions are sequential from one", func(t *testing.T) {
		s := newStore(t)
		seed(t, s)

		assert.Equal(t, uint32(1), release(t, s, 0, `{"n":1}`, "v1").Version)
		assert.Equal(t, uint32(2), release(t, s, 1, `{"n":2}`, "v2").Version)
		assert.Equal(t, uint32(3), release(t, s, 2, `{"n":3}`, "v3").Version)
	})

	t.Run("latest version is zero before any release", func(t *testing.T) {
		s := newStore(t)
		seed(t, s)

		got := read(t, s, func(tx store.Tx) (uint32, error) { return tx.LatestVersion(key(), res) })
		assert.Equal(t, uint32(0), got,
			"v0's buildResource returns Version 0 for a resource that was never deployed")
	})

	// The optimistic-concurrency check behind the wire's local_version. v0
	// reported a conflict as a generic 500; the store surfaces a typed error
	// so the caller can choose.
	t.Run("stale expectedLatest is a version conflict", func(t *testing.T) {
		s := newStore(t)
		seed(t, s)
		release(t, s, 0, `{"n":1}`, "v1")
		release(t, s, 1, `{"n":2}`, "v2")

		err := s.Begin(context.Background(), func(tx store.Tx) error {
			_, err := tx.CreateRelease(key(), res, 1, store.Release{
				Description: "stale", Content: []byte(`{"n":"x"}`), CreatedBy: user,
			})
			return err
		})
		assert.ErrorIs(t, err, store.ErrVersionConflict)
	})

	t.Run("a conflicted release creates nothing", func(t *testing.T) {
		s := newStore(t)
		seed(t, s)
		release(t, s, 0, `{"n":1}`, "v1")

		_ = s.Begin(context.Background(), func(tx store.Tx) error {
			_, err := tx.CreateRelease(key(), res, 99, store.Release{
				Description: "stale", Content: []byte(`{"n":"x"}`), CreatedBy: user,
			})
			return err
		})

		latest := read(t, s, func(tx store.Tx) (uint32, error) { return tx.LatestVersion(key(), res) })
		assert.Equal(t, uint32(1), latest, "a rejected release must not advance the version")
	})

	// The heart of decision 8: content is stored whole, so reading a version
	// is a lookup rather than a replay of every patch before it.
	t.Run("content is materialised not reconstructed", func(t *testing.T) {
		s := newStore(t)
		seed(t, s)

		want := []string{`{"n":1}`, `{"n":2}`, `{"n":3}`, `{"n":4}`, `{"n":5}`}
		for i, c := range want {
			release(t, s, uint32(i), c, fmt.Sprintf("v%d", i+1))
		}

		for i, c := range want {
			v := uint32(i + 1)
			got := read(t, s, func(tx store.Tx) (store.Release, error) {
				return tx.GetRelease(key(), res, v)
			})
			assert.Equal(t, c, string(got.Content),
				"version %d must return its own full content", v)
			assert.Equal(t, store.Digest([]byte(c)), got.ContentDigest,
				"the store computes the digest on write")
		}
	})

	t.Run("diff is computed and reproduces content", func(t *testing.T) {
		s := newStore(t)
		seed(t, s)
		release(t, s, 0, `{"n":1}`, "v1")
		r2 := release(t, s, 1, `{"n":2}`, "v2")

		require.NotEmpty(t, r2.Diff, "the store computes a diff for display")
		assert.NoError(t, store.VerifyDiff([]byte(`{"n":1}`), []byte(`{"n":2}`), r2.Diff),
			"the stored diff must reproduce this version's content from the previous one")
	})

	t.Run("first release diffs against empty", func(t *testing.T) {
		s := newStore(t)
		seed(t, s)
		r1 := release(t, s, 0, `{"n":1}`, "v1")
		assert.NoError(t, store.VerifyDiff(nil, []byte(`{"n":1}`), r1.Diff))
	})

	// A row imported from v0 holds content that was REBUILT by replaying
	// diff-match-patch patches, not content any writer ever handed to Sailor.
	// Nothing independently witnesses those bytes. The marker is what lets the
	// console say "reconstructed on import, not independently verified"
	// instead of presenting it with the same confidence as a normal write —
	// so the store has to carry it through unchanged rather than normalise it
	// away.
	t.Run("content source round-trips", func(t *testing.T) {
		s := newStore(t)
		seed(t, s)

		imported := releaseFrom(t, s, 0, store.Release{
			Description:   "imported",
			Content:       []byte(`{"n":1}`),
			CreatedBy:     user,
			ContentSource: store.ContentImportedFromDiff,
		})
		assert.Equal(t, store.ContentImportedFromDiff, imported.ContentSource,
			"CreateRelease must return the source it was given")

		got := read(t, s, func(tx store.Tx) (store.Release, error) {
			return tx.GetRelease(key(), res, imported.Version)
		})
		assert.Equal(t, store.ContentImportedFromDiff, got.ContentSource,
			"a reconstructed version must still read back as reconstructed; "+
				"losing the marker is how an unverified row starts looking trustworthy")

		listed := read(t, s, func(tx store.Tx) ([]store.Release, error) {
			return tx.ListReleases(key(), res)
		})
		require.Len(t, listed, 1)
		assert.Equal(t, store.ContentImportedFromDiff, listed[0].ContentSource,
			"the marker must survive the list path too, which is what the console reads")
	})

	// The zero value has to mean something, and "materialised" is the only
	// honest reading: every v1 write path hands the store the full bytes. Only
	// sailimport sets anything else, and it sets it explicitly.
	t.Run("an unset content source is materialised", func(t *testing.T) {
		s := newStore(t)
		seed(t, s)
		r := release(t, s, 0, `{"n":1}`, "v1")
		assert.Equal(t, store.ContentMaterialized, r.ContentSource,
			"an ordinary write is materialised, not unspecified")
	})

	// GetDeploymentHandler walks v0's cursor backwards and the console renders
	// the array positionally, so the ordering is a wire contract.
	t.Run("list is highest version first", func(t *testing.T) {
		s := newStore(t)
		seed(t, s)
		for i := 0; i < 4; i++ {
			release(t, s, uint32(i), fmt.Sprintf(`{"n":%d}`, i+1), fmt.Sprintf("v%d", i+1))
		}

		got := read(t, s, func(tx store.Tx) ([]store.Release, error) {
			return tx.ListReleases(key(), res)
		})
		require.Len(t, got, 4)
		for i, want := range []uint32{4, 3, 2, 1} {
			assert.Equal(t, want, got[i].Version, "position %d", i)
		}
	})

	t.Run("rollback bookkeeping round-trips", func(t *testing.T) {
		s := newStore(t)
		seed(t, s)
		release(t, s, 0, `{"n":1}`, "v1")
		release(t, s, 1, `{"n":2}`, "v2")

		var appended store.Release
		require.NoError(t, s.Begin(context.Background(), func(tx store.Tx) error {
			var err error
			appended, err = tx.CreateRelease(key(), res, 2, store.Release{
				Description:  "Rollback from ver. 2 to ver. 1",
				Content:      []byte(`{"n":1}`),
				IsRollback:   true,
				RollbackFrom: 2,
				RollbackTo:   1,
				CreatedBy:    user,
			})
			return err
		}))

		assert.Equal(t, uint32(3), appended.Version,
			"a rollback APPENDS highest+1 rather than resetting state in place")

		got := read(t, s, func(tx store.Tx) (store.Release, error) {
			return tx.GetRelease(key(), res, 3)
		})
		assert.True(t, got.IsRollback)
		assert.Equal(t, uint32(2), got.RollbackFrom)
		assert.Equal(t, uint32(1), got.RollbackTo)
		assert.Equal(t, `{"n":1}`, string(got.Content), "its content mirrors the target version")
	})

	t.Run("unknown version is ErrNotFound", func(t *testing.T) {
		s := newStore(t)
		seed(t, s)
		err := s.Begin(context.Background(), func(tx store.Tx) error {
			_, err := tx.GetRelease(key(), res, 999)
			return err
		})
		assert.ErrorIs(t, err, store.ErrNotFound)
	})
}

// --- active pointer ---

func testActiveVersion(t *testing.T, newStore Factory) {
	s := newStore(t)
	seed(t, s)
	for i := 0; i < 3; i++ {
		release(t, s, uint32(i), fmt.Sprintf(`{"n":%d}`, i+1), fmt.Sprintf("v%d", i+1))
	}

	t.Run("zero before any activation", func(t *testing.T) {
		got := read(t, s, func(tx store.Tx) (uint32, error) { return tx.ActiveVersion(key(), res) })
		assert.Equal(t, uint32(0), got,
			"creating versions does not publish them; v0 keeps these strictly separate")
	})

	t.Run("set then read", func(t *testing.T) {
		require.NoError(t, s.Begin(context.Background(), func(tx store.Tx) error {
			return tx.SetActiveVersion(key(), res, 2)
		}))
		got := read(t, s, func(tx store.Tx) (uint32, error) { return tx.ActiveVersion(key(), res) })
		assert.Equal(t, uint32(2), got)
	})

	t.Run("activation does not create a version", func(t *testing.T) {
		latest := read(t, s, func(tx store.Tx) (uint32, error) { return tx.LatestVersion(key(), res) })
		assert.Equal(t, uint32(3), latest,
			"a forward deploy moves the pointer only -- it never appends")
	})

	t.Run("cannot activate a version that does not exist", func(t *testing.T) {
		err := s.Begin(context.Background(), func(tx store.Tx) error {
			return tx.SetActiveVersion(key(), res, 999)
		})
		assert.ErrorIs(t, err, store.ErrNotFound)

		got := read(t, s, func(tx store.Tx) (uint32, error) { return tx.ActiveVersion(key(), res) })
		assert.Equal(t, uint32(2), got, "a failed activation must not move the pointer")
	})
}

// --- history ---

func testHistory(t *testing.T, newStore Factory) {
	s := newStore(t)
	seed(t, s)
	release(t, s, 0, `{"n":1}`, "v1")

	ctx := context.Background()
	at := time.Date(2026, 10, 22, 12, 0, 0, 0, time.UTC)

	t.Run("append then list", func(t *testing.T) {
		require.NoError(t, s.Begin(ctx, func(tx store.Tx) error {
			return tx.AppendDeploymentHistory(key(), res, store.DeploymentHistoryEntry{
				Version: 1, DeployedBy: user, DeployedAt: at,
			})
		}))
		got := read(t, s, func(tx store.Tx) ([]store.DeploymentHistoryEntry, error) {
			return tx.ListDeploymentHistory(key(), res, 1)
		})
		require.Len(t, got, 1)
		assert.Equal(t, user, got[0].DeployedBy)
	})

	t.Run("repeated activations accumulate oldest first", func(t *testing.T) {
		require.NoError(t, s.Begin(ctx, func(tx store.Tx) error {
			return tx.AppendDeploymentHistory(key(), res, store.DeploymentHistoryEntry{
				Version: 1, DeployedBy: "second@sailor.local", DeployedAt: at.Add(time.Hour),
			})
		}))
		got := read(t, s, func(tx store.Tx) ([]store.DeploymentHistoryEntry, error) {
			return tx.ListDeploymentHistory(key(), res, 1)
		})
		require.Len(t, got, 2, "a version can be activated more than once")
		assert.Equal(t, user, got[0].DeployedBy, "oldest first")
		assert.Equal(t, "second@sailor.local", got[1].DeployedBy)
	})

	// BREAK-002. v0 named the bucket fmt.Sprintf("ver.%s_history", version),
	// keyed by version ALONE, so two resources that both reached version 1
	// shared one bucket and overwrote each other's history.
	t.Run("history is scoped by resource not version alone", func(t *testing.T) {
		require.NoError(t, s.Begin(ctx, func(tx store.Tx) error {
			if err := tx.CreateResource(key(), store.Resource{Name: "other", Lang: "json"}); err != nil {
				return err
			}
			_, err := tx.CreateRelease(key(), "other", 0, store.Release{
				Description: "v1", Content: []byte(`{"o":1}`), CreatedBy: user,
			})
			return err
		}))
		require.NoError(t, s.Begin(ctx, func(tx store.Tx) error {
			return tx.AppendDeploymentHistory(key(), "other", store.DeploymentHistoryEntry{
				Version: 1, DeployedBy: "other@sailor.local", DeployedAt: at,
			})
		}))

		mine := read(t, s, func(tx store.Tx) ([]store.DeploymentHistoryEntry, error) {
			return tx.ListDeploymentHistory(key(), res, 1)
		})
		theirs := read(t, s, func(tx store.Tx) ([]store.DeploymentHistoryEntry, error) {
			return tx.ListDeploymentHistory(key(), "other", 1)
		})

		assert.Len(t, mine, 2, "another resource reaching version 1 must not touch this history")
		require.Len(t, theirs, 1)
		assert.Equal(t, "other@sailor.local", theirs[0].DeployedBy)
	})

	t.Run("no history is an empty slice not an error", func(t *testing.T) {
		got := read(t, s, func(tx store.Tx) ([]store.DeploymentHistoryEntry, error) {
			return tx.ListDeploymentHistory(key(), res, 999)
		})
		assert.Empty(t, got)
	})
}

// --- atomicity ---

func testAtomicity(t *testing.T, newStore Factory) {
	ctx := context.Background()
	boom := errors.New("deliberate abort")

	// v0's gatekeeper tests assert at the HTTP layer that a blocked rollback
	// leaves no new version behind. That atomicity has to be real in the
	// storage layer or the handler cannot provide it.
	t.Run("an aborted transaction leaves no partial write", func(t *testing.T) {
		s := newStore(t)
		seed(t, s)
		release(t, s, 0, `{"n":1}`, "v1")

		err := s.Begin(ctx, func(tx store.Tx) error {
			if _, err := tx.CreateRelease(key(), res, 1, store.Release{
				Description: "v2", Content: []byte(`{"n":2}`), CreatedBy: user,
			}); err != nil {
				return err
			}
			if err := tx.SetActiveVersion(key(), res, 2); err != nil {
				return err
			}
			// Everything above succeeded; the caller changes its mind. This
			// is exactly the gatekeeper-blocked-rollback shape.
			return boom
		})
		require.ErrorIs(t, err, boom)

		latest := read(t, s, func(tx store.Tx) (uint32, error) { return tx.LatestVersion(key(), res) })
		active := read(t, s, func(tx store.Tx) (uint32, error) { return tx.ActiveVersion(key(), res) })

		assert.Equal(t, uint32(1), latest, "the appended version must be rolled back")
		assert.Equal(t, uint32(0), active, "the moved pointer must be rolled back")
	})

	t.Run("a committed transaction persists every write", func(t *testing.T) {
		s := newStore(t)
		seed(t, s)

		require.NoError(t, s.Begin(ctx, func(tx store.Tx) error {
			if _, err := tx.CreateRelease(key(), res, 0, store.Release{
				Description: "v1", Content: []byte(`{"n":1}`), CreatedBy: user,
			}); err != nil {
				return err
			}
			return tx.SetActiveVersion(key(), res, 1)
		}))

		active := read(t, s, func(tx store.Tx) (uint32, error) { return tx.ActiveVersion(key(), res) })
		assert.Equal(t, uint32(1), active)
	})

	// A read inside a transaction must see that transaction's own writes,
	// or multi-step handler logic silently operates on stale state.
	t.Run("reads see uncommitted writes from the same transaction", func(t *testing.T) {
		s := newStore(t)
		seed(t, s)

		require.NoError(t, s.Begin(ctx, func(tx store.Tx) error {
			if _, err := tx.CreateRelease(key(), res, 0, store.Release{
				Description: "v1", Content: []byte(`{"n":1}`), CreatedBy: user,
			}); err != nil {
				return err
			}
			latest, err := tx.LatestVersion(key(), res)
			if err != nil {
				return err
			}
			assert.Equal(t, uint32(1), latest, "a transaction must see its own writes")
			return nil
		}))
	})
}

// --- gatekeeper history ---

func testGatekeeperHistory(t *testing.T, newStore Factory) {
	s := newStore(t)
	seed(t, s)
	ctx := context.Background()
	at := time.Date(2026, 10, 22, 12, 0, 0, 0, time.UTC)

	t.Run("absent history is an empty slice not an error", func(t *testing.T) {
		got := read(t, s, func(tx store.Tx) ([]store.GatekeeperHistoryEntry, error) {
			return tx.ListGatekeeperHistory(key(), res)
		})
		assert.Empty(t, got, "the CLI ranges over this directly, so nil must behave as empty")
	})

	// Newest first, unlike deployment history. A reader of script history
	// wants the most recently superseded version at the top.
	t.Run("entries come back newest first", func(t *testing.T) {
		for i, script := range []string{"first", "second", "third"} {
			sc := script
			n := i
			require.NoError(t, s.Begin(ctx, func(tx store.Tx) error {
				return tx.AppendGatekeeperHistory(key(), res, store.GatekeeperHistoryEntry{
					Script:    sc,
					UpdatedBy: user,
					UpdatedAt: at.Add(time.Duration(n) * time.Hour),
				})
			}))
		}

		got := read(t, s, func(tx store.Tx) ([]store.GatekeeperHistoryEntry, error) {
			return tx.ListGatekeeperHistory(key(), res)
		})
		require.Len(t, got, 3)
		assert.Equal(t, "third", got[0].Script, "most recently superseded first")
		assert.Equal(t, "second", got[1].Script)
		assert.Equal(t, "first", got[2].Script)
	})

	// The sibling of BREAK-002: v0 keyed gatekeeper history by resource in a
	// bucket name, and the comment on that constant acknowledges the
	// deployment-history equivalent collided. Keep them genuinely separate.
	t.Run("history is scoped per resource", func(t *testing.T) {
		require.NoError(t, s.Begin(ctx, func(tx store.Tx) error {
			if err := tx.CreateResource(key(), store.Resource{Name: "other", Lang: "json"}); err != nil {
				return err
			}
			return tx.AppendGatekeeperHistory(key(), "other", store.GatekeeperHistoryEntry{
				Script: "other-script", UpdatedBy: user, UpdatedAt: at,
			})
		}))

		mine := read(t, s, func(tx store.Tx) ([]store.GatekeeperHistoryEntry, error) {
			return tx.ListGatekeeperHistory(key(), res)
		})
		theirs := read(t, s, func(tx store.Tx) ([]store.GatekeeperHistoryEntry, error) {
			return tx.ListGatekeeperHistory(key(), "other")
		})

		assert.Len(t, mine, 3, "another resource's history must not leak in")
		require.Len(t, theirs, 1)
		assert.Equal(t, "other-script", theirs[0].Script)
	})
}

// --- app tokens ---

func testAppTokens(t *testing.T, newStore Factory) {
	s := newStore(t)
	seed(t, s)
	ctx := context.Background()
	at := time.Date(2026, 10, 22, 12, 0, 0, 0, time.UTC)

	put := func(id, note string, offset time.Duration) {
		t.Helper()
		require.NoError(t, s.Begin(ctx, func(tx store.Tx) error {
			return tx.PutAppToken(key(), store.AppToken{
				ID:        id,
				TokenHash: "hash-" + id,
				Note:      note,
				CreatedAt: at.Add(offset),
				ExpiresAt: at.Add(offset).AddDate(1, 0, 0),
			})
		}))
	}

	t.Run("put then get", func(t *testing.T) {
		put("apptok-aaa", "first", 0)

		got := read(t, s, func(tx store.Tx) (store.AppToken, error) {
			return tx.GetAppToken(key(), "apptok-aaa")
		})
		assert.Equal(t, "first", got.Note)
		assert.Equal(t, "hash-apptok-aaa", got.TokenHash)
		assert.False(t, got.Revoked)
	})

	t.Run("list is newest first", func(t *testing.T) {
		put("apptok-bbb", "second", time.Hour)
		put("apptok-ccc", "third", 2*time.Hour)

		got := read(t, s, func(tx store.Tx) ([]store.AppToken, error) {
			return tx.ListAppTokens(key())
		})
		require.Len(t, got, 3)
		assert.Equal(t, "apptok-ccc", got[0].ID, "newest first")
		assert.Equal(t, "apptok-bbb", got[1].ID)
		assert.Equal(t, "apptok-aaa", got[2].ID)
	})

	// Revocation is an UPDATE in place rather than a delete, so the record
	// survives for audit and a replayed token can still be recognised as one
	// that was deliberately withdrawn.
	t.Run("revocation updates in place", func(t *testing.T) {
		require.NoError(t, s.Begin(ctx, func(tx store.Tx) error {
			tok, err := tx.GetAppToken(key(), "apptok-aaa")
			if err != nil {
				return err
			}
			tok.Revoked = true
			return tx.PutAppToken(key(), tok)
		}))

		got := read(t, s, func(tx store.Tx) (store.AppToken, error) {
			return tx.GetAppToken(key(), "apptok-aaa")
		})
		assert.True(t, got.Revoked)

		all := read(t, s, func(tx store.Tx) ([]store.AppToken, error) {
			return tx.ListAppTokens(key())
		})
		assert.Len(t, all, 3, "a revoked token is retained, not deleted")
	})

	t.Run("unknown token is ErrNotFound", func(t *testing.T) {
		err := s.Begin(ctx, func(tx store.Tx) error {
			_, err := tx.GetAppToken(key(), "apptok-nope")
			return err
		})
		assert.ErrorIs(t, err, store.ErrNotFound)
	})

	t.Run("tokens are scoped per project", func(t *testing.T) {
		require.NoError(t, s.Begin(ctx, func(tx store.Tx) error {
			return tx.CreateProject(store.Project{Ns: "other", App: "proj"})
		}))
		got := read(t, s, func(tx store.Tx) ([]store.AppToken, error) {
			return tx.ListAppTokens(store.NewProjectKey("other", "proj"))
		})
		assert.Empty(t, got, "a fresh project has no tokens of its own")
	})

	t.Run("no tokens is an empty slice not an error", func(t *testing.T) {
		got := read(t, s, func(tx store.Tx) ([]store.AppToken, error) {
			return tx.ListAppTokens(store.NewProjectKey("other", "proj"))
		})
		assert.NotNil(t, got, "the handler marshals this directly; nil would become null")
	})
}

// --- users ---

func testUsers(t *testing.T, newStore Factory) {
	s := newStore(t)
	ctx := context.Background()

	u := store.User{
		Email:        "dev@sailor.local",
		Username:     "dev@sailor.local",
		PasswordHash: sha256.Sum256([]byte("hunter2")),
		Roles:        []string{"user"},
		Permissions:  []string{"create_res"},
		AllowedApps:  []string{"payments_checkout"},
	}

	t.Run("put then get", func(t *testing.T) {
		require.NoError(t, s.Begin(ctx, func(tx store.Tx) error { return tx.PutUser(u) }))

		got := read(t, s, func(tx store.Tx) (store.User, error) {
			return tx.GetUser("dev@sailor.local")
		})
		assert.Equal(t, u.Email, got.Email)
		assert.Equal(t, u.PasswordHash, got.PasswordHash)
		assert.Equal(t, []string{"user"}, got.Roles)
	})

	t.Run("put overwrites in place", func(t *testing.T) {
		updated := u
		updated.Permissions = []string{"create_res", "deploy"}
		require.NoError(t, s.Begin(ctx, func(tx store.Tx) error { return tx.PutUser(updated) }))

		got := read(t, s, func(tx store.Tx) (store.User, error) {
			return tx.GetUser("dev@sailor.local")
		})
		assert.Equal(t, []string{"create_res", "deploy"}, got.Permissions,
			"RBAC edits are a read-modify-write of the whole record")
	})

	t.Run("unknown user is ErrNotFound", func(t *testing.T) {
		err := s.Begin(ctx, func(tx store.Tx) error {
			_, err := tx.GetUser("nobody@sailor.local")
			return err
		})
		assert.ErrorIs(t, err, store.ErrNotFound)
	})
}

// --- settings ---

func testSettings(t *testing.T, newStore Factory) {
	s := newStore(t)
	ctx := context.Background()

	t.Run("absent settings is ErrNotFound", func(t *testing.T) {
		err := s.Begin(ctx, func(tx store.Tx) error {
			_, err := tx.GetSettings()
			return err
		})
		assert.ErrorIs(t, err, store.ErrNotFound,
			"an uninitialised instance is distinguishable from one with empty settings")
	})

	t.Run("put then get round-trips the raw blocks", func(t *testing.T) {
		want := store.InstanceSettings{
			InstanceID: "inst-1", KeyCanary: "canary-abc", HostURL: "sailor.example.com",
			Raw: map[string]any{"oidc": nil, "s3": map[string]any{"bucket": "b"}},
		}
		require.NoError(t, s.Begin(ctx, func(tx store.Tx) error { return tx.PutSettings(want) }))

		got := read(t, s, func(tx store.Tx) (store.InstanceSettings, error) {
			return tx.GetSettings()
		})
		assert.Equal(t, "inst-1", got.InstanceID)
		assert.Equal(t, "canary-abc", got.KeyCanary)
		assert.Equal(t, "sailor.example.com", got.HostURL)
		assert.Equal(t, map[string]any{"bucket": "b"}, got.Raw["s3"])
	})

	t.Run("auth tokens put lookup and revoke", func(t *testing.T) {
		at := time.Date(2026, 10, 22, 12, 0, 0, 0, time.UTC)
		require.NoError(t, s.Begin(ctx, func(tx store.Tx) error {
			return tx.PutAuthToken(store.AuthToken{
				ID:        "utok-1",
				TokenHash: "sha256-user-1",
				Kind:      store.AuthTokenUser,
				UserEmail: "dev@sailor.local",
				CreatedAt: at,
				ExpiresAt: at.Add(24 * time.Hour),
			})
		}))
		got := read(t, s, func(tx store.Tx) (store.AuthToken, error) {
			return tx.GetAuthTokenByHash("sha256-user-1")
		})
		assert.Equal(t, "utok-1", got.ID)
		assert.Equal(t, store.AuthTokenUser, got.Kind)
		assert.Equal(t, "dev@sailor.local", got.UserEmail)
		assert.False(t, got.Revoked)

		require.NoError(t, s.Begin(ctx, func(tx store.Tx) error {
			return tx.RevokeUserTokens("dev@sailor.local")
		}))
		revoked := read(t, s, func(tx store.Tx) (store.AuthToken, error) {
			return tx.GetAuthTokenByHash("sha256-user-1")
		})
		assert.True(t, revoked.Revoked)
	})
}

// --- audit ---

func testAudit(t *testing.T, newStore Factory) {
	s := newStore(t)
	ctx := context.Background()
	at := time.Date(2026, 10, 22, 12, 0, 0, 0, time.UTC)

	append := func(action string, offset time.Duration) {
		t.Helper()
		require.NoError(t, s.Begin(ctx, func(tx store.Tx) error {
			return tx.AppendAudit(store.AuditEvent{
				Timestamp: at.Add(offset), Username: user, Action: action,
			})
		}))
	}

	t.Run("empty is an empty slice not an error", func(t *testing.T) {
		got := read(t, s, func(tx store.Tx) ([]store.AuditEvent, error) { return tx.ListAudit(10) })
		assert.Empty(t, got)
	})

	t.Run("newest first", func(t *testing.T) {
		append("create_project", 0)
		append("create_resource", time.Minute)
		append("deploy", 2*time.Minute)

		got := read(t, s, func(tx store.Tx) ([]store.AuditEvent, error) { return tx.ListAudit(10) })
		require.Len(t, got, 3)
		assert.Equal(t, "deploy", got[0].Action)
		assert.Equal(t, "create_project", got[2].Action)
	})

	t.Run("n limits the result", func(t *testing.T) {
		got := read(t, s, func(tx store.Tx) ([]store.AuditEvent, error) { return tx.ListAudit(2) })
		assert.Len(t, got, 2, "the newest 2")
		assert.Equal(t, "deploy", got[0].Action)
	})

	// v0 keyed audit entries by a second-granularity timestamp, so two events
	// in the same second overwrote each other -- its own tests sleep 1.1s to
	// observe both. An append-only list cannot lose one.
	t.Run("two events in the same instant are both retained", func(t *testing.T) {
		append("same_instant_a", time.Hour)
		append("same_instant_b", time.Hour)

		got := read(t, s, func(tx store.Tx) ([]store.AuditEvent, error) { return tx.ListAudit(100) })

		var seen int
		for _, e := range got {
			if e.Action == "same_instant_a" || e.Action == "same_instant_b" {
				seen++
			}
		}
		assert.Equal(t, 2, seen,
			"v0 lost one of these to a second-granularity key; an append-only list cannot")
	})
}

// --- publishing ---

func testPublishing(t *testing.T, newStore Factory) {
	s := newStore(t)
	seed(t, s)
	release(t, s, 0, `{"n":1}`, "v1")
	ctx := context.Background()

	desiredDigest := publishstatus.Digest(store.Digest([]byte(`{"n":1}`)))

	t.Run("intent round-trips", func(t *testing.T) {
		intent := store.PublishIntent{
			ID: "intent-1", Resource: res, Version: 1,
			CreatedBy: user, CreatedAt: time.Now().UTC().Truncate(time.Second),
		}
		require.NoError(t, s.Begin(ctx, func(tx store.Tx) error {
			return tx.CreatePublishIntent(key(), intent)
		}))

		got := read(t, s, func(tx store.Tx) (store.PublishIntent, error) {
			return tx.GetPublishIntent(key(), "intent-1")
		})
		// CreatedAt is compared by instant, not by assert.Equal on the whole
		// struct: Postgres hands timestamptz back in the connection's local
		// zone, so the *time.Location pointer differs from UTC's even when
		// the instant -- and therefore every observable behaviour -- is
		// identical. Comparing the struct directly would fail on that
		// difference alone.
		assert.True(t, intent.CreatedAt.Equal(got.CreatedAt),
			"want %s, got %s", intent.CreatedAt, got.CreatedAt)
		got.CreatedAt = intent.CreatedAt
		assert.Equal(t, intent, got)
	})

	t.Run("duplicate intent id is rejected", func(t *testing.T) {
		intent := store.PublishIntent{ID: "intent-dup", Resource: res, Version: 1, CreatedBy: user}
		require.NoError(t, s.Begin(ctx, func(tx store.Tx) error {
			return tx.CreatePublishIntent(key(), intent)
		}))
		err := s.Begin(ctx, func(tx store.Tx) error {
			return tx.CreatePublishIntent(key(), intent)
		})
		assert.ErrorIs(t, err, store.ErrAlreadyExists,
			"an intent id is an idempotency anchor; a duplicate must not silently replace it")
	})

	t.Run("unknown intent is ErrNotFound", func(t *testing.T) {
		err := s.Begin(ctx, func(tx store.Tx) error {
			_, err := tx.GetPublishIntent(key(), "no-such-intent")
			return err
		})
		assert.ErrorIs(t, err, store.ErrNotFound)
	})

	t.Run("dispatches round-trip in creation order", func(t *testing.T) {
		intent := store.PublishIntent{ID: "intent-dispatch", Resource: res, Version: 1, CreatedBy: user}
		require.NoError(t, s.Begin(ctx, func(tx store.Tx) error {
			if err := tx.CreatePublishIntent(key(), intent); err != nil {
				return err
			}
			if err := tx.CreatePublishDispatch(key(), store.PublishDispatch{
				IntentID: intent.ID, Plug: "k8s-mumbai", Status: store.DispatchPending,
			}); err != nil {
				return err
			}
			return tx.CreatePublishDispatch(key(), store.PublishDispatch{
				IntentID: intent.ID, Plug: "k8s-singapore", Status: store.DispatchPending,
			})
		}))

		got := read(t, s, func(tx store.Tx) ([]store.PublishDispatch, error) {
			return tx.ListPublishDispatches(key(), intent.ID)
		})
		require.Len(t, got, 2)
		assert.Equal(t, "k8s-mumbai", got[0].Plug, "fan-out order, the order dispatches were created in")
		assert.Equal(t, "k8s-singapore", got[1].Plug)
		for _, d := range got {
			assert.Equal(t, store.DispatchPending, d.Status)
		}
	})

	// This is the property Phase 7's gate is named after: a fan-out across
	// several plugs where SOME succeed and SOME do not is the common real
	// outcome, and the model has to be able to say exactly that -- not just
	// "it worked" or "it failed" for the publish as a whole.
	t.Run("partial fan-out accounting: each dispatch keeps its own outcome", func(t *testing.T) {
		intent := store.PublishIntent{ID: "intent-partial", Resource: res, Version: 1, CreatedBy: user}
		require.NoError(t, s.Begin(ctx, func(tx store.Tx) error {
			if err := tx.CreatePublishIntent(key(), intent); err != nil {
				return err
			}
			if err := tx.CreatePublishDispatch(key(), store.PublishDispatch{
				IntentID: intent.ID, Plug: "k8s-mumbai", Status: store.DispatchPending,
			}); err != nil {
				return err
			}
			return tx.CreatePublishDispatch(key(), store.PublishDispatch{
				IntentID: intent.ID, Plug: "k8s-singapore", Status: store.DispatchPending,
			})
		}))

		now := time.Now().UTC()
		require.NoError(t, s.Begin(ctx, func(tx store.Tx) error {
			if err := tx.UpdatePublishDispatch(key(), store.PublishDispatch{
				IntentID: intent.ID, Plug: "k8s-mumbai", TargetURI: "k8s://mumbai/configmap/app-res",
				Attempt: 1, Status: store.DispatchReported,
				Reported: publishstatus.Reported{
					Known: true, Outcome: publishstatus.OutcomeApplied, VerifiedReadback: true, At: now,
				},
			}); err != nil {
				return err
			}
			return tx.UpdatePublishDispatch(key(), store.PublishDispatch{
				IntentID: intent.ID, Plug: "k8s-singapore", TargetURI: "k8s://singapore/configmap/app-res",
				Attempt: 1, Status: store.DispatchReported,
				Reported: publishstatus.Reported{
					Known: true, Outcome: publishstatus.OutcomeFailed, At: now,
				},
				Message: "connection refused",
			})
		}))

		got := read(t, s, func(tx store.Tx) ([]store.PublishDispatch, error) {
			return tx.ListPublishDispatches(key(), intent.ID)
		})
		require.Len(t, got, 2)

		byPlug := map[string]store.PublishDispatch{}
		for _, d := range got {
			byPlug[d.Plug] = d
		}
		assert.Equal(t, publishstatus.OutcomeApplied, byPlug["k8s-mumbai"].Reported.Outcome,
			"mumbai succeeded and must still show success even though singapore did not")
		assert.True(t, byPlug["k8s-mumbai"].Reported.VerifiedReadback)
		assert.Equal(t, publishstatus.OutcomeFailed, byPlug["k8s-singapore"].Reported.Outcome,
			"singapore failed and must still show failure even though mumbai did not")
		assert.Equal(t, "connection refused", byPlug["k8s-singapore"].Message)
	})

	t.Run("target round-trips desired, reported and observed independently", func(t *testing.T) {
		target := store.PublishTarget{
			Resource: res, TargetURI: "k8s://cluster/configmap/app-res", Plug: "k8s-mumbai", Kind: "configmap",
			Desired: publishstatus.Desired{
				Known: true, Version: 1, PayloadDigest: desiredDigest, SetAt: time.Now().UTC(),
			},
			SyncState: publishstatus.Pending,
		}
		require.NoError(t, s.Begin(ctx, func(tx store.Tx) error {
			return tx.UpsertPublishTarget(key(), target)
		}))

		got := read(t, s, func(tx store.Tx) (store.PublishTarget, error) {
			return tx.GetPublishTarget(key(), res, target.TargetURI)
		})
		// SetAt by instant, not by struct equality -- see the comment on the
		// intent round-trip test above; same *time.Location pointer issue.
		assert.True(t, target.Desired.SetAt.Equal(got.Desired.SetAt),
			"want %s, got %s", target.Desired.SetAt, got.Desired.SetAt)
		got.Desired.SetAt = target.Desired.SetAt
		assert.Equal(t, target.Desired, got.Desired)
		assert.False(t, got.Reported.Known, "nothing has been reported yet")
		assert.False(t, got.Observed.Known, "nothing has been observed yet")
		assert.Equal(t, publishstatus.Pending, got.SyncState)
	})

	t.Run("upsert replaces the whole row, not a field-level merge", func(t *testing.T) {
		uri := "k8s://cluster/configmap/replace-me"
		require.NoError(t, s.Begin(ctx, func(tx store.Tx) error {
			return tx.UpsertPublishTarget(key(), store.PublishTarget{
				Resource: res, TargetURI: uri, Plug: "k8s-mumbai",
				Desired:   publishstatus.Desired{Known: true, Version: 1, PayloadDigest: desiredDigest},
				SyncState: publishstatus.Pending,
			})
		}))

		require.NoError(t, s.Begin(ctx, func(tx store.Tx) error {
			return tx.UpsertPublishTarget(key(), store.PublishTarget{
				Resource: res, TargetURI: uri, Plug: "k8s-mumbai",
				Desired: publishstatus.Desired{Known: true, Version: 1, PayloadDigest: desiredDigest},
				Reported: publishstatus.Reported{
					Known: true, Outcome: publishstatus.OutcomeApplied, PayloadDigest: desiredDigest,
					VerifiedReadback: true, At: time.Now().UTC(),
				},
				SyncState: publishstatus.ReportedState,
			})
		}))

		got := read(t, s, func(tx store.Tx) (store.PublishTarget, error) {
			return tx.GetPublishTarget(key(), res, uri)
		})
		assert.Equal(t, publishstatus.ReportedState, got.SyncState)
		assert.True(t, got.Reported.VerifiedReadback)
	})

	t.Run("unknown target is ErrNotFound", func(t *testing.T) {
		err := s.Begin(ctx, func(tx store.Tx) error {
			_, err := tx.GetPublishTarget(key(), res, "k8s://nowhere")
			return err
		})
		assert.ErrorIs(t, err, store.ErrNotFound)
	})

	t.Run("list returns every target for a resource", func(t *testing.T) {
		require.NoError(t, s.Begin(ctx, func(tx store.Tx) error {
			if err := tx.UpsertPublishTarget(key(), store.PublishTarget{
				Resource: res, TargetURI: "k8s://a", Plug: "k8s-mumbai", SyncState: publishstatus.Pending,
			}); err != nil {
				return err
			}
			return tx.UpsertPublishTarget(key(), store.PublishTarget{
				Resource: res, TargetURI: "k8s://b", Plug: "k8s-singapore", SyncState: publishstatus.Pending,
			})
		}))

		got := read(t, s, func(tx store.Tx) ([]store.PublishTarget, error) {
			return tx.ListPublishTargets(key(), res)
		})
		uris := map[string]bool{}
		for _, tg := range got {
			uris[tg.TargetURI] = true
		}
		assert.True(t, uris["k8s://a"])
		assert.True(t, uris["k8s://b"])
	})

	// This is decision 7 enforced at the store boundary: a target cannot be
	// marked in_sync without an observation that actually matches it, no
	// matter what a caller passes in. publishstatus.Derive is the only
	// legitimate producer of SyncState; this is the backstop for everything
	// that is not Derive.
	t.Run("in_sync without a matching observation is refused", func(t *testing.T) {
		err := s.Begin(ctx, func(tx store.Tx) error {
			return tx.UpsertPublishTarget(key(), store.PublishTarget{
				Resource: res, TargetURI: "k8s://false-green", Plug: "k8s-mumbai",
				Desired:   publishstatus.Desired{Known: true, Version: 1, PayloadDigest: desiredDigest},
				SyncState: publishstatus.InSync, // no Observed set at all
			})
		})
		assert.ErrorIs(t, err, store.ErrSyncStateInvariant)
	})

	t.Run("in_sync WITH a matching observation is accepted", func(t *testing.T) {
		now := time.Now().UTC()
		require.NoError(t, s.Begin(ctx, func(tx store.Tx) error {
			return tx.UpsertPublishTarget(key(), store.PublishTarget{
				Resource: res, TargetURI: "k8s://true-green", Plug: "k8s-mumbai",
				Desired: publishstatus.Desired{Known: true, Version: 1, PayloadDigest: desiredDigest},
				Observed: publishstatus.Observed{
					Known: true, Presence: publishstatus.PresencePresent,
					Version: 1, PayloadDigest: desiredDigest, At: now,
				},
				SyncState: publishstatus.InSync,
			})
		}))
	})

	t.Run("drift events are append-only and newest-first", func(t *testing.T) {
		first := store.DriftEvent{
			Resource: res, TargetURI: "k8s://drift-target", Kind: store.DriftKindDrifted,
			Detail: "field manager kubectl-client-side-apply", DetectedAt: time.Now().UTC().Truncate(time.Second),
		}
		second := store.DriftEvent{
			Resource: res, TargetURI: "k8s://drift-target", Kind: store.DriftKindMissing,
			Detail: "", DetectedAt: first.DetectedAt.Add(time.Minute),
		}
		require.NoError(t, s.Begin(ctx, func(tx store.Tx) error {
			if err := tx.AppendDriftEvent(key(), first); err != nil {
				return err
			}
			return tx.AppendDriftEvent(key(), second)
		}))

		got := read(t, s, func(tx store.Tx) ([]store.DriftEvent, error) {
			return tx.ListDriftEvents(key(), res, 10)
		})
		require.Len(t, got, 2)
		assert.Equal(t, store.DriftKindMissing, got[0].Kind, "newest first")
		assert.Equal(t, store.DriftKindDrifted, got[1].Kind)
		assert.Equal(t, "field manager kubectl-client-side-apply", got[1].Detail)
	})

	t.Run("drift events are scoped to their own resource", func(t *testing.T) {
		otherRes := res + "-other"
		require.NoError(t, s.Begin(ctx, func(tx store.Tx) error {
			return tx.CreateResource(key(), store.Resource{Name: otherRes, Lang: "json"})
		}))
		require.NoError(t, s.Begin(ctx, func(tx store.Tx) error {
			return tx.AppendDriftEvent(key(), store.DriftEvent{
				Resource: otherRes, TargetURI: "k8s://other", Kind: store.DriftKindMissing,
			})
		}))

		got := read(t, s, func(tx store.Tx) ([]store.DriftEvent, error) {
			return tx.ListDriftEvents(key(), res, 10)
		})
		for _, e := range got {
			assert.NotEqual(t, otherRes, e.Resource)
		}
	})

	t.Run("ListDriftEvents with n<=0 returns an empty slice, not an error", func(t *testing.T) {
		got := read(t, s, func(tx store.Tx) ([]store.DriftEvent, error) {
			return tx.ListDriftEvents(key(), res, 0)
		})
		assert.Empty(t, got)
	})
}

func testConsumerSightings(t *testing.T, newStore Factory) {
	s := newStore(t)
	seed(t, s)
	release(t, s, 0, `{"n":1}`, "v1")
	ctx := context.Background()

	t.Run("round-trips", func(t *testing.T) {
		reportedAt := time.Now().UTC().Truncate(time.Second)
		sighting := store.ConsumerSighting{
			Resource: res, Consumer: "app-7f8b9c-abcde", Version: "3",
			Digest: "sha256:deadbeef", Details: map[string]any{"pod_ip": "10.0.0.1"},
			ReportedAt: reportedAt,
		}
		require.NoError(t, s.Begin(ctx, func(tx store.Tx) error {
			return tx.UpsertConsumerSighting(key(), sighting)
		}))

		got := read(t, s, func(tx store.Tx) ([]store.ConsumerSighting, error) {
			return tx.ListConsumerSightings(key(), res)
		})
		require.Len(t, got, 1)
		assert.True(t, sighting.ReportedAt.Equal(got[0].ReportedAt),
			"want %s, got %s", sighting.ReportedAt, got[0].ReportedAt)
		got[0].ReportedAt = sighting.ReportedAt
		assert.Equal(t, sighting, got[0])
	})

	t.Run("upsert replaces the whole row, not a field-level merge", func(t *testing.T) {
		consumer := "app-replace-me"
		require.NoError(t, s.Begin(ctx, func(tx store.Tx) error {
			return tx.UpsertConsumerSighting(key(), store.ConsumerSighting{
				Resource: res, Consumer: consumer, Version: "1", Digest: "sha256:aaa",
				Details: map[string]any{"pod_ip": "10.0.0.2"},
			})
		}))
		require.NoError(t, s.Begin(ctx, func(tx store.Tx) error {
			return tx.UpsertConsumerSighting(key(), store.ConsumerSighting{
				Resource: res, Consumer: consumer, Version: "2", Digest: "sha256:bbb",
				// Details deliberately omitted -- a true replace must clear it,
				// not carry the old value forward.
			})
		}))

		got := read(t, s, func(tx store.Tx) ([]store.ConsumerSighting, error) {
			return tx.ListConsumerSightings(key(), res)
		})
		var found *store.ConsumerSighting
		for i := range got {
			if got[i].Consumer == consumer {
				found = &got[i]
			}
		}
		require.NotNil(t, found)
		assert.Equal(t, "2", found.Version)
		assert.Equal(t, "sha256:bbb", found.Digest)
		assert.Empty(t, found.Details, "the old pod_ip must not survive a replace that omitted it")
	})

	t.Run("a known resource with no sightings yet is an empty slice, not an error", func(t *testing.T) {
		neverReported := res + "-never-reported"
		require.NoError(t, s.Begin(ctx, func(tx store.Tx) error {
			return tx.CreateResource(key(), store.Resource{Name: neverReported, Lang: "json"})
		}))

		got := read(t, s, func(tx store.Tx) ([]store.ConsumerSighting, error) {
			return tx.ListConsumerSightings(key(), neverReported)
		})
		assert.Empty(t, got)
	})

	t.Run("an unknown resource is ErrNotFound", func(t *testing.T) {
		err := s.Begin(ctx, func(tx store.Tx) error {
			_, err := tx.ListConsumerSightings(key(), res+"-does-not-exist")
			return err
		})
		assert.ErrorIs(t, err, store.ErrNotFound)
	})

	t.Run("list is scoped to its own resource", func(t *testing.T) {
		otherRes := res + "-other-consumer-scope"
		require.NoError(t, s.Begin(ctx, func(tx store.Tx) error {
			return tx.CreateResource(key(), store.Resource{Name: otherRes, Lang: "json"})
		}))
		require.NoError(t, s.Begin(ctx, func(tx store.Tx) error {
			return tx.UpsertConsumerSighting(key(), store.ConsumerSighting{
				Resource: otherRes, Consumer: "app-other", Version: "1", Digest: "sha256:ccc",
			})
		}))

		got := read(t, s, func(tx store.Tx) ([]store.ConsumerSighting, error) {
			return tx.ListConsumerSightings(key(), res)
		})
		for _, s := range got {
			assert.NotEqual(t, otherRes, s.Resource)
		}
	})
}
