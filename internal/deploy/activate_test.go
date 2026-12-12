package deploy_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/sailorhq/sailor/internal/deploy"
	"github.com/sailorhq/sailor/internal/store"
	"github.com/sailorhq/sailor/internal/store/memstore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	ns   = "payments"
	app  = "checkout"
	res  = "config"
	user = "dev@sailor.local"
)

func key() store.ProjectKey { return store.NewProjectKey(ns, app) }

// fixture returns a store with a resource holding n sequential versions and
// nothing activated.
func fixture(t *testing.T, n int) store.Store {
	t.Helper()
	s := memstore.New()
	t.Cleanup(func() { _ = s.Close() })

	require.NoError(t, s.Begin(context.Background(), func(tx store.Tx) error {
		if err := tx.CreateProject(store.Project{Ns: ns, App: app}); err != nil {
			return err
		}
		if err := tx.CreateResource(key(), store.Resource{Name: res, Lang: "json"}); err != nil {
			return err
		}
		for i := 0; i < n; i++ {
			if _, err := tx.CreateRelease(key(), res, uint32(i), store.Release{
				Description: fmt.Sprintf("v%d", i+1),
				Content:     []byte(fmt.Sprintf(`{"n":%d}`, i+1)),
				CreatedBy:   user,
			}); err != nil {
				return err
			}
		}
		return nil
	}))
	return s
}

func activate(t *testing.T, s store.Store, target uint32) (deploy.Result, error) {
	t.Helper()
	var out deploy.Result
	err := s.Begin(context.Background(), func(tx store.Tx) error {
		var err error
		out, err = deploy.Activate(tx, key(), res, target, user)
		return err
	})
	return out, err
}

func mustActivate(t *testing.T, s store.Store, target uint32) deploy.Result {
	t.Helper()
	r, err := activate(t, s, target)
	require.NoError(t, err)
	return r
}

func state(t *testing.T, s store.Store) (active, latest uint32) {
	t.Helper()
	require.NoError(t, s.Begin(context.Background(), func(tx store.Tx) error {
		var err error
		if active, err = tx.ActiveVersion(key(), res); err != nil {
			return err
		}
		latest, err = tx.LatestVersion(key(), res)
		return err
	}))
	return
}

func releaseAt(t *testing.T, s store.Store, v uint32) store.Release {
	t.Helper()
	var out store.Release
	require.NoError(t, s.Begin(context.Background(), func(tx store.Tx) error {
		var err error
		out, err = tx.GetRelease(key(), res, v)
		return err
	}))
	return out
}

// ---------------------------------------------------------------------------
// Forward activation
// ---------------------------------------------------------------------------

// TestActivate_ForwardNeverCreatesAVersion is the contract that separates
// "creating a version" from "publishing one". v0 keeps them strictly apart and
// the console's version list depends on it.
func TestActivate_ForwardNeverCreatesAVersion(t *testing.T) {
	s := fixture(t, 3)

	r := mustActivate(t, s, 3)

	assert.Equal(t, deploy.Forward, r.Decision)
	assert.Equal(t, uint32(3), r.ActiveVersion)
	assert.Zero(t, r.AppendedVersion, "a forward activation appends nothing")

	active, latest := state(t, s)
	assert.Equal(t, uint32(3), active)
	assert.Equal(t, uint32(3), latest, "the highest version must be unchanged")
}

// TestActivate_PromotingBelowHighestIsStillForward is the case most likely to
// be miscoded as a rollback. Versions 1..4 exist, 2 is live, and 3 is
// requested: that is a forward promotion to an unreleased version, not a
// rollback, even though 3 is not the highest.
func TestActivate_PromotingBelowHighestIsStillForward(t *testing.T) {
	s := fixture(t, 4)
	mustActivate(t, s, 2)

	r := mustActivate(t, s, 3)

	assert.Equal(t, deploy.Forward, r.Decision,
		"rollback is decided against the ACTIVE version, never against the highest")
	assert.False(t, r.IsRollback)

	active, latest := state(t, s)
	assert.Equal(t, uint32(3), active)
	assert.Equal(t, uint32(4), latest)
}

// TestActivate_RedeployingTheActiveVersionChangesNothing — v0 treats this as
// an ordinary forward activation that happens to be idempotent. It returns
// success, NOT the 409 that a repeated rollback returns.
func TestActivate_RedeployingTheActiveVersionChangesNothing(t *testing.T) {
	s := fixture(t, 3)
	mustActivate(t, s, 2)

	r := mustActivate(t, s, 2)

	assert.Equal(t, deploy.Forward, r.Decision,
		"re-activating the live version is idempotent success, not a no-op conflict")
	active, latest := state(t, s)
	assert.Equal(t, uint32(2), active)
	assert.Equal(t, uint32(3), latest)
}

func TestActivate_FirstActivationIsForward(t *testing.T) {
	s := fixture(t, 2)

	r := mustActivate(t, s, 1)

	assert.Equal(t, deploy.Forward, r.Decision,
		"with nothing live yet there is nothing to roll back from")
}

// ---------------------------------------------------------------------------
// Rollback
// ---------------------------------------------------------------------------

// TestActivate_RollbackAppendsHighestPlusOne is the central rollback contract.
//
// A rollback does not rewind state in place — it appends a NEW version whose
// content mirrors the target, so history stays append-only and the version
// sequence never goes backwards. The new number is highest+1, NOT active+1,
// which matters whenever newer unreleased versions exist.
func TestActivate_RollbackAppendsHighestPlusOne(t *testing.T) {
	s := fixture(t, 4)
	mustActivate(t, s, 4)

	r := mustActivate(t, s, 1)

	assert.Equal(t, deploy.Rollback, r.Decision)
	assert.Equal(t, uint32(5), r.AppendedVersion, "highest was 4, so the rollback is version 5")
	assert.Equal(t, uint32(5), r.ActiveVersion, "the appended version becomes live")

	appended := releaseAt(t, s, 5)
	assert.True(t, appended.IsRollback)
	assert.Equal(t, uint32(4), appended.RollbackFrom, "the version that WAS live")
	assert.Equal(t, uint32(1), appended.RollbackTo, "the version that was requested")
	assert.Equal(t, `{"n":1}`, string(appended.Content), "content mirrors the target exactly")
}

// TestActivate_RollbackNumbersFromHighestNotActive is the nuance v0's own
// suite calls out specifically. Active is 2 while 4 versions exist, so the
// appended rollback must be 5 — numbering from active would collide with the
// existing version 3.
func TestActivate_RollbackNumbersFromHighestNotActive(t *testing.T) {
	s := fixture(t, 4)
	mustActivate(t, s, 2)

	r := mustActivate(t, s, 1)

	assert.Equal(t, uint32(5), r.AppendedVersion,
		"numbering from the active version would collide with existing versions")

	appended := releaseAt(t, s, 5)
	assert.Equal(t, uint32(2), appended.RollbackFrom,
		"RollbackFrom labels the ACTIVE version even though the number came from the highest")
}

func TestActivate_RollbackPreservesEarlierVersions(t *testing.T) {
	s := fixture(t, 3)
	mustActivate(t, s, 3)
	mustActivate(t, s, 1)

	for v, want := range map[uint32]string{1: `{"n":1}`, 2: `{"n":2}`, 3: `{"n":3}`} {
		assert.Equal(t, want, string(releaseAt(t, s, v).Content),
			"version %d must be untouched by a rollback", v)
	}
}

// TestActivate_RollForwardAfterRollbackIsNotFlaggedAsRollback — once a
// rollback version exists, ordinary forward activation of a newer version must
// not inherit the rollback flag.
func TestActivate_RollForwardAfterRollbackIsNotFlaggedAsRollback(t *testing.T) {
	s := fixture(t, 3)
	mustActivate(t, s, 3)
	mustActivate(t, s, 1) // appends v4, a rollback

	// A new version is authored on top of the rollback.
	require.NoError(t, s.Begin(context.Background(), func(tx store.Tx) error {
		_, err := tx.CreateRelease(key(), res, 4, store.Release{
			Description: "v5", Content: []byte(`{"n":5}`), CreatedBy: user,
		})
		return err
	}))

	r := mustActivate(t, s, 5)

	assert.Equal(t, deploy.Forward, r.Decision)
	assert.False(t, releaseAt(t, s, 5).IsRollback,
		"an authored version activated forward is not a rollback")
}

// ---------------------------------------------------------------------------
// The no-op conflict
// ---------------------------------------------------------------------------

// TestActivate_RepeatedRollbackToSameTargetIsANoOp is the subtlest contract in
// the lifecycle. Rolling back twice to the same target would otherwise append
// a second version with identical content for no reason, so v0 refuses with
// 409 and an exact message the CLI prints verbatim.
func TestActivate_RepeatedRollbackToSameTargetIsANoOp(t *testing.T) {
	s := fixture(t, 3)
	mustActivate(t, s, 3)
	mustActivate(t, s, 1) // appends v4

	_, err := activate(t, s, 1)

	require.Error(t, err)
	var noop *deploy.NoOpRollbackError
	require.ErrorAs(t, err, &noop, "the caller needs a typed error to answer 409")
	assert.Equal(t, uint32(1), noop.Target)
	assert.Equal(t,
		"current version is already a rollback to version 1, nothing deployed",
		noop.Error(),
		"the CLI prints this string verbatim and the console toasts it")

	active, latest := state(t, s)
	assert.Equal(t, uint32(4), active, "a refused no-op must not move the pointer")
	assert.Equal(t, uint32(4), latest, "a refused no-op must not append a version")
}

// TestActivate_RollbackToADifferentOlderVersionIsNotANoOp — the no-op test is
// specifically "already rolled back to THIS target", not "the active version
// is a rollback".
func TestActivate_RollbackToADifferentOlderVersionIsNotANoOp(t *testing.T) {
	s := fixture(t, 3)
	mustActivate(t, s, 3)
	mustActivate(t, s, 1) // appends v4, rollback to 1

	r := mustActivate(t, s, 2)

	assert.Equal(t, deploy.Rollback, r.Decision)
	assert.Equal(t, uint32(5), r.AppendedVersion)
	assert.Equal(t, uint32(2), releaseAt(t, s, 5).RollbackTo)
}

// TestActivate_ForwardDeployThenSameRollbackTargetIsNotANoOp — after an
// intervening forward activation the active release is no longer a rollback,
// so the original target becomes requestable again.
func TestActivate_ForwardDeployThenSameRollbackTargetIsNotANoOp(t *testing.T) {
	s := fixture(t, 3)
	mustActivate(t, s, 3)
	mustActivate(t, s, 1) // appends v4, rollback to 1

	// Author and activate a genuinely newer version so the active release is
	// not a rollback record any more.
	require.NoError(t, s.Begin(context.Background(), func(tx store.Tx) error {
		_, err := tx.CreateRelease(key(), res, 4, store.Release{
			Description: "v5", Content: []byte(`{"n":5}`), CreatedBy: user,
		})
		return err
	}))
	mustActivate(t, s, 5)

	r := mustActivate(t, s, 1)

	assert.Equal(t, deploy.Rollback, r.Decision,
		"the active release is no longer a rollback, so target 1 is requestable again")
	assert.Equal(t, uint32(6), r.AppendedVersion)
}

// ---------------------------------------------------------------------------
// Rejections
// ---------------------------------------------------------------------------

func TestActivate_UnknownVersionIsRejectedAndMutatesNothing(t *testing.T) {
	s := fixture(t, 3)
	mustActivate(t, s, 2)

	_, err := activate(t, s, 999)

	require.Error(t, err)
	assert.ErrorIs(t, err, store.ErrNotFound)

	active, latest := state(t, s)
	assert.Equal(t, uint32(2), active, "a rejected activation must not move the pointer")
	assert.Equal(t, uint32(3), latest, "a rejected activation must not append")
}

func TestActivate_VersionZeroIsRejected(t *testing.T) {
	s := fixture(t, 3)
	_, err := activate(t, s, 0)
	require.Error(t, err, "version 0 is the 'nothing active' sentinel, never a deploy target")
}

func TestActivate_ResourceWithNoVersionsIsRejected(t *testing.T) {
	s := fixture(t, 0)
	_, err := activate(t, s, 1)
	require.Error(t, err)
	assert.ErrorIs(t, err, store.ErrNotFound)
}

// ---------------------------------------------------------------------------
// History
// ---------------------------------------------------------------------------

func TestActivate_RecordsDeploymentHistory(t *testing.T) {
	s := fixture(t, 3)
	mustActivate(t, s, 3)

	var hist []store.DeploymentHistoryEntry
	require.NoError(t, s.Begin(context.Background(), func(tx store.Tx) error {
		var err error
		hist, err = tx.ListDeploymentHistory(key(), res, 3)
		return err
	}))

	require.Len(t, hist, 1)
	assert.Equal(t, user, hist[0].DeployedBy)
	assert.False(t, hist[0].IsRollback)
}

func TestActivate_RollbackHistoryCarriesFromAndTo(t *testing.T) {
	s := fixture(t, 3)
	mustActivate(t, s, 3)
	mustActivate(t, s, 1)

	var hist []store.DeploymentHistoryEntry
	require.NoError(t, s.Begin(context.Background(), func(tx store.Tx) error {
		var err error
		hist, err = tx.ListDeploymentHistory(key(), res, 4)
		return err
	}))

	require.Len(t, hist, 1)
	assert.True(t, hist[0].IsRollback)
	assert.Equal(t, uint32(3), hist[0].RollbackFrom)
	assert.Equal(t, uint32(1), hist[0].RollbackTo)
}

// TestActivate_IsAtomicWithinItsTransaction — a rollback appends a version,
// moves the pointer and writes history. A caller that aborts afterwards (a
// Gatekeeper rejection, in the real handler) must leave none of it behind.
func TestActivate_IsAtomicWithinItsTransaction(t *testing.T) {
	s := fixture(t, 3)
	mustActivate(t, s, 3)

	abort := fmt.Errorf("gatekeeper rejected the rolled-back content")
	err := s.Begin(context.Background(), func(tx store.Tx) error {
		if _, err := deploy.Activate(tx, key(), res, 1, user); err != nil {
			return err
		}
		return abort
	})
	require.ErrorIs(t, err, abort)

	active, latest := state(t, s)
	assert.Equal(t, uint32(3), active, "the pointer move must be rolled back")
	assert.Equal(t, uint32(3), latest, "the appended rollback version must be rolled back")
}
