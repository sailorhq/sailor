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

// CreateDeploymentHandler enforces that a resource's declared Lang, if it
// has a registered decoder, actually describes the submitted data -
// independent of whether a Gatekeeper script is attached. These tests lock
// that down; decode_test.go covers validateStructuredContent in isolation.

import (
	"encoding/json"
	"testing"

	"github.com/valyala/fasthttp"
)

func TestCreateDeploymentHandler_RejectsMalformedContentForDeclaredLang(t *testing.T) {
	sc, _ := newLifecycleTestCore(t, "ns", "app")
	createTestResource(t, sc, "ns", "app", "", "yaml-resource")

	// give it an explicit yaml Lang - default resource creation is json.
	settingCtx := newLifecycleCtx("ns", "app", "", "yaml-resource", []byte(`{"lang": "yaml"}`))
	sc.UpdateResourceSetting(settingCtx)
	if settingCtx.Response.StatusCode() != fasthttp.StatusOK {
		t.Fatalf("failed to set lang: status=%d body=%s", settingCtx.Response.StatusCode(), settingCtx.Response.Body())
	}

	body, _ := json.Marshal(map[string]any{
		"desc":          "v1",
		"data":          "not: valid: yaml: :",
		"local_version": 0,
	})
	ctx := newLifecycleCtx("ns", "app", "", "yaml-resource", body)
	sc.CreateDeploymentHandler(ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusBadRequest {
		t.Fatalf("expected 400 for malformed yaml, got %d body=%s", ctx.Response.StatusCode(), ctx.Response.Body())
	}
}

func TestCreateDeploymentHandler_RejectsMalformedContentEvenWithoutGatekeeperScript(t *testing.T) {
	sc, _ := newLifecycleTestCore(t, "ns", "app")
	// default Lang is json, and this resource has no gatekeeper_script at
	// all - structural validation must still run.
	createTestResource(t, sc, "ns", "app", "", "json-resource")

	body, _ := json.Marshal(map[string]any{
		"desc":          "v1",
		"data":          "not valid json",
		"local_version": 0,
	})
	ctx := newLifecycleCtx("ns", "app", "", "json-resource", body)
	sc.CreateDeploymentHandler(ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusBadRequest {
		t.Fatalf("expected 400 for malformed json, got %d body=%s", ctx.Response.StatusCode(), ctx.Response.Body())
	}
}

func TestCreateDeploymentHandler_AcceptsValidContentForDeclaredLang(t *testing.T) {
	sc, _ := newLifecycleTestCore(t, "ns", "app")
	createTestResource(t, sc, "ns", "app", "", "json-resource-2")

	body, _ := json.Marshal(map[string]any{
		"desc":          "v1",
		"data":          `{"replicas": 3}`,
		"local_version": 0,
	})
	ctx := newLifecycleCtx("ns", "app", "", "json-resource-2", body)
	sc.CreateDeploymentHandler(ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusOK {
		t.Fatalf("expected 200 for valid json, got %d body=%s", ctx.Response.StatusCode(), ctx.Response.Body())
	}
}

func TestCreateDeploymentHandler_UnknownLangIsUnrestricted(t *testing.T) {
	sc, _ := newLifecycleTestCore(t, "ns", "app")
	createTestResource(t, sc, "ns", "app", "", "text-resource")

	settingCtx := newLifecycleCtx("ns", "app", "", "text-resource", []byte(`{"lang": "text"}`))
	sc.UpdateResourceSetting(settingCtx)
	if settingCtx.Response.StatusCode() != fasthttp.StatusOK {
		t.Fatalf("failed to set lang: status=%d body=%s", settingCtx.Response.StatusCode(), settingCtx.Response.Body())
	}

	body, _ := json.Marshal(map[string]any{
		"desc":          "v1",
		"data":          "arbitrary free text, not structured at all",
		"local_version": 0,
	})
	ctx := newLifecycleCtx("ns", "app", "", "text-resource", body)
	sc.CreateDeploymentHandler(ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusOK {
		t.Fatalf("expected 200 for a lang with no registered decoder, got %d body=%s", ctx.Response.StatusCode(), ctx.Response.Body())
	}
}
