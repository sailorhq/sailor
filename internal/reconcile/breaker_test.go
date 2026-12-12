package reconcile_test

import (
	"testing"
	"time"

	"github.com/sailorhq/sailor/internal/reconcile"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBreaker_ClosedByDefault(t *testing.T) {
	b := reconcile.NewBreaker()
	assert.False(t, b.Open("k8s-mumbai"))
}

func TestBreaker_OpensAtThreshold(t *testing.T) {
	b := reconcile.NewBreaker()
	for i := 0; i < reconcile.BreakerThreshold-1; i++ {
		b.RecordFailure("k8s-mumbai")
		require.False(t, b.Open("k8s-mumbai"), "must stay closed below the threshold (failure %d)", i+1)
	}
	b.RecordFailure("k8s-mumbai")
	assert.True(t, b.Open("k8s-mumbai"), "must open exactly at the threshold")
}

func TestBreaker_SuccessClearsFailureCount(t *testing.T) {
	b := reconcile.NewBreaker()
	for i := 0; i < reconcile.BreakerThreshold-1; i++ {
		b.RecordFailure("k8s-mumbai")
	}
	b.RecordSuccess("k8s-mumbai")
	// One more failure, from a clean slate, must NOT open it -- the count
	// reset, rather than merely the open state.
	b.RecordFailure("k8s-mumbai")
	assert.False(t, b.Open("k8s-mumbai"))
}

func TestBreaker_OnlyTheFailingPlugOpens(t *testing.T) {
	b := reconcile.NewBreaker()
	for i := 0; i < reconcile.BreakerThreshold; i++ {
		b.RecordFailure("k8s-mumbai")
	}
	assert.True(t, b.Open("k8s-mumbai"))
	assert.False(t, b.Open("k8s-singapore"), "a different plug's breaker must be independent")
}

func TestBreaker_OpenEventuallyCloses(t *testing.T) {
	b := reconcile.NewBreaker()
	for i := 0; i < reconcile.BreakerThreshold; i++ {
		b.RecordFailure("k8s-mumbai")
	}
	require.True(t, b.Open("k8s-mumbai"))

	// Inject a fake clock far enough in the future that even the maximum
	// possible backoff (breakerMaxDelay, unexported but bounded well under
	// an hour) has elapsed.
	b.Now = func() time.Time { return time.Now().Add(2 * time.Hour) }
	assert.False(t, b.Open("k8s-mumbai"), "the breaker must close again once its backoff elapses")
}
