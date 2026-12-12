package api

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/sailorhq/sailor/internal/store"
	"github.com/sailorhq/sailor/internal/store/memstore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
	"go.uber.org/zap/zaptest"
)

// ---------------------------------------------------------------------------
// validateRBAC
// ---------------------------------------------------------------------------

func TestValidateRBAC_IsOrNotAnd(t *testing.T) {
	perms := []string{"create_proj"}

	assert.True(t, validateRBAC(perms, []string{"super:*", "create_proj"}),
		"matching any one of the required permissions is enough")
	assert.False(t, validateRBAC(perms, []string{"super:*", "deploy"}),
		"matching none of them is a rejection")
}

func TestValidateRBAC_IsExactMatchWithNoWildcardExpansion(t *testing.T) {
	assert.False(t, validateRBAC([]string{"super:*"}, []string{"create_res"}),
		"super:* grants nothing by itself; it is a literal, not a wildcard")
	assert.False(t, validateRBAC([]string{"admin"}, []string{"user"}),
		"the admin role does not imply the user role")
}

func TestValidateRBAC_NoRequirementAlwaysPasses(t *testing.T) {
	assert.True(t, validateRBAC(nil, nil))
	assert.True(t, validateRBAC(nil, []string{}))
}

func TestValidateRBAC_EmptyHeldIsRejected(t *testing.T) {
	assert.False(t, validateRBAC(nil, []string{"user"}))
	assert.False(t, validateRBAC([]string{}, []string{"user"}))
}

// ---------------------------------------------------------------------------
// isProjectAllowed
// ---------------------------------------------------------------------------

func TestIsProjectAllowed(t *testing.T) {
	tests := []struct {
		name        string
		allowedApps []string
		projectKey  string
		ns          string
		want        bool
	}{
		{
			name:        "exact project key",
			allowedApps: []string{"payments_checkout"},
			projectKey:  "payments_checkout", ns: "payments",
			want: true,
		},
		{
			name:        "different project is refused",
			allowedApps: []string{"payments_checkout"},
			projectKey:  "payments_refunds", ns: "payments",
			want: false,
		},
		{
			name:        "wildcard matches the project key prefix",
			allowedApps: []string{"payments-*"},
			projectKey:  "payments-india_checkout", ns: "payments-india",
			want: true,
		},
		{
			name:        "wildcard matches the bare namespace",
			allowedApps: []string{"payments-*"},
			projectKey:  "payments_checkout", ns: "payments",
			want: true,
		},
		{
			name:        "no grants at all",
			allowedApps: nil,
			projectKey:  "payments_checkout", ns: "payments",
			want: false,
		},
		{
			name:        "unrelated wildcard",
			allowedApps: []string{"discovery-*"},
			projectKey:  "payments_checkout", ns: "payments",
			want: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, isProjectAllowed(tc.allowedApps, tc.projectKey, tc.ns))
		})
	}
}

func TestIsProjectAllowed_OnlyAStarMakesItAPrefixMatch(t *testing.T) {
	assert.True(t, isProjectAllowed([]string{"payments-*"}, "payments-india_checkout", "payments-india"))
	assert.False(t, isProjectAllowed([]string{"payments"}, "payments_checkout", "payments"))
}

// ---------------------------------------------------------------------------
// Opaque token generation & Authenticated middleware
// ---------------------------------------------------------------------------

func TestGenerateOpaqueToken(t *testing.T) {
	raw1, hash1, err := GenerateOpaqueToken(TokenPrefixUser)
	require.NoError(t, err)
	raw2, hash2, err := GenerateOpaqueToken(TokenPrefixUser)
	require.NoError(t, err)

	assert.True(t, strings.HasPrefix(raw1, TokenPrefixUser))
	assert.Equal(t, HashToken(raw1), hash1)
	assert.Len(t, hash1, 64, "SHA-256 hex digest is 64 characters")
	assert.NotEqual(t, raw1, raw2)
	assert.NotEqual(t, hash1, hash2)
}

func newMiddlewareTestCore(t *testing.T) (*Core, store.Store) {
	t.Helper()
	s := memstore.New()
	t.Cleanup(func() { _ = s.Close() })
	k := make([]byte, 32)
	for i := range k {
		k[i] = byte(i + 1)
	}
	c := New(s, zaptest.NewLogger(t)).WithSettings(Settings{
		MasterKey:  k,
		InstanceID: "inst-test",
		HostURL:    "sailor.example.com",
	})
	return c, s
}

func TestAuthenticated_LiveRBACAndImmediateRevocation(t *testing.T) {
	c, s := newMiddlewareTestCore(t)

	raw, hash, err := GenerateOpaqueToken(TokenPrefixUser)
	require.NoError(t, err)

	require.NoError(t, s.Begin(context.Background(), func(tx store.Tx) error {
		if err := tx.PutUser(store.User{
			Email:       "dev@sailor.local",
			Username:    "dev@sailor.local",
			Roles:       []string{RoleUser},
			Permissions: []string{PermDeploy},
			AllowedApps: []string{"payments_checkout"},
		}); err != nil {
			return err
		}
		return tx.PutAuthToken(store.AuthToken{
			ID:        "usrtok-1",
			TokenHash: hash,
			Kind:      store.AuthTokenUser,
			UserEmail: "dev@sailor.local",
			CreatedAt: time.Now().UTC(),
			ExpiresAt: time.Now().UTC().Add(time.Hour),
		})
	}))

	handler := c.Authenticated(func(ctx *fasthttp.RequestCtx) {
		ctx.SetStatusCode(http.StatusOK)
	}, RBACConstraints{
		Roles:       []string{RoleUser},
		Permissions: []string{PermDeploy},
	})

	call := func() int {
		ctx := &fasthttp.RequestCtx{}
		ctx.Request.Header.SetMethod(http.MethodPost)
		ctx.Request.Header.Set("x-token", raw)
		ctx.SetUserValue("namespace", "payments")
		ctx.SetUserValue("app", "checkout")
		handler(ctx)
		return ctx.Response.StatusCode()
	}

	assert.Equal(t, http.StatusOK, call())

	// Remove deploy permission from live DB without re-issuing token.
	require.NoError(t, s.Begin(context.Background(), func(tx store.Tx) error {
		u, err := tx.GetUser("dev@sailor.local")
		if err != nil {
			return err
		}
		u.Permissions = nil
		return tx.PutUser(u)
	}))
	assert.Equal(t, http.StatusForbidden, call(),
		"live RBAC check must reject immediately after permission removal")

	// Restore permission, then revoke token.
	require.NoError(t, s.Begin(context.Background(), func(tx store.Tx) error {
		u, err := tx.GetUser("dev@sailor.local")
		if err != nil {
			return err
		}
		u.Permissions = []string{PermDeploy}
		if err := tx.PutUser(u); err != nil {
			return err
		}
		return tx.RevokeAuthToken("usrtok-1")
	}))
	assert.Equal(t, http.StatusUnauthorized, call(),
		"revoked opaque token must be rejected immediately")
}

func TestAuthenticated_AppTokenStrictlyScopedToProjectAndNoPermissions(t *testing.T) {
	c, s := newMiddlewareTestCore(t)

	raw, hash, err := GenerateOpaqueToken(TokenPrefixApp)
	require.NoError(t, err)

	require.NoError(t, s.Begin(context.Background(), func(tx store.Tx) error {
		return tx.PutAuthToken(store.AuthToken{
			ID:         "apptok-1",
			TokenHash:  hash,
			Kind:       store.AuthTokenApp,
			ProjectKey: store.NewProjectKey("payments", "checkout"),
			CreatedAt:  time.Now().UTC(),
			ExpiresAt:  time.Now().UTC().Add(time.Hour),
		})
	}))

	okHandler := func(ctx *fasthttp.RequestCtx) { ctx.SetStatusCode(http.StatusOK) }

	// Same project, no elevated permission -> allowed.
	resHandler := c.Authenticated(okHandler, RBACConstraints{Roles: []string{RoleUser}})
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.Set("x-token", raw)
	ctx.SetUserValue("namespace", "payments")
	ctx.SetUserValue("app", "checkout")
	resHandler(ctx)
	assert.Equal(t, http.StatusOK, ctx.Response.StatusCode())

	// Different project -> forbidden.
	ctxOther := &fasthttp.RequestCtx{}
	ctxOther.Request.Header.Set("x-token", raw)
	ctxOther.SetUserValue("namespace", "payments")
	ctxOther.SetUserValue("app", "refunds")
	resHandler(ctxOther)
	assert.Equal(t, http.StatusForbidden, ctxOther.Response.StatusCode())

	// Same project, route requiring elevated permission -> forbidden.
	permHandler := c.Authenticated(okHandler, RBACConstraints{
		Roles:       []string{RoleUser},
		Permissions: []string{PermDeploy},
	})
	ctxPerm := &fasthttp.RequestCtx{}
	ctxPerm.Request.Header.Set("x-token", raw)
	ctxPerm.SetUserValue("namespace", "payments")
	ctxPerm.SetUserValue("app", "checkout")
	permHandler(ctxPerm)
	assert.Equal(t, http.StatusForbidden, ctxPerm.Response.StatusCode())

	// Non-project route -> forbidden.
	ctxGlobal := &fasthttp.RequestCtx{}
	ctxGlobal.Request.Header.Set("x-token", raw)
	resHandler(ctxGlobal)
	assert.Equal(t, http.StatusForbidden, ctxGlobal.Response.StatusCode())
}

func TestClientCallable_RejectsUnauthenticatedEvenWhenProjectDoesNotExist(t *testing.T) {
	c, _ := newMiddlewareTestCore(t)

	called := false
	h := c.ClientCallable(func(ctx *fasthttp.RequestCtx) {
		called = true
		ctx.SetStatusCode(http.StatusNotFound)
	})

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod(http.MethodGet)
	ctx.SetUserValue("namespace", "nonexistent")
	ctx.SetUserValue("app", "ghost")
	ctx.SetUserValue("name", "config")
	h(ctx)

	assert.False(t, called, "handler must never run before authentication")
	assert.Equal(t, http.StatusUnauthorized, ctx.Response.StatusCode())
}
