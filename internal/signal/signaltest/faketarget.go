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

package signaltest

import (
	"crypto/sha256"
	"encoding/hex"
	"sync"
)

// FakeTarget is a stand-in ConfigMap or S3 object: somewhere a fake plug
// actually writes, and actually reads back from.
//
// Its reason for existing is that Sailor's central claim — "what I published
// is what is live" — can only be tested against something whose contents can
// DISAGREE with what the plug reported. A mock that records calls cannot
// express that disagreement, because the recorded call IS the claim. Here the
// write and the report are separate events, so every interesting failure is
// constructible:
//
//   - WriteHook drops the write while the plug still acks: the exact shape of
//     the k8s nil-client bug (C2), and of a silently failing backend.
//   - Mutate rewrites the content after the fact: a hand-edit, another
//     controller, an admission webhook.
//   - Delete removes it: the target-deleted case the reconciler must catch.
//   - ReadHook fails the read-back while the content is fine: an unreachable
//     target, which must not be mistaken for a deleted one.
//
// Safe for concurrent use: fan-out tests write to several targets at once.
type FakeTarget struct {
	mu      sync.Mutex
	content []byte
	present bool
	version uint32
	owner   string

	// WriteHook runs before a write lands. Returning false drops the write
	// while letting the plug report whatever it likes — the central
	// "acked but did not write" case.
	WriteHook func(content []byte) bool

	// ReadHook runs before a read. Returning false makes the read fail,
	// which is a different thing from the object being absent.
	ReadHook func() bool

	writes int
	reads  int
}

// Write stores content unless WriteHook refuses it.
func (t *FakeTarget) Write(content []byte, version uint32, owner string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()

	t.writes++
	if t.WriteHook != nil && !t.WriteHook(content) {
		return false
	}

	t.content = append([]byte(nil), content...)
	t.present = true
	t.version = version
	t.owner = owner
	return true
}

// Read returns the stored content.
//
// The three return values are the three distinct answers a real read gives,
// and collapsing any two of them is how a false alarm or a missed one gets
// in: content+true+true is "here it is", false present with ok=true is
// "confirmed gone", and ok=false is "I could not look" — which says nothing
// about whether it is there.
func (t *FakeTarget) Read() (content []byte, present bool, ok bool) {
	t.mu.Lock()
	defer t.mu.Unlock()

	t.reads++
	if t.ReadHook != nil && !t.ReadHook() {
		return nil, false, false
	}
	if !t.present {
		return nil, false, true
	}
	return append([]byte(nil), t.content...), true, true
}

// Mutate changes the content behind the plug's back, as a human running
// kubectl edit would. owner is the field manager it now appears to belong to.
func (t *FakeTarget) Mutate(content []byte, owner string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.content = append([]byte(nil), content...)
	t.present = true
	t.owner = owner
}

// Delete removes the object.
func (t *FakeTarget) Delete() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.content = nil
	t.present = false
	t.owner = ""
}

// Owner returns the current field manager.
func (t *FakeTarget) Owner() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.owner
}

// Version returns the version last written.
func (t *FakeTarget) Version() uint32 {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.version
}

// Digest returns the sha256 of the stored content in the plug wire format,
// or "" when nothing is stored.
func (t *FakeTarget) Digest() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.present {
		return ""
	}
	sum := sha256.Sum256(t.content)
	return hex.EncodeToString(sum[:])
}

// Writes and Reads report attempt counts, including those a hook refused.
// Counting attempts rather than successes is what lets a test assert that a
// retry was idempotent — that it was tried again and correctly did nothing.
func (t *FakeTarget) Writes() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.writes
}

func (t *FakeTarget) Reads() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.reads
}
