package api_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/sailorhq/sailor/internal/api/handlertest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// ---------------------------------------------------------------------------
// Basic login
// ---------------------------------------------------------------------------

func ctxBasicAuth(user, pass string) *fasthttp.RequestCtx {
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod(http.MethodPost)
	ctx.Request.Header.Set("x-user", user)
	ctx.Request.Header.Set("x-pass", pass)
	return ctx
}

// TestAuthBasic_CorrectCredentialsMintAToken proves the one thing that
// actually matters about this handler: the wire shape is a bare {"token":...}
// envelope, since that is what every other scenario's {{TOKEN}} placeholder
// stands in for.
func TestAuthBasic_CorrectCredentialsMintAToken(t *testing.T) {
	c := handlertest.NewCore(t)
	c.SeedUser(t, "dev@sailor.local", []string{"user"}, []string{"create_res"}, []string{"payments_checkout"})

	ctx := ctxBasicAuth("dev@sailor.local", "seeded")
	c.AuthBasicHandler(ctx)

	require.Equal(t, 200, ctx.Response.StatusCode())

	var out struct {
		Token string `json:"token"`
	}
	require.NoError(t, json.Unmarshal(ctx.Response.Body(), &out))
	assert.NotEmpty(t, out.Token)

	claims := handlertest.DecodeJWTPayload(t, out.Token)
	assert.Equal(t, "dev@sailor.local", claims["email"])
	assert.Equal(t, handlertest.TestAccessKey, claims["access_key"],
		"the minted token carries the instance master key as a claim -- "+
			"the key-distribution problem decision 6 replaces")
	assert.Equal(t, handlertest.TestSecretKey, claims["secret_key"])
}

func TestAuthBasic_WrongPasswordIsUnauthorized(t *testing.T) {
	c := handlertest.NewCore(t)
	c.SeedUser(t, "dev@sailor.local", []string{"user"}, nil, nil)

	ctx := ctxBasicAuth("dev@sailor.local", "not-the-password")
	c.AuthBasicHandler(ctx)

	assert.Equal(t, 401, ctx.Response.StatusCode())
}

func TestAuthBasic_UnknownUserIsUnauthorized(t *testing.T) {
	c := handlertest.NewCore(t)

	ctx := ctxBasicAuth("nobody@sailor.local", "anything")
	c.AuthBasicHandler(ctx)

	assert.Equal(t, 401, ctx.Response.StatusCode())
}

// ---------------------------------------------------------------------------
// OIDC token pickup
// ---------------------------------------------------------------------------

func ctxToken(fp, user string) *fasthttp.RequestCtx {
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod(http.MethodGet)
	uri := "/api/v1/auth/token"
	if fp != "" {
		uri += "?fp=" + fp
	}
	ctx.Request.SetRequestURI(uri)
	if user != "" {
		ctx.Request.Header.Set("x-user", user)
	}
	return ctx
}

// TestGetToken_ValidFingerprintReturnsAndClearsTheSession is the pickup's
// success path, which no scripted capture can reach: the only writer of
// Token/Fingerprint is the OIDC callback, and nothing short of a real
// identity provider can drive it. SeedUserWithOIDCSession is the one way to
// reach this state at all.
func TestGetToken_ValidFingerprintReturnsAndClearsTheSession(t *testing.T) {
	c := handlertest.NewCore(t)
	c.SeedUserWithOIDCSession(t, "dev@sailor.local", "live-session-token", "fp-abc")

	ctx := ctxToken("fp-abc", "dev@sailor.local")
	c.GetTokenHandler(ctx)

	require.Equal(t, 200, ctx.Response.StatusCode())

	var out struct {
		Token string `json:"token"`
	}
	require.NoError(t, json.Unmarshal(ctx.Response.Body(), &out))
	assert.Equal(t, "live-session-token", out.Token)

	u := c.ReadUser(t, "dev@sailor.local")
	assert.Empty(t, u.Token, "the stashed session must not be retrievable a second time")
	assert.Empty(t, u.Fingerprint)
}

func TestGetToken_MissingFingerprintIsBadRequest(t *testing.T) {
	c := handlertest.NewCore(t)

	ctx := ctxToken("", "")
	c.GetTokenHandler(ctx)

	assert.Equal(t, 400, ctx.Response.StatusCode())
}

func TestGetToken_MissingUserIsBadRequest(t *testing.T) {
	c := handlertest.NewCore(t)

	ctx := ctxToken("fp-abc", "")
	c.GetTokenHandler(ctx)

	assert.Equal(t, 400, ctx.Response.StatusCode())
}

// TestGetToken_MismatchedFingerprintFailsClosed is also what a user who never
// completed an OIDC login gets: Fingerprint defaults to "", which cannot
// equal a non-empty query value, so this path is reachable from a live
// server with no identity provider at all.
func TestGetToken_MismatchedFingerprintFailsClosed(t *testing.T) {
	c := handlertest.NewCore(t)
	c.SeedUser(t, "dev@sailor.local", []string{"user"}, nil, nil)

	ctx := ctxToken("fp-wrong", "dev@sailor.local")
	c.GetTokenHandler(ctx)

	// v0's own status code for this branch, preserved exactly: the handler
	// wraps the mismatch as a generic error and reports it as a 500, not the
	// 401/403 a reader would expect.
	assert.Equal(t, 500, ctx.Response.StatusCode())
}

// ---------------------------------------------------------------------------
// Password change
// ---------------------------------------------------------------------------

func ctxChangePassword(user, newPass string) *fasthttp.RequestCtx {
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod(http.MethodPost)
	ctx.Request.Header.Set("x-user", user)
	ctx.Request.Header.Set("x-pass", newPass)
	return ctx
}

// TestChangePassword_SuccessWritesNoBody pins v0's one genuinely unusual
// success response in this API: literally nothing written, which fasthttp
// serves as a bare 200 with an empty body. Every other handler in this
// package calls c.ok or writeJSON; this is the deliberate exception.
func TestChangePassword_SuccessWritesNoBody(t *testing.T) {
	c := handlertest.NewCore(t)
	c.SeedUser(t, "dev@sailor.local", []string{"user"}, nil, nil)

	ctx := ctxChangePassword("dev@sailor.local", "a-new-password")
	c.ChangePasswordHandler(ctx)

	assert.Equal(t, 200, ctx.Response.StatusCode())
	assert.Empty(t, ctx.Response.Body())
}

func TestChangePassword_TakesEffectImmediately(t *testing.T) {
	c := handlertest.NewCore(t)
	c.SeedUser(t, "dev@sailor.local", []string{"user"}, nil, nil)

	c.ChangePasswordHandler(ctxChangePassword("dev@sailor.local", "a-new-password"))

	loginOld := ctxBasicAuth("dev@sailor.local", "seeded")
	c.AuthBasicHandler(loginOld)
	assert.Equal(t, 401, loginOld.Response.StatusCode(),
		"the old password must no longer authenticate")

	loginNew := ctxBasicAuth("dev@sailor.local", "a-new-password")
	c.AuthBasicHandler(loginNew)
	assert.Equal(t, 200, loginNew.Response.StatusCode(),
		"and the new one must")
}

// TestChangePassword_NoOldPasswordCheck pins a real defect rather than
// quietly fixing it: anyone who passes this endpoint's RBAC gate can set ANY
// user's password with no proof they knew the previous one. Fixing it would
// be a wire change to what the endpoint requires, which is out of scope for
// reproducing v0's contract.
func TestChangePassword_NoOldPasswordCheck(t *testing.T) {
	c := handlertest.NewCore(t)
	c.SeedUser(t, "dev@sailor.local", []string{"user"}, nil, nil)

	ctx := ctxChangePassword("dev@sailor.local", "attacker-chosen-password")
	c.ChangePasswordHandler(ctx)

	assert.Equal(t, 200, ctx.Response.StatusCode(),
		"v0 never asks for the current password before overwriting it")
}

func TestChangePassword_UnknownUserFails(t *testing.T) {
	c := handlertest.NewCore(t)

	ctx := ctxChangePassword("nobody@sailor.local", "whatever")
	c.ChangePasswordHandler(ctx)

	assert.Equal(t, 500, ctx.Response.StatusCode())
}
