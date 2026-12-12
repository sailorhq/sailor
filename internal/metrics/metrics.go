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

// Package metrics is a minimal, dependency-free Prometheus text exposer.
//
// Sailor's metrics surface is a handful of gauges and counters, not a
// service worth a client library and its dependency tree for. The text
// format this package writes (`# HELP`, `# TYPE`, `name value` lines,
// sorted) is a strict subset of the real exposition format, which
// Prometheus parses the same as output from client_golang.
package metrics

import (
	"fmt"
	"io"
	"math"
	"sort"
	"sync"
	"sync/atomic"
)

// Gauge is a value that can go up or down.
type Gauge struct {
	bits atomic.Uint64
}

// Set replaces the gauge's current value.
func (g *Gauge) Set(v float64) {
	g.bits.Store(math.Float64bits(v))
}

// Value returns the gauge's current value.
func (g *Gauge) Value() float64 {
	return math.Float64frombits(g.bits.Load())
}

// Counter is a value that only ever increases.
type Counter struct {
	bits atomic.Uint64
}

// Inc adds 1.
func (c *Counter) Inc() { c.Add(1) }

// Add adds delta. A negative delta is ignored -- a counter that could go
// down would not be a counter, and silently clamping is less surprising
// than a panic for what is, in practice, always a caller's arithmetic bug.
func (c *Counter) Add(delta float64) {
	if delta < 0 {
		return
	}
	for {
		old := c.bits.Load()
		next := math.Float64bits(math.Float64frombits(old) + delta)
		if c.bits.CompareAndSwap(old, next) {
			return
		}
	}
}

// Value returns the counter's current total.
func (c *Counter) Value() float64 {
	return math.Float64frombits(c.bits.Load())
}

type metricKind int

const (
	kindGauge metricKind = iota
	kindCounter
)

type entry struct {
	name string
	help string
	kind metricKind
	g    *Gauge
	c    *Counter
}

// Registry holds every metric Sailor exposes. The zero value is not usable;
// construct one with NewRegistry.
type Registry struct {
	mu      sync.Mutex
	entries map[string]*entry
}

// NewRegistry builds an empty Registry.
func NewRegistry() *Registry {
	return &Registry{entries: map[string]*entry{}}
}

// Gauge returns the named gauge, creating it on first use. A second call
// with the same name returns the SAME metric rather than a fresh one --
// callers are expected to fetch a metric once at startup and hold onto it,
// but doing so twice (e.g. from two call sites) must not silently split a
// counter's history across two independent values.
func (r *Registry) Gauge(name, help string) *Gauge {
	r.mu.Lock()
	defer r.mu.Unlock()
	e, ok := r.entries[name]
	if !ok {
		e = &entry{name: name, help: help, kind: kindGauge, g: &Gauge{}}
		r.entries[name] = e
	}
	return e.g
}

// Counter returns the named counter, creating it on first use. See Gauge's
// doc for the same-name guarantee.
func (r *Registry) Counter(name, help string) *Counter {
	r.mu.Lock()
	defer r.mu.Unlock()
	e, ok := r.entries[name]
	if !ok {
		e = &entry{name: name, help: help, kind: kindCounter, c: &Counter{}}
		r.entries[name] = e
	}
	return e.c
}

// WriteText writes every registered metric in Prometheus text exposition
// format, sorted by name so the output is deterministic across requests
// rather than following Go's randomised map iteration order.
func (r *Registry) WriteText(w io.Writer) error {
	r.mu.Lock()
	names := make([]string, 0, len(r.entries))
	for name := range r.entries {
		names = append(names, name)
	}
	entries := r.entries
	r.mu.Unlock()

	sort.Strings(names)

	for _, name := range names {
		e := entries[name]
		typeName := "gauge"
		var value float64
		if e.kind == kindCounter {
			typeName = "counter"
			value = e.c.Value()
		} else {
			value = e.g.Value()
		}

		if e.help != "" {
			if _, err := fmt.Fprintf(w, "# HELP %s %s\n", e.name, e.help); err != nil {
				return err
			}
		}
		if _, err := fmt.Fprintf(w, "# TYPE %s %s\n", e.name, typeName); err != nil {
			return err
		}
		if _, err := fmt.Fprintf(w, "%s %v\n", e.name, value); err != nil {
			return err
		}
	}
	return nil
}
