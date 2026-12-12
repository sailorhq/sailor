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

// CreateDeploymentHandler's empty-data validation branch had no dedicated
// test before this file - only exercised indirectly, if at all, by tests
// that always supplied non-empty data.

import (
	"encoding/json"
	"testing"

	"github.com/valyala/fasthttp"
)

func TestCreateDeploymentHandler_EmptyDataReturns400(t *testing.T) {
	sc, _ := newLifecycleTestCore(t, "ns", "app")
	createTestResource(t, sc, "ns", "app", KindMisc, "notes.txt")

	body, _ := json.Marshal(map[string]any{
		"desc":          "v1",
		"data":          "",
		"local_version": 0,
	})
	ctx := newLifecycleCtx("ns", "app", KindMisc, "notes.txt", body)
	sc.CreateDeploymentHandler(ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusBadRequest {
		t.Fatalf("expected 400 for empty data, got %d body=%s", ctx.Response.StatusCode(), ctx.Response.Body())
	}
}

func TestCreateDeploymentHandler_MissingNameReturns400(t *testing.T) {
	sc, _ := newLifecycleTestCore(t, "ns", "app")

	body, _ := json.Marshal(map[string]any{
		"desc":          "v1",
		"data":          "hello",
		"local_version": 0,
	})
	// both kind and name empty - newLifecycleCtx's kind-or-name fallback
	// only kicks in when name is empty and kind isn't, so this is a
	// genuinely empty resource name.
	ctx := newLifecycleCtx("ns", "app", "", "", body)
	sc.CreateDeploymentHandler(ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusBadRequest {
		t.Fatalf("expected 400 for a missing resource name, got %d body=%s", ctx.Response.StatusCode(), ctx.Response.Body())
	}
}
