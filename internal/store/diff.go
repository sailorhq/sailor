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

package store

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"

	diffmod "github.com/sergi/go-diff/diffmatchpatch"
)

// Digest returns "sha256:<hex>" over content.
//
// Byte-exact by construction: two payloads that differ only in whitespace or
// key order digest differently, because for a config service the bytes ARE
// the contract.
func Digest(content []byte) string {
	sum := sha256.Sum256(content)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// MakeDiff produces a patch describing the change from prev to next.
//
// The result is descriptive, not load-bearing: nothing in Sailor reconstructs
// content by applying it. It exists so a reviewer can see what a version
// changed, and so VerifyDiff can self-check the differ on every write.
func MakeDiff(prev, next []byte) string {
	d := diffmod.New()
	diffs := d.DiffMain(string(prev), string(next), true)
	return d.PatchToText(d.PatchMake(string(prev), diffs))
}

// ApplyDiff applies a patch to prev and returns the result.
//
// Unlike v0, a patch that does not apply CLEANLY is an error.
// diff-match-patch is a fuzzy patcher designed for human text merge: given
// content the patch was not generated from, it applies whatever hunks it can
// match and reports the rest in a []bool. v0 wrote:
//
//	configJson, _ = differ.PatchApply(p, configJson)
//
// discarding that slice, so a partial application produced silently wrong
// config which was then served to every pod. Here any unapplied hunk fails
// the call.
func ApplyDiff(prev []byte, diff string) ([]byte, error) {
	d := diffmod.New()

	patches, err := d.PatchFromText(diff)
	if err != nil {
		return nil, fmt.Errorf("parsing patch: %w", err)
	}
	if len(patches) == 0 {
		// An empty patch is the identity transform: an unchanged redeploy.
		return append([]byte(nil), prev...), nil
	}

	result, applied := d.PatchApply(patches, string(prev))
	for i, ok := range applied {
		if !ok {
			return nil, fmt.Errorf("%w: hunk %d of %d did not apply",
				ErrDiffMismatch, i+1, len(applied))
		}
	}
	return []byte(result), nil
}

// VerifyDiff is the write-time integrity gate: it checks that applying diff
// to prev reproduces next exactly.
//
// A Store calls this on every CreateRelease. Because content is stored in
// full and never rebuilt from diffs, a failure here cannot corrupt what is
// served — it means the differ itself misbehaved, which is worth refusing the
// write over.
func VerifyDiff(prev, next []byte, diff string) error {
	got, err := ApplyDiff(prev, diff)
	if err != nil {
		return err
	}
	if !bytes.Equal(got, next) {
		return fmt.Errorf("%w: applying the diff produced %s, want %s",
			ErrDiffMismatch, Digest(got), Digest(next))
	}
	return nil
}
