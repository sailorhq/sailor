package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/sailorhq/sailor/internal/api"
	"github.com/sailorhq/sailor/internal/api/handlertest"
	"github.com/sailorhq/sailor/internal/store"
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

func TestAuthBasic_CorrectCredentialsMintOpaqueToken(t *testing.T) {
	c := handlertest.NewCore(t)
	c.SeedUser(t, "dev@sailor.local", []string{"user"}, []string{"create_res"}, []string{"payments_checkout"})

	ctx := ctxBasicAuth("dev@sailor.local", "seeded")
	c.AuthBasicHandler(ctx)

	require.Equal(t, 200, ctx.Response.StatusCode())

	var out struct {
		Token     string `json:"token"`
		ExpiresAt string `json:"expires_at"`
	}
	require.NoError(t, json.Unmarshal(ctx.Response.Body(), &out))
	assert.True(t, strings.HasPrefix(out.Token, api.TokenPrefixUser),
		"login must mint an opaque slr_usr_ token, not a JWT")
	assert.NotEmpty(t, out.ExpiresAt)
	_, err := time.Parse(time.RFC3339, out.ExpiresAt)
	assert.NoError(t, err)

	// Verify only the SHA-256 hash is stored in auth_token.
	require.NoError(t, c.Store.Begin(context.Background(), func(tx store.Tx) error {
		tok, err := tx.GetAuthTokenByHash(api.HashToken(out.Token))
		require.NoError(t, err)
		assert.Equal(t, store.AuthTokenUser, tok.Kind)
		assert.Equal(t, "dev@sailor.local", tok.UserEmail)
		assert.False(t, tok.Revoked)
		return nil
	}))
}

func TestAuthBasic_LegacySHA256PasswordUpgradesToArgon2idOnLogin(t *testing.T) {
	c := handlertest.NewCore(t)
	c.SeedLegacySHA256User(t, "legacy@sailor.local", "old-sha256-pass", []string{"user"}, nil, nil)

	ctx := ctxBasicAuth("legacy@sailor.local", "old-sha256-pass")
	c.AuthBasicHandler(ctx)
	require.Equal(t, 200, ctx.Response.StatusCode())

	u := c.ReadUser(t, "legacy@sailor.local")
	assert.True(t, strings.HasPrefix(u.PasswordArgon2, "$argon2id$"),
		"successful legacy login must transparently upgrade to Argon2id")
	assert.Equal(t, [32]byte{}, u.PasswordHash,
		"legacy unsalted SHA-256 hash must be cleared after upgrade")

	// Second login works against the upgraded Argon2id hash.
	ctx2 := ctxBasicAuth("legacy@sailor.local", "old-sha256-pass")
	c.AuthBasicHandler(ctx2)
	assert.Equal(t, 200, ctx2.Response.StatusCode())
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
// Password change
// ---------------------------------------------------------------------------

func ctxChangePassword(user, oldPass, newPass string, principal *api.AuthPrincipal) *fasthttp.RequestCtx {
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod(http.MethodPost)
	ctx.Request.Header.Set("x-user", user)
	ctx.Request.Header.Set("x-pass", newPass)
	if oldPass != "" {
		ctx.Request.Header.Set("x-old-pass", oldPass)
	}
	if principal != nil {
		ctx.SetUserValue(api.PrincipalUserValue, principal)
	}
	return ctx
}

func TestChangePassword_AdminResetWritesNoBodyAndRevokesSessions(t *testing.T) {
	c := handlertest.NewCore(t)
	c.SeedUser(t, "dev@sailor.local", []string{"user"}, nil, nil)
	_, rawTok := c.SeedUserToken(t, "dev@sailor.local", time.Now().Add(time.Hour))

	ctx := ctxChangePassword("dev@sailor.local", "", "a-new-password", handlertest.DefaultTestPrincipal())
	c.ChangePasswordHandler(ctx)

	assert.Equal(t, 200, ctx.Response.StatusCode())
	assert.Empty(t, ctx.Response.Body())

	// Old session token must be revoked.
	require.NoError(t, c.Store.Begin(context.Background(), func(tx store.Tx) error {
		tok, err := tx.GetAuthTokenByHash(api.HashToken(rawTok))
		require.NoError(t, err)
		assert.True(t, tok.Revoked, "password change must revoke existing user sessions")
		return nil
	}))
}

func TestChangePassword_TakesEffectImmediately(t *testing.T) {
	c := handlertest.NewCore(t)
	c.SeedUser(t, "dev@sailor.local", []string{"user"}, nil, nil)

	c.ChangePasswordHandler(ctxChangePassword("dev@sailor.local", "", "a-new-password", handlertest.DefaultTestPrincipal()))

	loginOld := ctxBasicAuth("dev@sailor.local", "seeded")
	c.AuthBasicHandler(loginOld)
	assert.Equal(t, 401, loginOld.Response.StatusCode())

	loginNew := ctxBasicAuth("dev@sailor.local", "a-new-password")
	c.AuthBasicHandler(loginNew)
	assert.Equal(t, 200, loginNew.Response.StatusCode())
}

func TestChangePassword_SelfServiceRequiresValidOldPassword(t *testing.T) {
	c := handlertest.NewCore(t)
	c.SeedUser(t, "dev@sailor.local", []string{"user"}, nil, nil)
	c.SeedUser(t, "other@sailor.local", []string{"user"}, nil, nil)

	selfPrincipal := &api.AuthPrincipal{
		Kind:  store.AuthTokenUser,
		Email: "dev@sailor.local",
		Roles: []string{api.RoleUser},
	}

	// Non-admin changing someone else's password -> 403.
	otherCtx := ctxChangePassword("other@sailor.local", "seeded", "new-password-123", selfPrincipal)
	c.ChangePasswordHandler(otherCtx)
	assert.Equal(t, 403, otherCtx.Response.StatusCode())

	// Missing x-old-pass -> 400.
	noOldCtx := ctxChangePassword("dev@sailor.local", "", "new-password-123", selfPrincipal)
	c.ChangePasswordHandler(noOldCtx)
	assert.Equal(t, 400, noOldCtx.Response.StatusCode())

	// Wrong x-old-pass -> 401.
	wrongOldCtx := ctxChangePassword("dev@sailor.local", "wrong", "new-password-123", selfPrincipal)
	c.ChangePasswordHandler(wrongOldCtx)
	assert.Equal(t, 401, wrongOldCtx.Response.StatusCode())

	// Correct x-old-pass -> 200.
	okCtx := ctxChangePassword("dev@sailor.local", "seeded", "new-password-123", selfPrincipal)
	c.ChangePasswordHandler(okCtx)
	assert.Equal(t, 200, okCtx.Response.StatusCode())
}

func TestChangePassword_UnknownUserFails(t *testing.T) {
	c := handlertest.NewCore(t)

	ctx := ctxChangePassword("nobody@sailor.local", "", "whatever-new-pass", handlertest.DefaultTestPrincipal())
	c.ChangePasswordHandler(ctx)

	assert.Equal(t, 500, ctx.Response.StatusCode())
}
