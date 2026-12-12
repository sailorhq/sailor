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

// These tests exercise the Gatekeeper script end-to-end through the real
// handlers (CreateResourceHandler -> UpdateResourceGatekeeperScriptHandler ->
// CreateDeploymentHandler / TestResourceGatekeeperScriptHandler), reusing
// the fixtures from deployment_lifecycle_test.go.

import (
	"encoding/json"
	"testing"

	"github.com/sailorhq/sailor/internal/types"
	"github.com/valyala/fasthttp"
)

func mustSetTestGatekeeperScript(t *testing.T, sc *SailorCore, ns, app, kind, name, script string) {
	t.Helper()
	ctx := newLifecycleCtx(ns, app, kind, name, []byte(script))
	sc.UpdateResourceGatekeeperScriptHandler(ctx)
	if ctx.Response.StatusCode() != fasthttp.StatusOK {
		t.Fatalf("set gatekeeper script failed: status=%d body=%s", ctx.Response.StatusCode(), ctx.Response.Body())
	}
}

func TestCreateDeployment_BlockedByGatekeeperScript(t *testing.T) {
	sc, _ := newLifecycleTestCore(t, "ns", "app")
	createTestResource(t, sc, "ns", "app", KindConfig, "")

	mustSetTestGatekeeperScript(t, sc, "ns", "app", KindConfig, "", `
		gatekeep.assert(rs.enabled, 'enabled is required');
	`)

	data, _ := json.Marshal(map[string]any{"replicas": "1"})
	body, _ := json.Marshal(map[string]any{
		"desc":          "v1",
		"data":          string(data),
		"local_version": 0,
	})
	ctx := newLifecycleCtx("ns", "app", KindConfig, "", body)
	sc.CreateDeploymentHandler(ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusBadRequest {
		t.Fatalf("expected 400, got %d body=%s", ctx.Response.StatusCode(), ctx.Response.Body())
	}

	var resp ResponseMessage
	if err := json.Unmarshal(ctx.Response.Body(), &resp); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}
	if resp.Message != "enabled is required" {
		t.Errorf("expected the script's rejection message, got %q", resp.Message)
	}
}

func TestCreateDeployment_PassesGatekeeperScript(t *testing.T) {
	sc, _ := newLifecycleTestCore(t, "ns", "app")
	createTestResource(t, sc, "ns", "app", KindConfig, "")

	mustSetTestGatekeeperScript(t, sc, "ns", "app", KindConfig, "", `
		gatekeep.assert(check(rs.replicas, "required,numeric"), 'replicas must be required and numeric');
	`)

	version := createTestResourceDeployment(t, sc, "ns", "app", "", "v1", 0, map[string]any{"replicas": "3"})
	if version != 1 {
		t.Errorf("expected version 1, got %d", version)
	}
}

func TestCreateDeployment_WarningsDoNotBlock(t *testing.T) {
	sc, _ := newLifecycleTestCore(t, "ns", "app")
	createTestResource(t, sc, "ns", "app", KindConfig, "")

	mustSetTestGatekeeperScript(t, sc, "ns", "app", KindConfig, "", `
		gatekeep.warn(rs.replicas < 10, 'replica count unusually high');
	`)

	data, _ := json.Marshal(map[string]any{"replicas": 20})
	body, _ := json.Marshal(map[string]any{
		"desc":          "v1",
		"data":          string(data),
		"local_version": 0,
	})
	ctx := newLifecycleCtx("ns", "app", KindConfig, "", body)
	sc.CreateDeploymentHandler(ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusOK {
		t.Fatalf("expected a warning-only script to not block, got %d body=%s", ctx.Response.StatusCode(), ctx.Response.Body())
	}

	var resp CreateDeploymentResponse
	if err := json.Unmarshal(ctx.Response.Body(), &resp); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}
	if resp.Version != 1 {
		t.Errorf("expected version 1, got %d", resp.Version)
	}
	if len(resp.Warnings) != 1 || resp.Warnings[0] != "replica count unusually high" {
		t.Errorf("expected the warning to ride along on the response, got %v", resp.Warnings)
	}
}

func TestDeployResourceHandler_ForwardActivateBlockedByGatekeeperScript(t *testing.T) {
	sc, _ := newLifecycleTestCore(t, "ns", "app")
	createTestResource(t, sc, "ns", "app", KindConfig, "")

	// created before any script existed, so it's allowed through creation...
	createTestResourceDeployment(t, sc, "ns", "app", "", "v1", 0, map[string]any{"replicas": 20})

	// ...but activating it must be re-validated against the current script.
	mustSetTestGatekeeperScript(t, sc, "ns", "app", KindConfig, "", `
		gatekeep.assert(rs.replicas < 10, 'replicas must be under 10');
	`)

	ctx := deployTestVersion(sc, "ns", "app", KindConfig, "", "1")
	if ctx.Response.StatusCode() != fasthttp.StatusBadRequest {
		t.Fatalf("expected activation to be blocked, got %d body=%s", ctx.Response.StatusCode(), ctx.Response.Body())
	}

	var resp ResponseMessage
	if err := json.Unmarshal(ctx.Response.Body(), &resp); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}
	if resp.Message != "replicas must be under 10" {
		t.Errorf("expected the script's rejection message, got %q", resp.Message)
	}

	// nothing should have activated
	deployments := getTestDeployments(t, sc, "ns", "app", KindConfig, "")
	if deployments.ActiveVersion != "" {
		t.Errorf("expected no active version after a blocked activation, got %q", deployments.ActiveVersion)
	}
}

func TestDeployResourceHandler_RollbackBlockedByTightenedGatekeeperScript(t *testing.T) {
	sc, _ := newLifecycleTestCore(t, "ns", "app")
	createTestResource(t, sc, "ns", "app", KindConfig, "")

	// v1 created and activated before any script existed.
	createTestResourceDeployment(t, sc, "ns", "app", "", "v1", 0, map[string]any{"replicas": 20})
	mustDeployTestVersion(t, sc, "ns", "app", KindConfig, "", "1")

	// v2 created and activated, still no script.
	createTestResourceDeployment(t, sc, "ns", "app", "", "v2", 1, map[string]any{"replicas": 2})
	mustDeployTestVersion(t, sc, "ns", "app", KindConfig, "", "2")

	// script tightened after the fact - v1's content (replicas: 20) would
	// now fail it, even though it was fine when it was created and first
	// activated.
	mustSetTestGatekeeperScript(t, sc, "ns", "app", KindConfig, "", `
		gatekeep.assert(rs.replicas < 10, 'replicas must be under 10');
	`)

	ctx := deployTestVersion(sc, "ns", "app", KindConfig, "", "1")
	if ctx.Response.StatusCode() != fasthttp.StatusBadRequest {
		t.Fatalf("expected rollback to be blocked, got %d body=%s", ctx.Response.StatusCode(), ctx.Response.Body())
	}

	var resp ResponseMessage
	if err := json.Unmarshal(ctx.Response.Body(), &resp); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}
	if resp.Message != "replicas must be under 10" {
		t.Errorf("expected the script's rejection message, got %q", resp.Message)
	}

	// v2 must still be active - the blocked rollback must not have gone
	// through, in whole or in part.
	deployments := getTestDeployments(t, sc, "ns", "app", KindConfig, "")
	if deployments.ActiveVersion != "2" {
		t.Errorf("expected version 2 to still be active after a blocked rollback, got %q", deployments.ActiveVersion)
	}
	if len(deployments.Deployments) != 2 {
		t.Errorf("expected no new deployment version to have been created by the blocked rollback, got %d: %v", len(deployments.Deployments), deployments.Deployments)
	}
}

func TestDeployResourceHandler_WarningsDoNotBlockActivation(t *testing.T) {
	sc, _ := newLifecycleTestCore(t, "ns", "app")
	createTestResource(t, sc, "ns", "app", KindConfig, "")

	createTestResourceDeployment(t, sc, "ns", "app", "", "v1", 0, map[string]any{"replicas": 20})
	mustSetTestGatekeeperScript(t, sc, "ns", "app", KindConfig, "", `
		gatekeep.warn(rs.replicas < 10, 'replica count unusually high');
	`)

	ctx := deployTestVersion(sc, "ns", "app", KindConfig, "", "1")
	if ctx.Response.StatusCode() != fasthttp.StatusOK {
		t.Fatalf("expected a warning-only script to not block activation, got %d body=%s", ctx.Response.StatusCode(), ctx.Response.Body())
	}

	var resp DeployResourceResponse
	if err := json.Unmarshal(ctx.Response.Body(), &resp); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}
	if len(resp.Warnings) != 1 || resp.Warnings[0] != "replica count unusually high" {
		t.Errorf("expected the warning to ride along on the response, got %v", resp.Warnings)
	}

	deployments := getTestDeployments(t, sc, "ns", "app", KindConfig, "")
	if deployments.ActiveVersion != "1" {
		t.Errorf("expected version 1 to be active despite the warning, got %q", deployments.ActiveVersion)
	}
}

func TestCreateDeployment_EmptyGatekeeperScriptSkipsValidation(t *testing.T) {
	sc, _ := newLifecycleTestCore(t, "ns", "app")
	createTestResource(t, sc, "ns", "app", KindConfig, "")

	// no gatekeeper script set at all — any config data should be accepted,
	// exactly like before this feature existed.
	version := createTestResourceDeployment(t, sc, "ns", "app", "", "v1", 0, map[string]any{"anything": "goes"})
	if version != 1 {
		t.Errorf("expected version 1, got %d", version)
	}
}

func TestUpdateResourceGatekeeperScriptHandler_RejectsSyntaxError(t *testing.T) {
	sc, _ := newLifecycleTestCore(t, "ns", "app")
	createTestResource(t, sc, "ns", "app", KindConfig, "")

	ctx := newLifecycleCtx("ns", "app", KindConfig, "", []byte(`if (true) {`))
	sc.UpdateResourceGatekeeperScriptHandler(ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusBadRequest {
		t.Fatalf("expected 400 for a syntactically invalid script, got %d body=%s", ctx.Response.StatusCode(), ctx.Response.Body())
	}
}

func TestTestResourceGatekeeperScriptHandler_DryRun(t *testing.T) {
	sc, _ := newLifecycleTestCore(t, "ns", "app")
	createTestResource(t, sc, "ns", "app", KindConfig, "")

	body, _ := json.Marshal(TestGatekeeperRequest{
		Script:     `gatekeep.assert(rs.enabled, 'enabled is required');`,
		SampleData: map[string]any{"enabled": false},
	})

	ctx := newLifecycleCtx("ns", "app", KindConfig, "", body)
	sc.TestResourceGatekeeperScriptHandler(ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusOK {
		t.Fatalf("expected 200, got %d body=%s", ctx.Response.StatusCode(), ctx.Response.Body())
	}

	var resp TestGatekeeperResponse
	if err := json.Unmarshal(ctx.Response.Body(), &resp); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}
	if resp.Passed {
		t.Errorf("expected passed=false for a rejecting script")
	}
	if len(resp.Messages) != 1 || resp.Messages[0].Severity != "error" || resp.Messages[0].Message != "enabled is required" {
		t.Errorf("unexpected messages: %v", resp.Messages)
	}

	// prove it's side-effect free: no deployment was created and no script
	// was persisted to the resource.
	deployments := getTestDeployments(t, sc, "ns", "app", KindConfig, "")
	if len(deployments.Deployments) != 0 {
		t.Errorf("dry-run must not create a deployment, found %d", len(deployments.Deployments))
	}

	getCtx := newLifecycleCtx("ns", "app", KindConfig, "", nil)
	sc.GetResourceGatekeeperScriptHandler(getCtx)
	if getCtx.Response.StatusCode() != fasthttp.StatusNotFound {
		t.Errorf("dry-run must not persist a script, expected 404 on GET, got %d", getCtx.Response.StatusCode())
	}
}

func TestTestResourceGatekeeperScriptHandler_PassingScript(t *testing.T) {
	sc, _ := newLifecycleTestCore(t, "ns", "app")
	createTestResource(t, sc, "ns", "app", KindConfig, "")

	body, _ := json.Marshal(TestGatekeeperRequest{
		Script:     `required('present');`,
		SampleData: map[string]any{"anything": "goes"},
	})

	ctx := newLifecycleCtx("ns", "app", KindConfig, "", body)
	sc.TestResourceGatekeeperScriptHandler(ctx)

	var resp TestGatekeeperResponse
	if err := json.Unmarshal(ctx.Response.Body(), &resp); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}
	if !resp.Passed {
		t.Errorf("expected passed=true, got %+v", resp)
	}
}

func TestUpdateResourceGatekeeperScriptHandler_PreservesPreviousScriptInHistory(t *testing.T) {
	sc, _ := newLifecycleTestCore(t, "ns", "app")
	createTestResource(t, sc, "ns", "app", KindConfig, "")

	mustSetTestGatekeeperScript(t, sc, "ns", "app", KindConfig, "", `required(rs.a);`)
	mustSetTestGatekeeperScript(t, sc, "ns", "app", KindConfig, "", `required(rs.b);`)

	historyCtx := newLifecycleCtx("ns", "app", KindConfig, "", nil)
	sc.GetResourceGatekeeperScriptHistoryHandler(historyCtx)
	if historyCtx.Response.StatusCode() != fasthttp.StatusOK {
		t.Fatalf("expected 200, got %d body=%s", historyCtx.Response.StatusCode(), historyCtx.Response.Body())
	}

	var history []types.GatekeeperScriptHistory
	if err := json.Unmarshal(historyCtx.Response.Body(), &history); err != nil {
		t.Fatalf("failed to unmarshal history: %v", err)
	}
	if len(history) != 1 {
		t.Fatalf("expected 1 history entry (the first script), got %d: %v", len(history), history)
	}
	if history[0].Script != `required(rs.a);` {
		t.Errorf("expected the first script to be preserved, got %q", history[0].Script)
	}
	if history[0].UpdatedBy != "tester@sailor.dev" {
		t.Errorf("expected updated_by to be recorded, got %q", history[0].UpdatedBy)
	}

	// currently-active script is the second one, not duplicated into history
	getCtx := newLifecycleCtx("ns", "app", KindConfig, "", nil)
	sc.GetResourceGatekeeperScriptHandler(getCtx)
	if string(getCtx.Response.Body()) != `required(rs.b);` {
		t.Errorf("expected the active script to be the latest one, got %q", getCtx.Response.Body())
	}
}

func TestUpdateResourceGatekeeperScriptHandler_FirstSaveCreatesNoHistory(t *testing.T) {
	sc, _ := newLifecycleTestCore(t, "ns", "app")
	createTestResource(t, sc, "ns", "app", KindConfig, "")

	mustSetTestGatekeeperScript(t, sc, "ns", "app", KindConfig, "", `required(rs.a);`)

	historyCtx := newLifecycleCtx("ns", "app", KindConfig, "", nil)
	sc.GetResourceGatekeeperScriptHistoryHandler(historyCtx)

	var history []types.GatekeeperScriptHistory
	if err := json.Unmarshal(historyCtx.Response.Body(), &history); err != nil {
		t.Fatalf("failed to unmarshal history: %v", err)
	}
	if len(history) != 0 {
		t.Errorf("expected no history entries (nothing to preserve on the first save), got %d: %v", len(history), history)
	}
}

func TestGetResourceGatekeeperScriptHistoryHandler_NoHistoryReturnsEmptyList(t *testing.T) {
	sc, _ := newLifecycleTestCore(t, "ns", "app")
	createTestResource(t, sc, "ns", "app", KindConfig, "")

	historyCtx := newLifecycleCtx("ns", "app", KindConfig, "", nil)
	sc.GetResourceGatekeeperScriptHistoryHandler(historyCtx)

	if historyCtx.Response.StatusCode() != fasthttp.StatusOK {
		t.Fatalf("expected 200 even with no history, got %d", historyCtx.Response.StatusCode())
	}

	var history []types.GatekeeperScriptHistory
	if err := json.Unmarshal(historyCtx.Response.Body(), &history); err != nil {
		t.Fatalf("failed to unmarshal history: %v", err)
	}
	if len(history) != 0 {
		t.Errorf("expected an empty list, got %v", history)
	}
}

func TestUpdateResourceGatekeeperScriptHandler_HistoryNewestFirst(t *testing.T) {
	sc, _ := newLifecycleTestCore(t, "ns", "app")
	createTestResource(t, sc, "ns", "app", KindConfig, "")

	mustSetTestGatekeeperScript(t, sc, "ns", "app", KindConfig, "", `required(rs.a);`)
	mustSetTestGatekeeperScript(t, sc, "ns", "app", KindConfig, "", `required(rs.b);`)
	mustSetTestGatekeeperScript(t, sc, "ns", "app", KindConfig, "", `required(rs.c);`)

	historyCtx := newLifecycleCtx("ns", "app", KindConfig, "", nil)
	sc.GetResourceGatekeeperScriptHistoryHandler(historyCtx)

	var history []types.GatekeeperScriptHistory
	if err := json.Unmarshal(historyCtx.Response.Body(), &history); err != nil {
		t.Fatalf("failed to unmarshal history: %v", err)
	}
	if len(history) != 2 {
		t.Fatalf("expected 2 history entries (a, b - c is still active), got %d: %v", len(history), history)
	}
	if history[0].Script != `required(rs.b);` || history[1].Script != `required(rs.a);` {
		t.Errorf("expected newest-first order [b, a], got %v", history)
	}
}

func TestTestResourceGatekeeperScriptHandler_MissingScript(t *testing.T) {
	sc, _ := newLifecycleTestCore(t, "ns", "app")
	createTestResource(t, sc, "ns", "app", KindConfig, "")

	body, _ := json.Marshal(TestGatekeeperRequest{SampleData: map[string]any{}})
	ctx := newLifecycleCtx("ns", "app", KindConfig, "", body)
	sc.TestResourceGatekeeperScriptHandler(ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusBadRequest {
		t.Fatalf("expected 400 for a missing script, got %d", ctx.Response.StatusCode())
	}
}
