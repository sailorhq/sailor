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
	"math/rand"
	"sync"
	"time"
)

// BreakerThreshold is how many consecutive TRANSPORT failures (not "the
// object is missing", which is a successful observation of a bad state) open
// a plug's breaker.
const BreakerThreshold = 5

// Backoff bounds. Full jitter -- a uniform random delay in [0, cap) rather
// than cap itself -- so that after an outage clears, the thousands of
// targets behind one plug do not all retry in the same instant.
const (
	breakerBaseDelay = 10 * time.Second
	breakerMaxDelay  = 10 * time.Minute
)

// Breaker tracks per-plug transport-failure state in memory. It is
// deliberately NOT persisted: a restart resetting it to closed is the right
// default (a crash loop should not have the side effect of back-off state
// surviving in a database row this package then has to reconcile with its
// own restart).
type Breaker struct {
	mu        sync.Mutex
	failures  map[string]int
	openUntil map[string]time.Time

	// Now and Rand are injectable for tests, mirroring signal.PlugManager's
	// own Now field. Nil is never valid once NewBreaker has run.
	Now  func() time.Time
	Rand func() float64
}

// NewBreaker builds a Breaker with a real clock and real randomness.
func NewBreaker() *Breaker {
	return &Breaker{
		failures:  map[string]int{},
		openUntil: map[string]time.Time{},
		Now:       time.Now,
		Rand:      rand.Float64,
	}
}

// Open reports whether plug's breaker is currently open -- the caller should
// skip observing through it entirely while this is true.
func (b *Breaker) Open(plug string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	until, ok := b.openUntil[plug]
	if !ok {
		return false
	}
	return b.Now().Before(until)
}

// RecordFailure registers one transport failure for plug. Past
// BreakerThreshold consecutive failures, the breaker opens for a full-jitter
// delay that grows with the (capped) failure count.
func (b *Breaker) RecordFailure(plug string) {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.failures[plug]++
	if b.failures[plug] < BreakerThreshold {
		return
	}

	// Cap the exponent so the delay cannot grow past breakerMaxDelay no
	// matter how long the outage runs.
	shift := b.failures[plug] - BreakerThreshold
	const maxShift = 6 // 2^6 * base already exceeds breakerMaxDelay below
	if shift > maxShift {
		shift = maxShift
	}
	ceiling := breakerBaseDelay * time.Duration(int64(1)<<uint(shift))
	if ceiling > breakerMaxDelay {
		ceiling = breakerMaxDelay
	}

	delay := time.Duration(b.Rand() * float64(ceiling))
	b.openUntil[plug] = b.Now().Add(delay)
}

// RecordSuccess clears plug's failure count. ANY successful observation
// does this, including one that found the target absent or drifted --
// those are successful observations of a bad STATE, not a transport
// failure, and must not be confused with one.
func (b *Breaker) RecordSuccess(plug string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.failures, plug)
	delete(b.openUntil, plug)
}
