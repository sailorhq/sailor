package api_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/sailorhq/sailor/internal/api/handlertest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestGetResourceSetting_ReturnsTheDefaultBlock pins what a resource gets
// when its creator sent no "setting" key at all: v0 defaults the WHOLE block
// to {lang:"json", signals:null} in exactly that case (not whenever lang
// happens to be empty), and encrypted rides along as a sibling of the stored
// block, not nested inside it -- matching v0's GetResourceSettingResponse.
//
// Created through the real handler rather than the SeedResource fixture,
// because the default being tested is CreateResourceHandler's, not the
// store's -- SeedResource bypasses it on purpose.
func TestGetResourceSetting_ReturnsTheDefaultBlock(t *testing.T) {
	c := handlertest.NewCore(t, handlertest.WithProject("payments", "checkout"))

	create := c.Ctx(t, http.MethodPut, "payments", "checkout", "config", []byte(`{"encrypted":false}`))
	c.CreateResourceHandler(create)
	require.Equal(t, 200, create.Response.StatusCode())

	ctx := c.Ctx(t, http.MethodGet, "payments", "checkout", "config", nil)
	c.GetResourceSettingHandler(ctx)

	require.Equal(t, 200, ctx.Response.StatusCode())
	assert.JSONEq(t, `{"lang":"json","signals":null,"encrypted":false}`, string(ctx.Response.Body()))
}

// TestResourceSetting_SignalsRoundTripThroughUpdate is the property that
// matters most: Signals is not modelled anywhere else in v1 yet, so the ONLY
// thing proving it survives an update is the wire round trip itself.
func TestResourceSetting_SignalsRoundTripThroughUpdate(t *testing.T) {
	c := handlertest.NewCore(t, handlertest.WithProject("payments", "checkout"))
	c.SeedResource(t, "config", false)

	body := []byte(`{"lang":"json","signals":{"k8s":{"project_create":true,"resource_create":false,"deploy_create":true,"deploy":true}}}`)
	update := c.Ctx(t, http.MethodPost, "payments", "checkout", "config", body)
	c.UpdateResourceSettingHandler(update)
	require.Equal(t, 200, update.Response.StatusCode())
	assert.JSONEq(t, `{"message":"ok"}`, string(update.Response.Body()))

	get := c.Ctx(t, http.MethodGet, "payments", "checkout", "config", nil)
	c.GetResourceSettingHandler(get)
	require.Equal(t, 200, get.Response.StatusCode())
	assert.JSONEq(t,
		`{"lang":"json","signals":{"k8s":{"project_create":true,"resource_create":false,"deploy_create":true,"deploy":true}},"encrypted":false}`,
		string(get.Response.Body()))
}

// TestGetResourceSetting_EncryptedRidesAlongReadOnly matches v0's own
// comment on GetResourceSettingResponse: Encrypted lives on the resource
// itself, not inside the setting block, so it cannot be flipped back through
// the setting update endpoint.
func TestGetResourceSetting_EncryptedRidesAlongReadOnly(t *testing.T) {
	c := handlertest.NewCore(t, handlertest.WithProject("payments", "checkout"))
	c.SeedResource(t, "secret", true)

	update := c.Ctx(t, http.MethodPost, "payments", "checkout", "secret",
		[]byte(`{"lang":"json","signals":{}}`))
	c.UpdateResourceSettingHandler(update)
	require.Equal(t, 200, update.Response.StatusCode())

	get := c.Ctx(t, http.MethodGet, "payments", "checkout", "secret", nil)
	c.GetResourceSettingHandler(get)
	require.Equal(t, 200, get.Response.StatusCode())

	var out map[string]any
	require.NoError(t, json.Unmarshal(get.Response.Body(), &out))
	assert.Equal(t, true, out["encrypted"],
		"Encrypted is read from the resource, and the update body above never mentioned it")
}

func TestGetResourceSetting_UnknownResourceFails(t *testing.T) {
	c := handlertest.NewCore(t, handlertest.WithProject("payments", "checkout"))

	ctx := c.Ctx(t, http.MethodGet, "payments", "checkout", "nope", nil)
	c.GetResourceSettingHandler(ctx)

	assert.NotEqual(t, 200, ctx.Response.StatusCode())
}

func TestUpdateResourceSetting_UnknownResourceFails(t *testing.T) {
	c := handlertest.NewCore(t, handlertest.WithProject("payments", "checkout"))

	ctx := c.Ctx(t, http.MethodPost, "payments", "checkout", "nope", []byte(`{"lang":"json","signals":{}}`))
	c.UpdateResourceSettingHandler(ctx)

	assert.NotEqual(t, 200, ctx.Response.StatusCode())
}

func TestResourceSetting_RequiresAllThreeParams(t *testing.T) {
	c := handlertest.NewCore(t, handlertest.WithProject("payments", "checkout"))

	ctx := c.Ctx(t, http.MethodGet, "payments", "", "config", nil)
	c.GetResourceSettingHandler(ctx)

	assert.Equal(t, 400, ctx.Response.StatusCode())
}
