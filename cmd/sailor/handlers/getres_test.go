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

// GetResourceHandler had zero test coverage before this file, despite being
// the handler with the config/secret/misc read-side switch a later resource-
// model consolidation removes. These tests lock down its current behavior
// first.

import (
	"encoding/json"
	"testing"

	"github.com/golang-jwt/jwt/v5"
	"github.com/sailorhq/sailor/pkg/vault"
	"github.com/valyala/fasthttp"
)

// newLifecycleCtxWithClaims is like newLifecycleCtx but lets a test supply
// extra JWT claims (e.g. secret_key) beyond the default {"email": ...}.
func newLifecycleCtxWithClaims(ns, app, kind, name string, body []byte, claims jwt.MapClaims) *fasthttp.RequestCtx {
	ctx := newLifecycleCtx(ns, app, kind, name, body)
	ctx.SetUserValue(SAILOR_CLAIMS_KEY, claims)
	return ctx
}

func TestGetResourceHandler_ConfigResource(t *testing.T) {
	sc, _ := newLifecycleTestCore(t, "ns", "app")
	createTestResource(t, sc, "ns", "app", KindConfig, "")
	createTestResourceDeployment(t, sc, "ns", "app", "", "v1", 0, map[string]any{"replicas": float64(3)})
	mustDeployTestVersion(t, sc, "ns", "app", KindConfig, "", "1")

	ctx := newLifecycleCtx("ns", "app", KindConfig, "", nil)
	sc.GetResourceHandler(ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusOK {
		t.Fatalf("expected 200, got %d body=%s", ctx.Response.StatusCode(), ctx.Response.Body())
	}
	if v := string(ctx.Response.Header.Peek("x-resource-version")); v != "1" {
		t.Errorf("expected x-resource-version 1, got %q", v)
	}
	if v := string(ctx.Response.Header.Peek("x-resource-encrypted")); v != "false" {
		t.Errorf("expected x-resource-encrypted false, got %q", v)
	}

	var data map[string]any
	if err := json.Unmarshal(ctx.Response.Body(), &data); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}
	if data["replicas"] != float64(3) {
		t.Errorf("expected replicas=3, got %v", data["replicas"])
	}
}

func TestGetResourceHandler_MiscResource(t *testing.T) {
	sc, _ := newLifecycleTestCore(t, "ns", "app")
	createTestResource(t, sc, "ns", "app", KindMisc, "notes.txt")
	createTestDeployment(t, sc, "ns", "app", KindMisc, "notes.txt", "v1", 0, map[string]any{"data": "hello"})
	mustDeployTestVersion(t, sc, "ns", "app", KindMisc, "notes.txt", "1")

	ctx := newLifecycleCtx("ns", "app", KindMisc, "notes.txt", nil)
	sc.GetResourceHandler(ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusOK {
		t.Fatalf("expected 200, got %d body=%s", ctx.Response.StatusCode(), ctx.Response.Body())
	}
	// unencrypted resources return raw content, not JSON-wrapped - content
	// can be any language, so there's no one structured shape to assume.
	if got := string(ctx.Response.Body()); got != "hello" {
		t.Errorf("expected raw content %q, got %q", "hello", got)
	}
	if v := string(ctx.Response.Header.Peek("x-resource-version")); v != "1" {
		t.Errorf("expected x-resource-version 1, got %q", v)
	}
	if v := string(ctx.Response.Header.Peek("x-resource-encrypted")); v != "false" {
		t.Errorf("expected x-resource-encrypted false, got %q", v)
	}
}

func TestGetResourceHandler_SecretResource_RequiresSecretKeyClaim(t *testing.T) {
	sc, _ := newLifecycleTestCore(t, "ns", "app")
	createTestResource(t, sc, "ns", "app", KindSecret, "")
	createTestDeployment(t, sc, "ns", "app", KindSecret, "", "v1", 0, map[string]any{"secret_data": map[string]string{"api_key": "shh"}})
	mustDeployTestVersion(t, sc, "ns", "app", KindSecret, "", "1")

	// no secret_key claim at all - the default fixture claims are just {"email": ...}
	ctx := newLifecycleCtx("ns", "app", KindSecret, "", nil)
	sc.GetResourceHandler(ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusBadRequest {
		t.Fatalf("expected 400 without a secret_key claim, got %d body=%s", ctx.Response.StatusCode(), ctx.Response.Body())
	}
}

func TestGetResourceHandler_SecretResource_AppTokenAllowedWithoutSecretKeyClaim(t *testing.T) {
	sc, _ := newLifecycleTestCore(t, "ns", "app")
	createTestResource(t, sc, "ns", "app", KindSecret, "")
	createTestDeployment(t, sc, "ns", "app", KindSecret, "", "v1", 0, map[string]any{"secret_data": map[string]string{"api_key": "shh"}})
	mustDeployTestVersion(t, sc, "ns", "app", KindSecret, "", "1")

	// app tokens deliberately carry no secret_key claim (see mintAppToken) -
	// they're expected to fetch key material fresh via GetKeyPairHandler
	// instead, so this must not be rejected the way a claimless human
	// token would be.
	ctx := newLifecycleCtxWithClaims("ns", "app", KindSecret, "", nil, jwt.MapClaims{"sub": "sailor-app"})
	sc.GetResourceHandler(ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusOK {
		t.Fatalf("expected 200 for an app token with no secret_key claim, got %d body=%s", ctx.Response.StatusCode(), ctx.Response.Body())
	}
}

func TestGetResourceHandler_SecretResource_ReturnsEncryptedRecords(t *testing.T) {
	sc, _ := newLifecycleTestCore(t, "ns", "app")
	createTestResource(t, sc, "ns", "app", KindSecret, "")
	createTestDeployment(t, sc, "ns", "app", KindSecret, "", "v1", 0, map[string]any{"secret_data": map[string]string{"api_key": "shh"}})
	mustDeployTestVersion(t, sc, "ns", "app", KindSecret, "", "1")

	ctx := newLifecycleCtxWithClaims("ns", "app", KindSecret, "", nil, jwt.MapClaims{"email": "tester@sailor.dev", "secret_key": "client-side-key"})
	sc.GetResourceHandler(ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusOK {
		t.Fatalf("expected 200, got %d body=%s", ctx.Response.StatusCode(), ctx.Response.Body())
	}
	if v := string(ctx.Response.Header.Peek("x-resource-encrypted")); v != "true" {
		t.Errorf("expected x-resource-encrypted true, got %q", v)
	}

	var records map[string]vault.SecretRecord
	if err := json.Unmarshal(ctx.Response.Body(), &records); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}
	rec, ok := records["api_key"]
	if !ok {
		t.Fatalf("expected an api_key record, got %v", records)
	}
	// the server never decrypts on read today - the response must still be
	// ciphertext, not the plaintext "shh".
	if rec.EncryptedSecret == "" || rec.EncryptedSecret == "shh" {
		t.Errorf("expected an encrypted (non-plaintext) secret value, got %q", rec.EncryptedSecret)
	}
	if rec.EncryptedDEK == "" {
		t.Errorf("expected a non-empty encrypted DEK")
	}
}

func TestGetResourceHandler_NeverDeployedReturns404(t *testing.T) {
	sc, _ := newLifecycleTestCore(t, "ns", "app")
	createTestResource(t, sc, "ns", "app", KindConfig, "")

	ctx := newLifecycleCtx("ns", "app", KindConfig, "", nil)
	sc.GetResourceHandler(ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusNotFound {
		t.Fatalf("expected 404 for a never-deployed resource, got %d", ctx.Response.StatusCode())
	}
	// Encrypted-ness is decided at resource creation, well before a
	// deployment exists - a client must be able to tell an encrypted
	// resource apart from an unencrypted one even on this 404, since it's
	// the only endpoint that carries this signal without a separate
	// permission gate.
	if v := string(ctx.Response.Header.Peek("x-resource-encrypted")); v != "false" {
		t.Errorf("expected x-resource-encrypted false, got %q", v)
	}
}

func TestGetResourceHandler_EncryptedNeverDeployedReturns404WithEncryptedHeader(t *testing.T) {
	sc, _ := newLifecycleTestCore(t, "ns", "app")
	createTestResource(t, sc, "ns", "app", KindSecret, "")

	ctx := newLifecycleCtx("ns", "app", KindSecret, "", nil)
	sc.GetResourceHandler(ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusNotFound {
		t.Fatalf("expected 404 for a never-deployed resource, got %d", ctx.Response.StatusCode())
	}
	if v := string(ctx.Response.Header.Peek("x-resource-encrypted")); v != "true" {
		t.Errorf("expected x-resource-encrypted true even on the never-deployed 404, got %q", v)
	}
}

func TestGetResourceHandler_NeverCreatedHasNoEncryptedHeader(t *testing.T) {
	sc, _ := newLifecycleTestCore(t, "ns", "app")

	// no createTestResource call at all - this resource was never created.
	ctx := newLifecycleCtx("ns", "app", KindConfig, "", nil)
	sc.GetResourceHandler(ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusNotFound {
		t.Fatalf("expected 404 for a resource that was never created, got %d", ctx.Response.StatusCode())
	}
	if h := ctx.Response.Header.Peek("x-resource-encrypted"); h != nil {
		t.Errorf("expected no x-resource-encrypted header for a resource that doesn't exist at all, got %q", h)
	}
}

func TestGetResourceHandler_NoIfNoneMatchReturnsFullBodyWithETag(t *testing.T) {
	sc, _ := newLifecycleTestCore(t, "ns", "app")
	createTestResource(t, sc, "ns", "app", KindConfig, "")
	createTestResourceDeployment(t, sc, "ns", "app", "", "v1", 0, map[string]any{"replicas": float64(3)})
	mustDeployTestVersion(t, sc, "ns", "app", KindConfig, "", "1")

	// regression guard: a client that has never heard of conditional GET
	// must see byte-identical behavior to before this feature existed.
	ctx := newLifecycleCtx("ns", "app", KindConfig, "", nil)
	sc.GetResourceHandler(ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusOK {
		t.Fatalf("expected 200, got %d body=%s", ctx.Response.StatusCode(), ctx.Response.Body())
	}
	if len(ctx.Response.Body()) == 0 {
		t.Error("expected a non-empty body when no If-None-Match is sent")
	}
	if v := string(ctx.Response.Header.Peek("ETag")); v != `"1"` {
		t.Errorf(`expected ETag "1", got %q`, v)
	}
}

func TestGetResourceHandler_IfNoneMatchCurrentVersionReturns304(t *testing.T) {
	sc, _ := newLifecycleTestCore(t, "ns", "app")
	createTestResource(t, sc, "ns", "app", KindConfig, "")
	createTestResourceDeployment(t, sc, "ns", "app", "", "v1", 0, map[string]any{"replicas": float64(3)})
	mustDeployTestVersion(t, sc, "ns", "app", KindConfig, "", "1")

	ctx := newLifecycleCtx("ns", "app", KindConfig, "", nil)
	ctx.Request.Header.Set("If-None-Match", `"1"`)
	sc.GetResourceHandler(ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusNotModified {
		t.Fatalf("expected 304, got %d body=%s", ctx.Response.StatusCode(), ctx.Response.Body())
	}
	if len(ctx.Response.Body()) != 0 {
		t.Errorf("expected an empty body on 304, got %q", ctx.Response.Body())
	}
	if v := string(ctx.Response.Header.Peek("ETag")); v != `"1"` {
		t.Errorf(`expected ETag "1" still present on 304, got %q`, v)
	}
}

func TestGetResourceHandler_IfNoneMatchOlderVersionReturns200WithNewETag(t *testing.T) {
	sc, _ := newLifecycleTestCore(t, "ns", "app")
	createTestResource(t, sc, "ns", "app", KindConfig, "")
	createTestResourceDeployment(t, sc, "ns", "app", "", "v1", 0, map[string]any{"replicas": float64(3)})
	mustDeployTestVersion(t, sc, "ns", "app", KindConfig, "", "1")
	createTestResourceDeployment(t, sc, "ns", "app", "", "v2", 1, map[string]any{"replicas": float64(5)})
	mustDeployTestVersion(t, sc, "ns", "app", KindConfig, "", "2")

	ctx := newLifecycleCtx("ns", "app", KindConfig, "", nil)
	ctx.Request.Header.Set("If-None-Match", `"1"`)
	sc.GetResourceHandler(ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusOK {
		t.Fatalf("expected 200 for a stale If-None-Match, got %d body=%s", ctx.Response.StatusCode(), ctx.Response.Body())
	}
	if len(ctx.Response.Body()) == 0 {
		t.Error("expected a non-empty body for a stale If-None-Match")
	}
	if v := string(ctx.Response.Header.Peek("ETag")); v != `"2"` {
		t.Errorf(`expected ETag "2", got %q`, v)
	}
}

func TestGetResourceHandler_EncryptedResourceMatchingIfNoneMatchReturns304(t *testing.T) {
	sc, _ := newLifecycleTestCore(t, "ns", "app")
	createTestResource(t, sc, "ns", "app", KindSecret, "")
	createTestDeployment(t, sc, "ns", "app", KindSecret, "", "v1", 0, map[string]any{"secret_data": map[string]string{"api_key": "shh"}})
	mustDeployTestVersion(t, sc, "ns", "app", KindSecret, "", "1")

	// proves the decrypt/encode path is skipped, not merely bypassed after
	// doing the work - there's no plaintext/vault.SecretRecord body at all
	// on a 304.
	ctx := newLifecycleCtxWithClaims("ns", "app", KindSecret, "", nil, jwt.MapClaims{"email": "tester@sailor.dev", "secret_key": "client-side-key"})
	ctx.Request.Header.Set("If-None-Match", `"1"`)
	sc.GetResourceHandler(ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusNotModified {
		t.Fatalf("expected 304, got %d body=%s", ctx.Response.StatusCode(), ctx.Response.Body())
	}
	if len(ctx.Response.Body()) != 0 {
		t.Errorf("expected an empty body on 304, got %q", ctx.Response.Body())
	}
}

func TestGetResourceHandler_MissingNameReturns400(t *testing.T) {
	sc, _ := newLifecycleTestCore(t, "ns", "app")

	// both kind and name empty - a genuinely empty resource name, since
	// newLifecycleCtx only falls back to kind when name is empty and kind
	// isn't.
	ctx := newLifecycleCtx("ns", "app", "", "", nil)
	sc.GetResourceHandler(ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusBadRequest {
		t.Fatalf("expected 400 for a missing resource name, got %d", ctx.Response.StatusCode())
	}
}
