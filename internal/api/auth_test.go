package api

import (
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
)

// ---------------------------------------------------------------------------
// validateRBAC
// ---------------------------------------------------------------------------

// TestValidateRBAC_IsOrNotAnd documents the semantics a reader will almost
// certainly guess wrong.
//
// A route declaring Permissions: [super:*, create_proj] is satisfied by
// EITHER, not both. That is what lets the bootstrap admin (super:*) and an
// ordinary project creator (create_proj) share one route.
func TestValidateRBAC_IsOrNotAnd(t *testing.T) {
	claims := jwt.MapClaims{"permissions": []any{"create_proj"}}

	assert.True(t, validateRBAC(claims, "permissions", []string{"super:*", "create_proj"}),
		"matching any one of the required permissions is enough")
	assert.False(t, validateRBAC(claims, "permissions", []string{"super:*", "deploy"}),
		"matching none of them is a rejection")
}

// TestValidateRBAC_IsExactMatchWithNoWildcardExpansion is the behaviour that
// makes the bootstrap admin unable to create a resource.
//
// "super:*" looks like a wildcard and is not treated as one: it is compared
// as a literal string. A route asking for create_res is NOT satisfied by it,
// and a route asking for the "user" role is NOT satisfied by "admin".
func TestValidateRBAC_IsExactMatchWithNoWildcardExpansion(t *testing.T) {
	admin := jwt.MapClaims{
		"roles":       []any{"admin"},
		"permissions": []any{"super:*"},
	}

	assert.False(t, validateRBAC(admin, "permissions", []string{"create_res"}),
		"super:* grants nothing by itself; it is a literal, not a wildcard")
	assert.False(t, validateRBAC(admin, "roles", []string{"user"}),
		"the admin role does not imply the user role")
}

// TestValidateRBAC_NoRequirementAlwaysPasses — an empty constraint means the
// route asks for nothing, not that it asks for the impossible.
func TestValidateRBAC_NoRequirementAlwaysPasses(t *testing.T) {
	assert.True(t, validateRBAC(jwt.MapClaims{}, "roles", nil))
	assert.True(t, validateRBAC(jwt.MapClaims{}, "roles", []string{}))
}

func TestValidateRBAC_MissingOrMalformedClaimIsRejected(t *testing.T) {
	assert.False(t, validateRBAC(jwt.MapClaims{}, "roles", []string{"user"}),
		"an absent claim cannot satisfy a requirement")
	assert.False(t, validateRBAC(jwt.MapClaims{"roles": "user"}, "roles", []string{"user"}),
		"a string where an array belongs is malformed, not a match")
}

// TestValidateRBAC_NonStringEntriesAreSkippedNotFatal — claims arrive from
// JSON as []any, and a malformed entry must not panic the request.
func TestValidateRBAC_NonStringEntriesAreSkippedNotFatal(t *testing.T) {
	claims := jwt.MapClaims{"roles": []any{42, "user"}}
	assert.True(t, validateRBAC(claims, "roles", []string{"user"}),
		"a junk entry alongside a valid one must not prevent the match")

	claims = jwt.MapClaims{"roles": []any{42, true}}
	assert.False(t, validateRBAC(claims, "roles", []string{"user"}))
}

// ---------------------------------------------------------------------------
// isProjectAllowed
// ---------------------------------------------------------------------------

func TestIsProjectAllowed(t *testing.T) {
	tests := []struct {
		name        string
		allowedApps []any
		projectKey  string
		ns          string
		want        bool
		why         string
	}{
		{
			name:        "exact project key",
			allowedApps: []any{"payments_checkout"},
			projectKey:  "payments_checkout", ns: "payments",
			want: true,
			why:  "the common grant is one specific project",
		},
		{
			name:        "different project is refused",
			allowedApps: []any{"payments_checkout"},
			projectKey:  "payments_refunds", ns: "payments",
			want: false,
			why:  "an exact grant must not leak to a sibling app",
		},
		{
			name:        "wildcard matches the project key prefix",
			allowedApps: []any{"payments-*"},
			projectKey:  "payments-india_checkout", ns: "payments-india",
			want: true,
		},
		{
			name:        "wildcard matches the bare namespace",
			allowedApps: []any{"payments-*"},
			projectKey:  "payments_checkout", ns: "payments",
			want: true,
			why: "a grant of '<ns>-*' still covers the bare namespace itself; " +
				"the project key uses '_' so a prefix match on 'payments-' alone would miss it",
		},
		{
			name:        "no grants at all",
			allowedApps: nil,
			projectKey:  "payments_checkout", ns: "payments",
			want: false,
			why:  "an absent allowed_apps claim grants nothing",
		},
		{
			name:        "unrelated wildcard",
			allowedApps: []any{"discovery-*"},
			projectKey:  "payments_checkout", ns: "payments",
			want: false,
		},
		{
			name:        "non-string entries are skipped",
			allowedApps: []any{42, "payments_checkout"},
			projectKey:  "payments_checkout", ns: "payments",
			want: true,
			why:  "a junk entry must not prevent a valid grant from matching",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			claims := jwt.MapClaims{}
			if tc.allowedApps != nil {
				claims["allowed_apps"] = tc.allowedApps
			}
			got := isProjectAllowed(claims, tc.projectKey, tc.ns)
			assert.Equal(t, tc.want, got, tc.why)
		})
	}
}

// TestIsProjectAllowed_OnlyAStarMakesItAPrefixMatch pins the distinction
// between the two matching modes.
//
// With a trailing "*" the entry is a genuine prefix pattern. WITHOUT one it
// is compared exactly, so a grant of "payments" does NOT quietly extend to
// every project whose key starts with those letters. Getting this backwards
// would turn narrow grants into broad ones.
func TestIsProjectAllowed_OnlyAStarMakesItAPrefixMatch(t *testing.T) {
	withStar := jwt.MapClaims{"allowed_apps": []any{"payments-*"}}
	assert.True(t, isProjectAllowed(withStar, "payments-india_checkout", "payments-india"),
		"a trailing star makes the entry a prefix pattern")

	withoutStar := jwt.MapClaims{"allowed_apps": []any{"payments"}}
	assert.False(t, isProjectAllowed(withoutStar, "payments_checkout", "payments"),
		"without a star the entry must match the project key exactly; prefix-matching "+
			"here would silently widen every narrow grant")
}

// ---------------------------------------------------------------------------
// token parsing
// ---------------------------------------------------------------------------

func testSettings() Settings {
	return Settings{
		AccessKey: "sailor-access-key",
		SecretKey: "secret-key",
		TokenKey:  "token-signing-key",
	}
}

func signToken(t *testing.T, claims jwt.MapClaims, key string) string {
	t.Helper()
	tok := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	s, err := tok.SignedString([]byte(key))
	assert.NoError(t, err)
	return s
}

func humanClaims() jwt.MapClaims {
	return jwt.MapClaims{
		"iss":          "sailor",
		"sub":          "sailor-basic",
		"aud":          "sailor",
		"exp":          time.Now().Add(time.Hour).Unix(),
		"iat":          time.Now().Unix(),
		"email":        "dev@sailor.local",
		"roles":        []any{"user"},
		"permissions":  []any{"create_res", "create_dep", "deploy"},
		"allowed_apps": []any{"payments_checkout"},
		"access_key":   "sailor-access-key",
	}
}

// TestParseToken_RejectsANonHMACAlgorithm is the alg-confusion guard. Without
// the explicit method check, a token signed with "none" — or with an
// asymmetric algorithm whose public key is guessable — would be accepted.
func TestParseToken_RejectsANonHMACAlgorithm(t *testing.T) {
	tok := jwt.NewWithClaims(jwt.SigningMethodNone, humanClaims())
	s, err := tok.SignedString(jwt.UnsafeAllowNoneSignatureType)
	assert.NoError(t, err)

	_, err = parseToken(s, testSettings())
	assert.Error(t, err, "an unsigned token must never be accepted")
}

func TestParseToken_RejectsAWrongSigningKey(t *testing.T) {
	s := signToken(t, humanClaims(), "a-different-key")
	_, err := parseToken(s, testSettings())
	assert.Error(t, err)
}

func TestParseToken_RejectsAnExpiredToken(t *testing.T) {
	claims := humanClaims()
	claims["exp"] = time.Now().Add(-time.Hour).Unix()

	_, err := parseToken(signToken(t, claims, testSettings().TokenKey), testSettings())
	assert.Error(t, err, "expiry is enforced by the parser")
}

func TestParseToken_AcceptsAValidToken(t *testing.T) {
	claims, err := parseToken(signToken(t, humanClaims(), testSettings().TokenKey), testSettings())
	assert.NoError(t, err)
	assert.Equal(t, "dev@sailor.local", claims["email"])
}

// ---------------------------------------------------------------------------
// claim checks
// ---------------------------------------------------------------------------

// TestCheckIssuer_RejectsAForeignIssuer — a token signed with the same key by
// some other system is cryptographically valid and still must not be honoured.
func TestCheckIssuer_RejectsAForeignIssuer(t *testing.T) {
	assert.NoError(t, checkIssuer(jwt.MapClaims{"iss": "sailor"}))
	assert.Error(t, checkIssuer(jwt.MapClaims{"iss": "someone-else"}))
	assert.Error(t, checkIssuer(jwt.MapClaims{}), "an absent issuer is not trusted")
}

// TestCheckAccessKey_OnlyAppliesWhenTheClaimIsPresent captures a subtlety: app
// tokens deliberately carry NO access_key claim, because embedding it would
// hand out the instance's master key in a base64-decodable payload. So the
// check is "if present, it must match" rather than "must be present".
func TestCheckAccessKey_OnlyAppliesWhenTheClaimIsPresent(t *testing.T) {
	s := testSettings()

	assert.NoError(t, checkAccessKey(jwt.MapClaims{"access_key": s.AccessKey}, s))
	assert.Error(t, checkAccessKey(jwt.MapClaims{"access_key": "someone-elses-key"}, s))
	assert.NoError(t, checkAccessKey(jwt.MapClaims{}, s),
		"an app token carries no access_key and must still be accepted here")
}

func TestIsAppToken(t *testing.T) {
	assert.True(t, isAppToken(jwt.MapClaims{"sub": "sailor-app"}))
	assert.False(t, isAppToken(jwt.MapClaims{"sub": "sailor-basic"}))
	assert.False(t, isAppToken(jwt.MapClaims{}))
}

// TestEmailFrom_ToleratesAnAbsentClaim — app tokens carry no email, and a
// plain type assertion here would panic on every app-token request.
func TestEmailFrom_ToleratesAnAbsentClaim(t *testing.T) {
	assert.Equal(t, "dev@sailor.local", emailFrom(jwt.MapClaims{"email": "dev@sailor.local"}))
	assert.Equal(t, "", emailFrom(jwt.MapClaims{}), "must not panic on an app token")
	assert.Equal(t, "", emailFrom(jwt.MapClaims{"email": 42}))
}
