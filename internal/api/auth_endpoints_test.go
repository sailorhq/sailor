package api_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/sailorhq/sailor/internal/api/handlertest"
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

// TestGetRBAC_ReadsTheCallersOwnClaims — the console calls this on every page
// load as its de facto session check, so it must answer from the TOKEN rather
// than from storage. A user whose stored grants changed keeps the grants
// their token was minted with until they log in again.
func TestGetRBAC_ReadsTheCallersOwnClaims(t *testing.T) {
	c := handlertest.NewCore(t)

	ctx := c.CtxWithClaims(t, map[string]any{
		"roles":        []any{"user", "admin"},
		"permissions":  []any{"create_res", "deploy"},
		"allowed_apps": []any{"payments_checkout"},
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

// TestGetUser_ServesThePasswordHash records a v0 leak we are reproducing
// deliberately rather than quietly fixing.
//
// The handler marshals the stored record whole, and the hash is a [32]byte,
// which Go serialises as 32 JSON integers. Anyone who can read a user can
// take their hash offline — and it is an unsalted single-round SHA-256, so
// that is a rainbow-table away from the password.
//
// Recorded as auth.user.get. Retiring it is a registered divergence with a
// decision behind it, not a silent change.
func TestGetUser_ServesThePasswordHash(t *testing.T) {
	c := handlertest.NewCore(t)
	c.SeedUser(t, "dev@sailor.local", []string{"user"}, []string{"create_res"}, []string{"payments_checkout"})

	ctx := c.CtxUser(t, "dev@sailor.local")
	c.GetUserHandler(ctx)

	require.Equal(t, 200, ctx.Response.StatusCode())

	var out struct {
		Email    string `json:"email"`
		Password []int  `json:"password"`
		Roles    []string
	}
	require.NoError(t, json.Unmarshal(ctx.Response.Body(), &out))

	assert.Equal(t, "dev@sailor.local", out.Email)
	assert.Len(t, out.Password, 32,
		"a [32]byte marshals as 32 integers; this is the password hash on the wire")
}

// TestGetUser_ServesTheStashedOIDCToken is the sharper of this endpoint's two
// leaks, and the one easier to miss because it is usually empty.
//
// Token stashes an OIDC login between the provider callback and the client's
// pickup call, which clears it. During that window it holds a LIVE session
// token for the user being read — so any admin who can call this endpoint can
// take over that identity. Reproduced because the recording has both fields;
// retiring them is a registered divergence.
func TestGetUser_ServesTheStashedOIDCToken(t *testing.T) {
	c := handlertest.NewCore(t)
	c.SeedUserWithOIDCSession(t, "dev@sailor.local", "live-session-token", "fp-123")

	ctx := c.CtxUser(t, "dev@sailor.local")
	c.GetUserHandler(ctx)

	require.Equal(t, 200, ctx.Response.StatusCode())

	var out struct {
		Token       string `json:"token"`
		Fingerprint string `json:"fp"`
	}
	require.NoError(t, json.Unmarshal(ctx.Response.Body(), &out))

	assert.Equal(t, "live-session-token", out.Token,
		"a live session token for another identity, served to any admin")
	assert.Equal(t, "fp-123", out.Fingerprint)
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
// Keypair and settings
// ---------------------------------------------------------------------------

// TestGetKeyPair_HandsOutTheInstanceCredentials is the second leak we are
// reproducing deliberately.
//
// Any caller who reaches this endpoint receives the INSTANCE-WIDE access and
// secret keys — the same pair that decrypts every secret in every project.
// This is the endpoint decision 6 replaces with a single scoped app token.
func TestGetKeyPair_HandsOutTheInstanceCredentials(t *testing.T) {
	c := handlertest.NewCore(t, handlertest.WithProject("payments", "checkout"))

	ctx := c.CtxProject(t, http.MethodGet, "payments", "checkout", nil)
	c.GetKeyPairHandler(ctx)

	require.Equal(t, 200, ctx.Response.StatusCode())

	var out struct {
		AccessKey string `json:"access_key"`
		SecretKey string `json:"secret_key"`
	}
	require.NoError(t, json.Unmarshal(ctx.Response.Body(), &out))

	assert.Equal(t, handlertest.TestAccessKey, out.AccessKey)
	assert.Equal(t, handlertest.TestSecretKey, out.SecretKey,
		"instance-wide, not project-scoped: one compromised consumer yields every secret")
}

// TestGetSettings_OmitsTheInstanceKeys — GET /setting is the admin Settings
// page's read path, not a credential-distribution endpoint: accessKey and
// secretKey must not appear in its response at all, regardless of caller
// RBAC. GET /keypair/{namespace}/{app} is the legitimate way to obtain them.
// TokenKey is json:"-" and so does not appear either.
func TestGetSettings_OmitsTheInstanceKeys(t *testing.T) {
	c := handlertest.NewCore(t)

	ctx := c.CtxProject(t, http.MethodGet, "", "", nil)
	c.GetSettingsHandler(ctx)

	require.Equal(t, 200, ctx.Response.StatusCode())

	var out map[string]any
	require.NoError(t, json.Unmarshal(ctx.Response.Body(), &out))

	assert.NotContains(t, out, "accessKey")
	assert.NotContains(t, out, "secretKey")
	assert.NotContains(t, out, "tokenKey",
		"the signing key is json:\"-\" and must never reach the wire")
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
