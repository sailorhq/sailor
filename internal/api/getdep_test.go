package api_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ---------------------------------------------------------------------------
// GetDeploymentContent
// ---------------------------------------------------------------------------

func TestGetDeploymentContent_ReturnsPlaintextContentAndLang(t *testing.T) {
	c := newCore(t)
	c.SeedResourceWithLang(t, "config", "json")
	c.SeedRelease(t, "config", 0, `{"n":1}`)

	ctx := c.Ctx(t, http.MethodGet, "payments", "checkout", "config", nil)
	ctx.SetUserValue("version", "1")
	c.GetDeploymentContentHandler(ctx)

	require.Equal(t, 200, ctx.Response.StatusCode(), "body=%s", ctx.Response.Body())

	var out struct {
		Version   string `json:"version"`
		Content   string `json:"content"`
		Lang      string `json:"lang"`
		Encrypted bool   `json:"encrypted"`
	}
	require.NoError(t, json.Unmarshal(ctx.Response.Body(), &out))
	assert.Equal(t, "1", out.Version)
	assert.JSONEq(t, `{"n":1}`, out.Content)
	assert.Equal(t, "json", out.Lang)
	assert.False(t, out.Encrypted)
}

// TestGetDeploymentContent_EncryptedResourceIsDecrypted proves this endpoint
// never serves ciphertext -- it must decrypt the same way DeployResourceHandler
// does before handing content to a plug.
func TestGetDeploymentContent_EncryptedResourceIsDecrypted(t *testing.T) {
	c := newCore(t)
	c.SeedResource(t, "secrets", true)

	create := c.Ctx(t, http.MethodPut, "payments", "checkout", "secrets",
		[]byte(`{"desc":"v1","secret_data":{"api_key":"shh-do-not-tell"},"local_version":0}`))
	c.CreateDeploymentHandler(create)
	require.Equal(t, 200, create.Response.StatusCode(), "body=%s", create.Response.Body())

	ctx := c.Ctx(t, http.MethodGet, "payments", "checkout", "secrets", nil)
	ctx.SetUserValue("version", "1")
	c.GetDeploymentContentHandler(ctx)

	require.Equal(t, 200, ctx.Response.StatusCode(), "body=%s", ctx.Response.Body())

	var out struct {
		Content   string `json:"content"`
		Encrypted bool   `json:"encrypted"`
	}
	require.NoError(t, json.Unmarshal(ctx.Response.Body(), &out))
	assert.True(t, out.Encrypted)

	var secrets map[string]string
	require.NoError(t, json.Unmarshal([]byte(out.Content), &secrets),
		"content must be the decrypted plaintext secret map, not an envelope-encrypted blob")
	assert.Equal(t, map[string]string{"api_key": "shh-do-not-tell"}, secrets)
}

func TestGetDeploymentContent_UnknownVersionFails(t *testing.T) {
	c := newCore(t)
	c.SeedResource(t, "config", false)
	c.SeedRelease(t, "config", 0, `{"n":1}`)

	ctx := c.Ctx(t, http.MethodGet, "payments", "checkout", "config", nil)
	ctx.SetUserValue("version", "999")
	c.GetDeploymentContentHandler(ctx)

	assert.NotEqual(t, 200, ctx.Response.StatusCode())
}

func TestGetDeploymentContent_NonNumericVersionIs400(t *testing.T) {
	c := newCore(t)
	c.SeedResource(t, "config", false)

	ctx := c.Ctx(t, http.MethodGet, "payments", "checkout", "config", nil)
	ctx.SetUserValue("version", "abc")
	c.GetDeploymentContentHandler(ctx)

	assert.Equal(t, 400, ctx.Response.StatusCode())
	assert.Equal(t, "version must be a number", msg(t, ctx.Response.Body()))
}
