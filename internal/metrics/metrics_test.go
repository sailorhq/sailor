package metrics_test

import (
	"strings"
	"sync"
	"testing"

	"github.com/sailorhq/sailor/internal/metrics"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRegistry_GaugeSetAndWrite(t *testing.T) {
	r := metrics.NewRegistry()
	g := r.Gauge("sailor_up", "1 if the process is serving")
	g.Set(1)

	var sb strings.Builder
	require.NoError(t, r.WriteText(&sb))

	out := sb.String()
	assert.Contains(t, out, "# HELP sailor_up 1 if the process is serving")
	assert.Contains(t, out, "# TYPE sailor_up gauge")
	assert.Contains(t, out, "sailor_up 1")
}

func TestRegistry_GaugeSetOverwritesPreviousValue(t *testing.T) {
	r := metrics.NewRegistry()
	g := r.Gauge("sailor_plugs_loaded", "number of plugs currently loaded")
	g.Set(3)
	g.Set(5)

	var sb strings.Builder
	require.NoError(t, r.WriteText(&sb))
	assert.Contains(t, sb.String(), "sailor_plugs_loaded 5")
	assert.NotContains(t, sb.String(), "sailor_plugs_loaded 3")
}

func TestRegistry_CounterIncrementsAndAdds(t *testing.T) {
	r := metrics.NewRegistry()
	c := r.Counter("sailor_reconcile_ticks_total", "total reconciler ticks run by this process")
	c.Inc()
	c.Inc()
	c.Add(3)

	var sb strings.Builder
	require.NoError(t, r.WriteText(&sb))
	assert.Contains(t, sb.String(), "sailor_reconcile_ticks_total 5")
}

func TestRegistry_CounterCannotGoNegative(t *testing.T) {
	r := metrics.NewRegistry()
	c := r.Counter("sailor_x", "")
	c.Add(5)
	c.Add(-2)

	var sb strings.Builder
	require.NoError(t, r.WriteText(&sb))
	assert.Contains(t, sb.String(), "sailor_x 5",
		"a counter's Add must not accept a negative delta -- it must only ever increase")
}

func TestRegistry_SameNameReturnsTheSameMetric(t *testing.T) {
	r := metrics.NewRegistry()
	a := r.Gauge("sailor_up", "1 if the process is serving")
	b := r.Gauge("sailor_up", "1 if the process is serving")
	a.Set(1)
	assert.Equal(t, float64(1), b.Value(), "registering the same name twice must return the same metric, not a new one")
}

func TestRegistry_WriteTextIsConcurrencySafe(t *testing.T) {
	r := metrics.NewRegistry()
	c := r.Counter("sailor_hits_total", "")

	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c.Inc()
			var sb strings.Builder
			_ = r.WriteText(&sb)
		}()
	}
	wg.Wait()

	assert.Equal(t, float64(100), c.Value())
}

func TestRegistry_OutputIsSortedByName(t *testing.T) {
	r := metrics.NewRegistry()
	r.Gauge("sailor_z", "").Set(1)
	r.Gauge("sailor_a", "").Set(1)

	var sb strings.Builder
	require.NoError(t, r.WriteText(&sb))

	out := sb.String()
	assert.Less(t, strings.Index(out, "sailor_a"), strings.Index(out, "sailor_z"),
		"output must be deterministically ordered, not map-iteration order")
}
