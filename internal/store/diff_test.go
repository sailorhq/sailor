package store

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDigest_IsStableAndPrefixed(t *testing.T) {
	d := Digest([]byte(`{"a":1}`))
	assert.True(t, strings.HasPrefix(d, "sha256:"), "digests are self-describing: %q", d)
	assert.Len(t, d, len("sha256:")+64)
	assert.Equal(t, d, Digest([]byte(`{"a":1}`)), "the same bytes must always digest the same")
}

func TestDigest_DistinguishesWhitespace(t *testing.T) {
	// The whole point of materialised content is that the bytes are the
	// contract. A digest that ignored formatting would let a re-encode pass
	// as unchanged.
	assert.NotEqual(t, Digest([]byte(`{"a":1}`)), Digest([]byte(`{ "a": 1 }`)))
	assert.NotEqual(t, Digest([]byte(`x`)), Digest([]byte("x\n")))
}

func TestDigest_EmptyIsNotTheZeroString(t *testing.T) {
	assert.NotEmpty(t, Digest(nil), "empty content still has a digest; absent content has none")
}

// TestMakeAndApplyDiff_RoundTrips is the property the integrity gate rests on.
func TestMakeAndApplyDiff_RoundTrips(t *testing.T) {
	cases := map[string][2]string{
		"first version":  {"", `{"replicas":"3"}`},
		"small edit":     {`{"replicas":"3"}`, `{"replicas":"5"}`},
		"grow":           {`{"a":1}`, `{"a":1,"b":2,"c":3}`},
		"shrink":         {`{"a":1,"b":2,"c":3}`, `{"a":1}`},
		"whitespace":     {`{"a":1}`, "{\n  \"a\": 1\n}"},
		"complete swap":  {`alpha`, `omega`},
		"to empty":       {`{"a":1}`, ``},
		"multiline yaml": {"a: 1\nb: 2\n", "a: 1\nb: 3\nc: 4\n"},
		"unicode":        {"naïve", "naïveté — ✓"},
	}

	for name, io := range cases {
		t.Run(name, func(t *testing.T) {
			prev, next := []byte(io[0]), []byte(io[1])

			diff := MakeDiff(prev, next)
			got, err := ApplyDiff(prev, diff)
			require.NoError(t, err)
			assert.Equal(t, next, got, "applying the diff to prev must reproduce next exactly")
		})
	}
}

// TestApplyDiff_DetectsAPartiallyAppliedPatch is the regression that v0's
// silent corruption came from.
//
// diff-match-patch is a FUZZY patcher: applied against content it was not
// generated from, it applies what hunks it can and reports the rest as failed
// in a []bool. v0 discarded that slice, so a partial application produced
// silently wrong config. ApplyDiff must treat any failed hunk as an error.
func TestApplyDiff_DetectsAPartiallyAppliedPatch(t *testing.T) {
	prev := []byte("line one\nline two\nline three\nline four\nline five\n")
	next := []byte("line one\nline TWO\nline three\nline four\nline FIVE\n")
	diff := MakeDiff(prev, next)

	// Apply the patch to content it was never generated from.
	wrong := []byte("totally different content that shares nothing\n")

	_, err := ApplyDiff(wrong, diff)
	require.Error(t, err, "a patch that does not fully apply must be an error, never a "+
		"best-effort result -- this is exactly how v0 corrupted config silently")
}

func TestApplyDiff_RejectsMalformedPatchText(t *testing.T) {
	_, err := ApplyDiff([]byte("anything"), "@@ this is not a patch @@")
	require.Error(t, err, "an unparseable patch must fail loudly")
}

func TestApplyDiff_EmptyDiffIsIdentity(t *testing.T) {
	prev := []byte(`{"a":1}`)
	got, err := ApplyDiff(prev, MakeDiff(prev, prev))
	require.NoError(t, err)
	assert.Equal(t, prev, got, "an unchanged redeploy produces an empty diff and identical content")
}

// TestVerifyDiff_IsTheWriteTimeGate exercises the helper a Store calls on
// every CreateRelease.
func TestVerifyDiff_IsTheWriteTimeGate(t *testing.T) {
	prev := []byte(`{"a":1}`)
	next := []byte(`{"a":2}`)

	require.NoError(t, VerifyDiff(prev, next, MakeDiff(prev, next)),
		"a diff this package produced must always verify")

	err := VerifyDiff(prev, next, MakeDiff(prev, []byte(`{"a":999}`)))
	require.Error(t, err, "a diff that reproduces the wrong content must be rejected")
	assert.ErrorIs(t, err, ErrDiffMismatch)
}
