package api_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/sailorhq/sailor/internal/api/handlertest"
	"github.com/sailorhq/sailor/internal/store"
	"github.com/sailorhq/sailor/pkg/vault"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ---------------------------------------------------------------------------
// POST /setting
// ---------------------------------------------------------------------------

func TestUpdateSettings_OIDCReplacesWholesale(t *testing.T) {
	c := handlertest.NewCore(t)
	c.SeedSettings(t, store.InstanceSettings{
		Raw: map[string]any{"oidc": map[string]any{"client_id": "stale"}},
	})

	body := []byte(`{"oidc":{"client_id":"c1","client_secret":"s1",` +
		`"issuer_url":"https://idp.test","redirect_url":"https://sailor.test/cb",` +
		`"scopes":["openid","email"]}}`)
	ctx := c.CtxProject(t, http.MethodPost, "", "", body)
	c.UpdateSettingsHandler(ctx)

	require.Equal(t, 200, ctx.Response.StatusCode())
	assert.Equal(t, "ok", msg(t, ctx.Response.Body()))

	s := c.ReadSettings(t)
	oidc, ok := s.Raw["oidc"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "c1", oidc["client_id"], "the stale value must be GONE, not merged with")
}

// TestUpdateSettings_OmittedOIDCWipesIt is v0's actual, slightly alarming
// behaviour: this endpoint assigns every block from the request, so a caller
// updating ONLY s3 silently erases an existing oidc configuration. Pinned
// rather than quietly fixed, because fixing it changes what the endpoint
// requires.
func TestUpdateSettings_OmittedOIDCWipesIt(t *testing.T) {
	c := handlertest.NewCore(t)
	c.SeedSettings(t, store.InstanceSettings{
		Raw: map[string]any{"oidc": map[string]any{"client_id": "should-be-wiped"}},
	})

	ctx := c.CtxProject(t, http.MethodPost, "", "", []byte(`{"hostURL":"https://new.sailor.test"}`))
	c.UpdateSettingsHandler(ctx)
	require.Equal(t, 200, ctx.Response.StatusCode())

	s := c.ReadSettings(t)
	assert.Nil(t, s.Raw["oidc"], "omitting oidc from the request must wipe it, matching v0")
}

func TestUpdateSettings_InvalidOIDCIsRejected(t *testing.T) {
	c := handlertest.NewCore(t)

	// Missing client_secret and redirect_url.
	body := []byte(`{"oidc":{"client_id":"c1","issuer_url":"https://idp.test","scopes":["email"]}}`)
	ctx := c.CtxProject(t, http.MethodPost, "", "", body)
	c.UpdateSettingsHandler(ctx)

	assert.Equal(t, 400, ctx.Response.StatusCode())
}

func TestUpdateSettings_OIDCScopesMustContainEmail(t *testing.T) {
	c := handlertest.NewCore(t)

	body := []byte(`{"oidc":{"client_id":"c1","client_secret":"s1",` +
		`"issuer_url":"https://idp.test","redirect_url":"https://sailor.test/cb",` +
		`"scopes":["openid"]}}`)
	ctx := c.CtxProject(t, http.MethodPost, "", "", body)
	c.UpdateSettingsHandler(ctx)

	assert.Equal(t, 400, ctx.Response.StatusCode())

	var out struct {
		Message string `json:"message"`
	}
	require.NoError(t, json.Unmarshal(ctx.Response.Body(), &out))
	assert.Equal(t, "oidc:scopes must contain email", out.Message)
}

func TestUpdateSettings_InvalidS3IsRejected(t *testing.T) {
	c := handlertest.NewCore(t)

	ctx := c.CtxProject(t, http.MethodPost, "", "",
		[]byte(`{"s3":{"bucket":"b"}}`)) // missing region/accessKey/secretKey
	c.UpdateSettingsHandler(ctx)

	assert.Equal(t, 400, ctx.Response.StatusCode())
}

// TestUpdateSettings_HostURLOnlyOverwritesWhenNonEmpty is the one field in
// this endpoint that is NOT a wholesale replace -- v0 only assigns it when
// the request's value is non-empty, so an update that does not mention it
// leaves the existing one alone.
func TestUpdateSettings_HostURLOnlyOverwritesWhenNonEmpty(t *testing.T) {
	c := handlertest.NewCore(t)
	c.SeedSettings(t, store.InstanceSettings{HostURL: "https://old.sailor.test"})

	ctx := c.CtxProject(t, http.MethodPost, "", "", []byte(`{"rxs":[]}`))
	c.UpdateSettingsHandler(ctx)
	require.Equal(t, 200, ctx.Response.StatusCode())

	assert.Equal(t, "https://old.sailor.test", c.ReadSettings(t).HostURL,
		"an update that never mentions hostURL must not blank it")
}

func TestUpdateSettings_NeverTouchesIdentityFieldsAndSealsRedactsSecrets(t *testing.T) {
	c := handlertest.NewCore(t)
	c.SeedSettings(t, store.InstanceSettings{
		InstanceID: "inst-original",
		KeyCanary:  "canary-original",
	})

	body := []byte(`{"oidc":{"client_id":"c1","client_secret":"super-oidc-secret",` +
		`"issuer_url":"https://idp.test","redirect_url":"https://sailor.test/cb","scopes":["openid","email"]},` +
		`"s3":{"bucket":"b1","region":"ap-south-1","accessKey":"ak1","secretKey":"super-s3-secret"}}`)
	ctx := c.CtxProject(t, http.MethodPost, "", "", body)
	c.UpdateSettingsHandler(ctx)
	require.Equal(t, 200, ctx.Response.StatusCode())

	// Stored values must be sealed envelopes, never plaintext.
	s := c.ReadSettings(t)
	assert.Equal(t, "inst-original", s.InstanceID)
	assert.Equal(t, "canary-original", s.KeyCanary)

	oidcStored := s.Raw["oidc"].(map[string]any)["client_secret"].(string)
	s3Stored := s.Raw["s3"].(map[string]any)["secretKey"].(string)
	assert.True(t, vault.IsScopedEnvelope([]byte(oidcStored)))
	assert.True(t, vault.IsScopedEnvelope([]byte(s3Stored)))
	assert.NotContains(t, oidcStored, "super-oidc-secret")
	assert.NotContains(t, s3Stored, "super-s3-secret")

	// GET /setting must redact both secrets to "********".
	getCtx := c.CtxProject(t, http.MethodGet, "", "", nil)
	c.GetSettingsHandler(getCtx)
	require.Equal(t, 200, getCtx.Response.StatusCode())
	var out map[string]any
	require.NoError(t, json.Unmarshal(getCtx.Response.Body(), &out))
	assert.Equal(t, "********", out["oidc"].(map[string]any)["client_secret"])
	assert.Equal(t, "********", out["s3"].(map[string]any)["secretKey"])

	// Re-submitting "********" must preserve the previously sealed secrets.
	updateAgain := []byte(`{"oidc":{"client_id":"c1","client_secret":"********",` +
		`"issuer_url":"https://idp.test","redirect_url":"https://sailor.test/cb","scopes":["openid","email"]},` +
		`"s3":{"bucket":"b2","region":"ap-south-1","accessKey":"ak1","secretKey":"********"}}`)
	ctx2 := c.CtxProject(t, http.MethodPost, "", "", updateAgain)
	c.UpdateSettingsHandler(ctx2)
	require.Equal(t, 200, ctx2.Response.StatusCode())

	s2 := c.ReadSettings(t)
	assert.Equal(t, oidcStored, s2.Raw["oidc"].(map[string]any)["client_secret"])
	assert.Equal(t, s3Stored, s2.Raw["s3"].(map[string]any)["secretKey"])
	assert.Equal(t, "b2", s2.Raw["s3"].(map[string]any)["bucket"])
}

func TestUpdateSettings_TakesEffectOnGetSettings(t *testing.T) {
	c := handlertest.NewCore(t)

	update := c.CtxProject(t, http.MethodPost, "", "",
		[]byte(`{"hostURL":"https://updated.sailor.test","rxs":[{"name":"k8s","port":"8111"}]}`))
	c.UpdateSettingsHandler(update)
	require.Equal(t, 200, update.Response.StatusCode())

	get := c.CtxProject(t, http.MethodGet, "", "", nil)
	c.GetSettingsHandler(get)
	require.Equal(t, 200, get.Response.StatusCode())

	var out map[string]any
	require.NoError(t, json.Unmarshal(get.Response.Body(), &out))
	assert.Equal(t, "https://updated.sailor.test", out["hostURL"])
	rxs, ok := out["rxs"].([]any)
	require.True(t, ok)
	require.Len(t, rxs, 1)
}

// ---------------------------------------------------------------------------
// POST /setting/manifest
// ---------------------------------------------------------------------------

func TestUpdateManifest_ReplacesWholesaleAndIsVisibleOnGet(t *testing.T) {
	c := handlertest.NewCore(t)

	update := c.CtxProject(t, http.MethodPost, "", "",
		[]byte(`{"envs":[{"name":"prod","host":"https://prod.sailor.test"}]}`))
	c.UpdateManifestHandler(update)
	require.Equal(t, 200, update.Response.StatusCode())
	assert.Equal(t, "ok", msg(t, update.Response.Body()))

	get := c.CtxProject(t, http.MethodGet, "", "", nil)
	c.GetManifestHandler(get)
	require.Equal(t, 200, get.Response.StatusCode())

	var out struct {
		Envs []struct {
			Name string `json:"name"`
			Host string `json:"host"`
		} `json:"envs"`
	}
	require.NoError(t, json.Unmarshal(get.Response.Body(), &out))
	require.Len(t, out.Envs, 1)
	assert.Equal(t, "prod", out.Envs[0].Name)
	assert.Equal(t, "https://prod.sailor.test", out.Envs[0].Host)
}

func TestUpdateManifest_SecondUpdateReplacesNotAppends(t *testing.T) {
	c := handlertest.NewCore(t)

	c.UpdateManifestHandler(c.CtxProject(t, http.MethodPost, "", "",
		[]byte(`{"envs":[{"name":"prod","host":"https://prod.sailor.test"}]}`)))
	c.UpdateManifestHandler(c.CtxProject(t, http.MethodPost, "", "",
		[]byte(`{"envs":[{"name":"staging","host":"https://staging.sailor.test"}]}`)))

	get := c.CtxProject(t, http.MethodGet, "", "", nil)
	c.GetManifestHandler(get)

	var out struct {
		Envs []struct {
			Name string `json:"name"`
		} `json:"envs"`
	}
	require.NoError(t, json.Unmarshal(get.Response.Body(), &out))
	require.Len(t, out.Envs, 1, "a second update replaces the list, it does not grow it")
	assert.Equal(t, "staging", out.Envs[0].Name)
}

func TestUpdateManifest_DoesNotDisturbOtherSettingBlocks(t *testing.T) {
	c := handlertest.NewCore(t)
	c.SeedSettings(t, store.InstanceSettings{
		Raw: map[string]any{"oidc": map[string]any{"client_id": "should-survive"}},
	})

	ctx := c.CtxProject(t, http.MethodPost, "", "", []byte(`{"envs":[]}`))
	c.UpdateManifestHandler(ctx)
	require.Equal(t, 200, ctx.Response.StatusCode())

	s := c.ReadSettings(t)
	oidc, ok := s.Raw["oidc"].(map[string]any)
	require.True(t, ok, "updating the manifest must not touch unrelated blocks")
	assert.Equal(t, "should-survive", oidc["client_id"])
}
