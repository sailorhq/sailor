package reconcile_test

import (
	"context"
	"testing"

	"github.com/sailorhq/sailor/internal/reconcile"
	"github.com/sailorhq/sailor/internal/store/pgtest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Each TryAcquireLease call pulls its own connection out of the pool, which
// Postgres sees as its own session -- exactly what two separate reconciler
// replicas pointed at the same database would look like, without needing a
// second pool.

func TestTryAcquireLease_SecondAttemptIsRefused(t *testing.T) {
	pool := pgtest.NewPool(t)
	ctx := context.Background()

	first, ok, err := reconcile.TryAcquireLease(ctx, pool)
	require.NoError(t, err)
	require.True(t, ok, "the first attempt against an uncontended lock must succeed")
	defer first.Release(ctx)

	_, ok, err = reconcile.TryAcquireLease(ctx, pool)
	require.NoError(t, err)
	assert.False(t, ok, "a second attempt while the first still holds the lock must be refused, not error")
}

func TestTryAcquireLease_AvailableAfterRelease(t *testing.T) {
	pool := pgtest.NewPool(t)
	ctx := context.Background()

	first, ok, err := reconcile.TryAcquireLease(ctx, pool)
	require.NoError(t, err)
	require.True(t, ok)
	first.Release(ctx)

	second, ok, err := reconcile.TryAcquireLease(ctx, pool)
	require.NoError(t, err)
	require.True(t, ok, "the lock must be acquirable again once released")
	second.Release(ctx)
}

func TestLease_StillHeldIsTrueWhileHeld(t *testing.T) {
	pool := pgtest.NewPool(t)
	ctx := context.Background()

	lease, ok, err := reconcile.TryAcquireLease(ctx, pool)
	require.NoError(t, err)
	require.True(t, ok)
	defer lease.Release(ctx)

	assert.True(t, lease.StillHeld(ctx))
}
