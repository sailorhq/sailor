// sailor
// Copyright (C) 2025 SailorHQ and Ashish Shekar (codekidX)

// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.

// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU General Public License for more details.

// You should have received a copy of the GNU General Public License
// along with this program.  If not, see <http://www.gnu.org/licenses/>.
package handlers

// create_encrypted/deploy_encrypted are checked in-handler (not via route
// RBACConstraints, since Encrypted isn't known until the resource/body is
// read) - these tests exercise that gate directly, with claims that omit
// the permission entirely (newLifecycleCtx's default claims grant it, so
// these build their own ctx to test the rejection path).

import (
	"encoding/json"
	"testing"

	"github.com/golang-jwt/jwt/v5"
	"github.com/valyala/fasthttp"
)

func newLifecycleCtxWithoutEncryptedPermissions(ns, app, kind, name string, body []byte) *fasthttp.RequestCtx {
	ctx := newLifecycleCtx(ns, app, kind, name, body)
	ctx.SetUserValue(SAILOR_CLAIMS_KEY, jwt.MapClaims{"email": "tester@sailor.dev", "permissions": []any{}})
	return ctx
}

func TestCreateResourceHandler_EncryptedWithoutPermissionReturns403(t *testing.T) {
	sc, _ := newLifecycleTestCore(t, "ns", "app")

	ctx := newLifecycleCtxWithoutEncryptedPermissions("ns", "app", "", "secret", []byte(`{"encrypted": true}`))
	sc.CreateResourceHandler(ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusForbidden {
		t.Fatalf("expected 403, got %d body=%s", ctx.Response.StatusCode(), ctx.Response.Body())
	}
}

func TestCreateResourceHandler_UnencryptedWithoutPermissionSucceeds(t *testing.T) {
	sc, _ := newLifecycleTestCore(t, "ns", "app")

	ctx := newLifecycleCtxWithoutEncryptedPermissions("ns", "app", "", "config", []byte(`{}`))
	sc.CreateResourceHandler(ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusOK {
		t.Fatalf("expected 200 (create_encrypted is only required for encrypted resources), got %d body=%s", ctx.Response.StatusCode(), ctx.Response.Body())
	}
}

func TestCreateDeploymentHandler_EncryptedWithoutPermissionReturns403(t *testing.T) {
	sc, _ := newLifecycleTestCore(t, "ns", "app")
	createTestResource(t, sc, "ns", "app", KindSecret, "")

	body, _ := json.Marshal(map[string]any{
		"desc":          "v1",
		"secret_data":   map[string]string{"api_key": "shh"},
		"local_version": 0,
	})
	ctx := newLifecycleCtxWithoutEncryptedPermissions("ns", "app", KindSecret, "", body)
	sc.CreateDeploymentHandler(ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusForbidden {
		t.Fatalf("expected 403, got %d body=%s", ctx.Response.StatusCode(), ctx.Response.Body())
	}
}

func TestDeployResourceHandler_EncryptedWithoutPermissionReturns403(t *testing.T) {
	sc, _ := newLifecycleTestCore(t, "ns", "app")
	createTestResource(t, sc, "ns", "app", KindSecret, "")
	createTestDeployment(t, sc, "ns", "app", KindSecret, "", "v1", 0, map[string]any{"secret_data": map[string]string{"api_key": "shh"}})

	ctx := newLifecycleCtxWithoutEncryptedPermissions("ns", "app", KindSecret, "", mustMarshalDeployVersion(t, "1"))
	sc.DeployResourceHandler(ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusForbidden {
		t.Fatalf("expected 403, got %d body=%s", ctx.Response.StatusCode(), ctx.Response.Body())
	}
}

func mustMarshalDeployVersion(t *testing.T, version string) []byte {
	t.Helper()
	b, err := json.Marshal(DeployResourceRequest{Version: version})
	if err != nil {
		t.Fatalf("failed to marshal deploy request: %v", err)
	}
	return b
}
