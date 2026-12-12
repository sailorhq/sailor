package api_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/sailorhq/sailor/internal/api"
	"github.com/sailorhq/sailor/internal/api/handlertest"
	"github.com/sailorhq/sailor/internal/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ---------------------------------------------------------------------------
// Manifest
// ---------------------------------------------------------------------------

// TestGetManifest_IsUnauthenticated — the CLI calls this before EVERY
// non-exempt command, to compare its build version against the server's and
// exit 1 on a breaking mismatch. It runs before `sailor login` has produced a
// token, so requiring auth here would break the CLI outright.
func TestGetManifest_IsUnauthenticated(t *testing.T) {
	c := handlertest.NewCore(t)

	ctx := c.CtxProject(t, http.MethodGet, "", "", nil)
	c.GetManifestHandler(ctx)

	assert.Equal(t, 200, ctx.Response.StatusCode(),
		"no token is presented and none is required")
}

// TestGetManifest_EnvsIsNullNotEmptyArray pins a shape that differs from
// every other list in this API.
//
// The recorded body is {"envs":null,"version":""}. Elsewhere an empty
// collection is built with make so it marshals as [], because clients range
// over it. Here v0 serialises a nil slice, and the vector records that — so
// this is the one place where "helpfully" returning [] would be the change.
func TestGetManifest_EnvsIsNullNotEmptyArray(t *testing.T) {
	c := handlertest.NewCore(t)

	ctx := c.CtxProject(t, http.MethodGet, "", "", nil)
	c.GetManifestHandler(ctx)
	require.Equal(t, 200, ctx.Response.StatusCode())

	var raw map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(ctx.Response.Body(), &raw))
	assert.JSONEq(t, `null`, string(raw["envs"]),
		"v0 serialises a nil slice here; [] would be a wire change")
}

func TestGetManifest_CarriesTheServerVersion(t *testing.T) {
	c := handlertest.NewCore(t, handlertest.WithVersion("1.4.2"))

	ctx := c.CtxProject(t, http.MethodGet, "", "", nil)
	c.GetManifestHandler(ctx)
	require.Equal(t, 200, ctx.Response.StatusCode())

	var out struct {
		Version string `json:"version"`
	}
	require.NoError(t, json.Unmarshal(ctx.Response.Body(), &out))
	assert.Equal(t, "1.4.2", out.Version,
		"the CLI compares this against its own build and refuses to run on a breaking skew")
}

// ---------------------------------------------------------------------------
// Self RBAC
// ---------------------------------------------------------------------------

func TestGetRBAC_ReadsTheCallersLivePrincipal(t *testing.T) {
	c := handlertest.NewCore(t)

	ctx := c.CtxWithAuthPrincipal(t, &api.AuthPrincipal{
		Kind:        store.AuthTokenUser,
		Email:       "dev@sailor.local",
		Roles:       []string{"user", "admin"},
		Permissions: []string{"create_res", "deploy"},
		AllowedApps: []string{"payments_checkout"},
	})
	c.GetRBACHandler(ctx)

	require.Equal(t, 200, ctx.Response.StatusCode())

	var out struct {
		Roles       []string `json:"roles"`
		Permissions []string `json:"permissions"`
		AllowedApps []string `json:"allowed_apps"`
	}
	require.NoError(t, json.Unmarshal(ctx.Response.Body(), &out))

	assert.Equal(t, []string{"user", "admin"}, out.Roles)
	assert.Equal(t, []string{"create_res", "deploy"}, out.Permissions)
	assert.Equal(t, []string{"payments_checkout"}, out.AllowedApps)
}

// ---------------------------------------------------------------------------
// Users
// ---------------------------------------------------------------------------

func TestCreateUser_ReturnsTheGeneratedPasswordOnce(t *testing.T) {
	c := handlertest.NewCore(t)

	ctx := c.CtxProject(t, http.MethodPut, "", "", []byte(
		`{"email":"dev@sailor.local","roles":["user"],"permissions":["create_res"],"allowed_apps":["payments_checkout"]}`))
	c.CreateUserHandler(ctx)

	require.Equal(t, 200, ctx.Response.StatusCode())

	var out struct {
		Note string `json:"note"`
		Pass string `json:"pass"`
	}
	require.NoError(t, json.Unmarshal(ctx.Response.Body(), &out))

	assert.Equal(t,
		"sailor user password are only generated once, make sure pass is not misplaced.",
		out.Note, "the wording is recorded in the vector, so it is contractual")
	assert.NotEmpty(t, out.Pass)
	assert.Contains(t, out.Pass, "su-", "generated passwords carry the su- prefix")
}

func TestCreateUser_DuplicateIsRejected(t *testing.T) {
	c := handlertest.NewCore(t)
	c.SeedUser(t, "dev@sailor.local", []string{"user"}, []string{"create_res"}, nil)

	ctx := c.CtxProject(t, http.MethodPut, "", "", []byte(`{"email":"dev@sailor.local"}`))
	c.CreateUserHandler(ctx)

	assert.NotEqual(t, 200, ctx.Response.StatusCode())
}

func TestCreateUser_RequiresAnEmail(t *testing.T) {
	c := handlertest.NewCore(t)

	ctx := c.CtxProject(t, http.MethodPut, "", "", []byte(`{}`))
	c.CreateUserHandler(ctx)

	assert.NotEqual(t, 200, ctx.Response.StatusCode())
}

func TestGetUser_OmitsPasswordHashAndSessionSecrets(t *testing.T) {
	c := handlertest.NewCore(t)
	c.SeedUser(t, "dev@sailor.local", []string{"user"}, []string{"create_res"}, []string{"payments_checkout"})

	ctx := c.CtxUser(t, "dev@sailor.local")
	c.GetUserHandler(ctx)

	require.Equal(t, 200, ctx.Response.StatusCode())

	var raw map[string]any
	require.NoError(t, json.Unmarshal(ctx.Response.Body(), &raw))

	assert.Equal(t, "dev@sailor.local", raw["email"])
	assert.NotContains(t, raw, "password", "password hashes must never reach the wire")
	assert.NotContains(t, raw, "token", "session tokens must never reach the wire")
	assert.NotContains(t, raw, "fp", "OIDC fingerprints must never reach the wire")
}

func TestGetUser_UnknownIsRejected(t *testing.T) {
	c := handlertest.NewCore(t)

	ctx := c.CtxUser(t, "nobody@sailor.local")
	c.GetUserHandler(ctx)

	assert.NotEqual(t, 200, ctx.Response.StatusCode())
}

// TestGetUser_RefusesTheSuperAdmin — v0 guards the bootstrap account from
// both read and RBAC edit, which is why that account cannot be repaired once
// its grants prove insufficient.
func TestGetUser_RefusesTheSuperAdmin(t *testing.T) {
	c := handlertest.NewCore(t)

	ctx := c.CtxUser(t, "admin@super.sailor")
	c.GetUserHandler(ctx)

	assert.NotEqual(t, 200, ctx.Response.StatusCode())
}

// ---------------------------------------------------------------------------
// RBAC grant
// ---------------------------------------------------------------------------

func TestUpdateRBAC_AddsAndRemovesWithoutClobbering(t *testing.T) {
	c := handlertest.NewCore(t)
	c.SeedUser(t, "dev@sailor.local",
		[]string{"user"}, []string{"create_res", "deploy"}, []string{"payments_checkout"})

	ctx := c.CtxRBAC(t, "dev@sailor.local", []byte(
		`{"add":{"permissions":["view_deploy"],"roles":["admin"],"allowed_apps":[]},`+
			`"del":{"permissions":["deploy"],"roles":[],"allowed_apps":[]}}`))
	c.UpdateRBACHandler(ctx)

	require.Equal(t, 200, ctx.Response.StatusCode())
	assert.Equal(t, "ok", msg(t, ctx.Response.Body()))

	u := c.ReadUser(t, "dev@sailor.local")
	assert.ElementsMatch(t, []string{"create_res", "view_deploy"}, u.Permissions,
		"an add/delete patch, not a whole replacement, so two edits do not clobber")
	assert.ElementsMatch(t, []string{"user", "admin"}, u.Roles)
	assert.Equal(t, []string{"payments_checkout"}, u.AllowedApps, "untouched lists survive")
}

func TestUpdateRBAC_AddIsIdempotent(t *testing.T) {
	c := handlertest.NewCore(t)
	c.SeedUser(t, "dev@sailor.local", []string{"user"}, []string{"create_res"}, nil)

	for i := 0; i < 2; i++ {
		ctx := c.CtxRBAC(t, "dev@sailor.local", []byte(
			`{"add":{"permissions":["deploy"],"roles":[],"allowed_apps":[]},`+
				`"del":{"permissions":[],"roles":[],"allowed_apps":[]}}`))
		c.UpdateRBACHandler(ctx)
		require.Equal(t, 200, ctx.Response.StatusCode())
	}

	u := c.ReadUser(t, "dev@sailor.local")
	assert.Equal(t, []string{"create_res", "deploy"}, u.Permissions,
		"granting twice must not duplicate the entry")
}

// TestUpdateRBAC_RefusesTheSuperAdmin is why the bootstrap account cannot be
// repaired: it holds super:* and the admin role, which satisfies no
// resource route, and its grants cannot be edited.
func TestUpdateRBAC_RefusesTheSuperAdmin(t *testing.T) {
	c := handlertest.NewCore(t)

	ctx := c.CtxRBAC(t, "admin@super.sailor", []byte(
		`{"add":{"permissions":["create_res"],"roles":["user"],"allowed_apps":[]},`+
			`"del":{"permissions":[],"roles":[],"allowed_apps":[]}}`))
	c.UpdateRBACHandler(ctx)

	assert.NotEqual(t, 200, ctx.Response.StatusCode(),
		"the bootstrap account's grants are immutable, which is why a separate user "+
			"has to be provisioned for any real work")
}

// ---------------------------------------------------------------------------
// Settings
// ---------------------------------------------------------------------------

// TestGetSettings_OmitsInstanceKeysAndRedactsSecrets verifies GET /setting
// never exposes instance keys and redacts oidc.client_secret and s3.secretKey.
func TestGetSettings_OmitsTheInstanceKeys(t *testing.T) {
	c := handlertest.NewCore(t)

	ctx := c.CtxProject(t, http.MethodGet, "", "", nil)
	c.GetSettingsHandler(ctx)

	require.Equal(t, 200, ctx.Response.StatusCode())

	var out map[string]any
	require.NoError(t, json.Unmarshal(ctx.Response.Body(), &out))

	assert.NotContains(t, out, "accessKey")
	assert.NotContains(t, out, "secretKey")
	assert.NotContains(t, out, "tokenKey")
}

// ---------------------------------------------------------------------------
// Plugs
// ---------------------------------------------------------------------------

// TestGetPlugs_ListsTheAvailableSignals — available_signals is a HARDCODED
// list of four in v0, and notably omits the boot and admission signals that
// the plug protocol actually defines.
func TestGetPlugs_ListsTheAvailableSignals(t *testing.T) {
	c := handlertest.NewCore(t)

	ctx := c.CtxProject(t, http.MethodGet, "", "", nil)
	c.GetPlugsHandler(ctx)

	require.Equal(t, 200, ctx.Response.StatusCode())

	var out struct {
		Plugs   []string `json:"plugs"`
		Signals []struct {
			Name string `json:"name"`
			Key  string `json:"key"`
		} `json:"available_signals"`
	}
	require.NoError(t, json.Unmarshal(ctx.Response.Body(), &out))

	assert.NotNil(t, out.Plugs, "an empty plug list is [] and not null")

	keys := make([]string, 0, len(out.Signals))
	for _, s := range out.Signals {
		keys = append(keys, s.Key)
	}
	assert.Equal(t,
		[]string{"project_create", "resource_create", "deploy_create", "deploy"},
		keys,
		"order and spelling are recorded; note boot and admission are absent "+
			"even though the proto defines them")
}

// ---------------------------------------------------------------------------
// Audit
// ---------------------------------------------------------------------------

// TestGetAudit_ReturnsNewestFirst covers the endpoint deliberately left out
// of the captured scenarios: the trail accumulates across every run against
// an instance, so no recording can reproduce it on a fresh server.
func TestGetAudit_ReturnsNewestFirst(t *testing.T) {
	c := handlertest.NewCore(t)
	c.SeedAudit(t, "create_project")
	c.SeedAudit(t, "create_resource")
	c.SeedAudit(t, "deploy")

	ctx := c.CtxAudit(t, 10)
	c.GetAuditHandler(ctx)

	require.Equal(t, 200, ctx.Response.StatusCode())

	var out []struct {
		Action   string `json:"action"`
		Username string `json:"username"`
	}
	require.NoError(t, json.Unmarshal(ctx.Response.Body(), &out))

	require.Len(t, out, 3)
	assert.Equal(t, "deploy", out[0].Action, "newest first")
	assert.Equal(t, "create_project", out[2].Action)
}

func TestGetAudit_RespectsTheLimit(t *testing.T) {
	c := handlertest.NewCore(t)
	for _, a := range []string{"a", "b", "c", "d"} {
		c.SeedAudit(t, a)
	}

	ctx := c.CtxAudit(t, 2)
	c.GetAuditHandler(ctx)
	require.Equal(t, 200, ctx.Response.StatusCode())

	var out []any
	require.NoError(t, json.Unmarshal(ctx.Response.Body(), &out))
	assert.Len(t, out, 2)
}

// TestGetAudit_SameSecondEventsBothSurvive is the v0 defect this layer no
// longer has. v0 keyed entries by a second-granularity RFC3339 timestamp, so
// two actions in the same second silently overwrote each other — its own
// tests sleep 1.1 seconds to observe both.
func TestGetAudit_SameSecondEventsBothSurvive(t *testing.T) {
	c := handlertest.NewCore(t)
	c.SeedAuditAt(t, "first", 0)
	c.SeedAuditAt(t, "second", 0)

	ctx := c.CtxAudit(t, 10)
	c.GetAuditHandler(ctx)
	require.Equal(t, 200, ctx.Response.StatusCode())

	var out []struct {
		Action string `json:"action"`
	}
	require.NoError(t, json.Unmarshal(ctx.Response.Body(), &out))
	assert.Len(t, out, 2, "v0 lost one of these; an append-only list cannot")
}

func TestGetAudit_EmptyIsAnArrayNotNull(t *testing.T) {
	c := handlertest.NewCore(t)

	ctx := c.CtxAudit(t, 10)
	c.GetAuditHandler(ctx)

	require.Equal(t, 200, ctx.Response.StatusCode())
	assert.JSONEq(t, `[]`, string(ctx.Response.Body()))
}
