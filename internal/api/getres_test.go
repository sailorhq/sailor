package api_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/sailorhq/sailor/internal/api"
	"github.com/sailorhq/sailor/internal/api/handlertest"
	"github.com/sailorhq/sailor/internal/contract"
	"github.com/sailorhq/sailor/internal/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestGetResource_ReturnsRawContentWithNoEnvelope is the contract the Go SDK
// and the CLI both depend on, and the one a tidy rewrite breaks first.
//
// For an unencrypted resource the response body IS the content. sailor-go
// hands those bytes straight to the caller's own decoder and pkg/core/v1
// writes them to a file, so decoding and re-encoding — even into semantically
// identical JSON — is a user-visible change. The recorded vector
// rawbytes.get.unencrypted pins the exact bytes, including the ABSENCE of the
// trailing newline that every JSON envelope in this API carries from
// enc.Encode.
func TestGetResource_ReturnsRawContentWithNoEnvelope(t *testing.T) {
	c := handlertest.NewCore(t, handlertest.WithProject("payments", "checkout"))
	content := `{"replicas":"3","region":"ap-south-1"}`
	c.SeedDeployedResource(t, "config", content)

	ctx := c.Ctx(t, http.MethodGet, "payments", "checkout", "config", nil)
	c.GetResourceHandler(ctx)

	assert.Equal(t, 200, ctx.Response.StatusCode())
	assert.Equal(t, content, string(ctx.Response.Body()),
		"the body must be the content verbatim: no envelope, no re-encode, no trailing newline")
}

// TestGetResource_SetsRequiredHeaders pins x-resource-version, whose absence
// on a 200 makes pkg/core/v1.GetResource return an error even when the body is
// perfect — i.e. it breaks every SDK consumer at startup.
func TestGetResource_SetsRequiredHeaders(t *testing.T) {
	c := handlertest.NewCore(t, handlertest.WithProject("payments", "checkout"))
	c.SeedDeployedResource(t, "config", `{"a":1}`)

	ctx := c.Ctx(t, http.MethodGet, "payments", "checkout", "config", nil)
	c.GetResourceHandler(ctx)

	assert.Equal(t, "1", string(ctx.Response.Header.Peek("x-resource-version")))
	assert.Equal(t, "false", string(ctx.Response.Header.Peek("x-resource-encrypted")))
}

func TestGetResource_VersionHeaderTracksTheActiveVersion(t *testing.T) {
	c := handlertest.NewCore(t, handlertest.WithProject("payments", "checkout"))
	c.SeedDeployedResource(t, "config", `{"n":1}`)
	c.SeedRelease(t, "config", 1, `{"n":2}`)
	c.Activate(t, "config", 2)

	ctx := c.Ctx(t, http.MethodGet, "payments", "checkout", "config", nil)
	c.GetResourceHandler(ctx)

	assert.Equal(t, "2", string(ctx.Response.Header.Peek("x-resource-version")))
	assert.Equal(t, `{"n":2}`, string(ctx.Response.Body()),
		"the served content follows the ACTIVE version, not the highest")
}

// TestGetResource_ServesTheActiveVersionNotTheLatest — creating a version does
// not publish it. A resource with an unactivated newer version must keep
// serving what is live.
func TestGetResource_ServesTheActiveVersionNotTheLatest(t *testing.T) {
	c := handlertest.NewCore(t, handlertest.WithProject("payments", "checkout"))
	c.SeedDeployedResource(t, "config", `{"n":1}`)
	c.SeedRelease(t, "config", 1, `{"n":2}`) // authored, never activated

	ctx := c.Ctx(t, http.MethodGet, "payments", "checkout", "config", nil)
	c.GetResourceHandler(ctx)

	assert.Equal(t, `{"n":1}`, string(ctx.Response.Body()))
	assert.Equal(t, "1", string(ctx.Response.Header.Peek("x-resource-version")))
}

// TestGetResource_NeverDeployedIs404WithTheExactMessage matches the recorded
// vector rawbytes.get.neverdeployed.
func TestGetResource_NeverDeployedIs404WithTheExactMessage(t *testing.T) {
	c := handlertest.NewCore(t, handlertest.WithProject("payments", "checkout"))
	c.SeedResource(t, "config", false)

	ctx := c.Ctx(t, http.MethodGet, "payments", "checkout", "config", nil)
	c.GetResourceHandler(ctx)

	assert.Equal(t, 404, ctx.Response.StatusCode())

	var body map[string]string
	require.NoError(t, json.Unmarshal(ctx.Response.Body(), &body))
	assert.Equal(t, contract.MsgResourceNeverDeployed, body["message"])
}

// TestGetResource_SetsEncryptedHeaderEvenOnAnErrorResponse is a subtle one the
// console depends on: it reads x-resource-encrypted BEFORE checking
// response.ok, so a handler that only sets the header on the success path
// leaves the client's encrypted state silently wrong.
func TestGetResource_SetsEncryptedHeaderEvenOnAnErrorResponse(t *testing.T) {
	c := handlertest.NewCore(t, handlertest.WithProject("payments", "checkout"))
	c.SeedResource(t, "secret", true) // encrypted, never deployed

	ctx := c.Ctx(t, http.MethodGet, "payments", "checkout", "secret", nil)
	c.GetResourceHandler(ctx)

	require.Equal(t, 404, ctx.Response.StatusCode())
	assert.Equal(t, "true", string(ctx.Response.Header.Peek("x-resource-encrypted")),
		"the console reads this header before checking response.ok")
}

func TestGetResource_UnknownResourceIs404(t *testing.T) {
	c := handlertest.NewCore(t, handlertest.WithProject("payments", "checkout"))

	ctx := c.Ctx(t, http.MethodGet, "payments", "checkout", "nope", nil)
	c.GetResourceHandler(ctx)

	assert.Equal(t, 404, ctx.Response.StatusCode())
}

func TestGetResource_MissingParamsIs400(t *testing.T) {
	c := handlertest.NewCore(t)

	ctx := c.Ctx(t, http.MethodGet, "", "", "", nil)
	c.GetResourceHandler(ctx)

	assert.Equal(t, 400, ctx.Response.StatusCode())

	var body map[string]string
	require.NoError(t, json.Unmarshal(ctx.Response.Body(), &body))
	assert.Equal(t, contract.MsgEmptyParams, body["message"])
}

// TestGetResource_NonJSONLangIsServedVerbatim — Lang governs validation, not
// transport. A YAML or plain-text resource comes back exactly as stored.
func TestGetResource_NonJSONLangIsServedVerbatim(t *testing.T) {
	c := handlertest.NewCore(t, handlertest.WithProject("payments", "checkout"))
	yaml := "replicas: 3\nregion: ap-south-1\n"
	c.SeedResourceWithLang(t, "appconf", "yaml")
	c.SeedRelease(t, "appconf", 0, yaml)
	c.Activate(t, "appconf", 1)

	ctx := c.Ctx(t, http.MethodGet, "payments", "checkout", "appconf", nil)
	c.GetResourceHandler(ctx)

	assert.Equal(t, yaml, string(ctx.Response.Body()),
		"content is opaque to this endpoint regardless of Lang")
}

func TestGetResource_EncryptedServesServerDecryptedPlaintextToAppAndAuthorizedHuman(t *testing.T) {
	c := handlertest.NewCore(t, handlertest.WithProject("payments", "checkout"))
	c.SeedResource(t, "secrets", true)

	create := c.Ctx(t, http.MethodPut, "payments", "checkout", "secrets",
		[]byte(`{"desc":"v1","secret_data":{"db_pass":"s3cr3t"},"local_version":0}`))
	c.CreateDeploymentHandler(create)
	require.Equal(t, 200, create.Response.StatusCode())

	deploy := c.Ctx(t, http.MethodPost, "payments", "checkout", "secrets", []byte(`{"version":"1"}`))
	c.DeployResourceHandler(deploy)
	require.Equal(t, 200, deploy.Response.StatusCode())

	// App token scoped to this project receives server-decrypted plaintext JSON.
	appCtx := c.CtxWithPrincipal(t, http.MethodGet, "payments", "checkout", "secrets", nil, &api.AuthPrincipal{
		Kind:        store.AuthTokenApp,
		ProjectKey:  c.Key(),
		Roles:       []string{api.RoleUser},
		AllowedApps: []string{string(c.Key())},
	})
	c.GetResourceHandler(appCtx)
	require.Equal(t, 200, appCtx.Response.StatusCode())
	assert.Equal(t, "true", string(appCtx.Response.Header.Peek("x-resource-encrypted")))
	assert.Equal(t, "true", string(appCtx.Response.Header.Peek("x-resource-decrypted")))
	assert.JSONEq(t, `{"db_pass":"s3cr3t"}`, string(appCtx.Response.Body()))

	// Human without view_encrypted/deploy_encrypted/super:* -> 403.
	noPermCtx := c.CtxWithPrincipal(t, http.MethodGet, "payments", "checkout", "secrets", nil, &api.AuthPrincipal{
		Kind:        store.AuthTokenUser,
		Email:       "viewer@sailor.local",
		Roles:       []string{api.RoleUser},
		Permissions: []string{api.PermViewDeploy},
		AllowedApps: []string{string(c.Key())},
	})
	c.GetResourceHandler(noPermCtx)
	assert.Equal(t, 403, noPermCtx.Response.StatusCode())
}
