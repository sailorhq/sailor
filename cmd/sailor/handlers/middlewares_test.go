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

import (
	"testing"

	"github.com/golang-jwt/jwt/v5"
	v1 "github.com/sailorhq/sailor/pkg/core/v1"
	"github.com/valyala/fasthttp"
)

func TestIsProjectAllowed(t *testing.T) {
	tests := []struct {
		name       string
		allowed    []string
		projectKey string
		ns         string
		want       bool
	}{
		{"exact project key match", []string{"ns_app"}, "ns_app", "ns", true},
		{"no match", []string{"other_app"}, "ns_app", "ns", false},
		{"wildcard covers compound namespace", []string{"discovery-*"}, "discovery-go-app_myapp", "discovery-go-app", true},
		{"wildcard covers a different compound namespace", []string{"discovery-*"}, "discovery-payments_svc", "discovery-payments", true},
		{"wildcard does not leak to an unrelated namespace", []string{"discovery-*"}, "other_app", "other", false},
		{"wildcard still covers the bare namespace it names", []string{"discovery-*"}, "discovery_app", "discovery", true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			claims := jwt.MapClaims{"allowed_apps": toAnySlice(tc.allowed)}
			got := isProjectAllowed(claims, tc.projectKey, tc.ns)
			if got != tc.want {
				t.Errorf("isProjectAllowed(%v, %q, %q) = %v, want %v", tc.allowed, tc.projectKey, tc.ns, got, tc.want)
			}
		})
	}
}

func toAnySlice(ss []string) []any {
	out := make([]any, len(ss))
	for i, s := range ss {
		out[i] = s
	}
	return out
}

// TestAuthenticated_ProjectScopedRoute_EnforcesAllowedApps is a regression
// test for a bug where isProjectCreationPath was `strings.HasPrefix(path,
// "/api/v1/project")` - true for every project-scoped route (tokens,
// resources, ...), not just project creation, so the allowed_apps check was
// silently skipped for all of them. This builds a real request context with
// a realistic path/method (unlike the other RBAC tests in this package,
// which never set one) to prove the check now actually runs.
func TestAuthenticated_ProjectScopedRoute_EnforcesAllowedApps(t *testing.T) {
	sc, _ := newLifecycleTestCore(t, "ns", "app")

	noop := func(ctx *fasthttp.RequestCtx) { ctx.SetStatusCode(fasthttp.StatusOK) }
	wrapped := sc.Authenticated(noop, v1.RBACConstraints{
		Roles: []string{"user"},
	})

	token := mustSignTestToken(t, sc, jwt.MapClaims{
		"iss":          "sailor",
		"email":        "tester@sailor.dev",
		"roles":        []string{"user"},
		"permissions":  []string{},
		"allowed_apps": []string{"other-ns_other-app"}, // not this project
	})

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod(fasthttp.MethodGet)
	ctx.Request.SetRequestURI("/api/v1/project/ns/app/token")
	ctx.Request.Header.Set("x-token", token)
	ctx.SetUserValue("namespace", "ns")
	ctx.SetUserValue("app", "app")

	wrapped(ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusUnauthorized {
		t.Fatalf("expected 401 for a project-scoped route with mismatched allowed_apps, got %d body=%s", ctx.Response.StatusCode(), ctx.Response.Body())
	}
}

// TestAuthenticated_CreateProjectPath_ExemptFromAllowedApps proves the
// allowed_apps check is still (correctly) skipped for the literal
// create-project request itself, since a caller can't already be "allowed"
// on a project that doesn't exist yet.
func TestAuthenticated_CreateProjectPath_ExemptFromAllowedApps(t *testing.T) {
	sc, _ := newLifecycleTestCore(t, "ns", "app")

	noop := func(ctx *fasthttp.RequestCtx) { ctx.SetStatusCode(fasthttp.StatusOK) }
	wrapped := sc.Authenticated(noop, v1.RBACConstraints{
		Roles: []string{"user"},
	})

	token := mustSignTestToken(t, sc, jwt.MapClaims{
		"iss":          "sailor",
		"email":        "tester@sailor.dev",
		"roles":        []string{"user"},
		"permissions":  []string{},
		"allowed_apps": []string{}, // deliberately no grant for "ns_app" yet
	})

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod(fasthttp.MethodPut)
	ctx.Request.SetRequestURI("/api/v1/project/ns/app")
	ctx.Request.Header.Set("x-token", token)
	ctx.SetUserValue("namespace", "ns")
	ctx.SetUserValue("app", "app")

	wrapped(ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusOK {
		t.Fatalf("expected the create-project request to be exempt from allowed_apps, got %d body=%s", ctx.Response.StatusCode(), ctx.Response.Body())
	}
}

// TestAuthenticated_ProjectScopedRoute_WildcardAllowedApps proves the fixed
// isProjectAllowed is actually wired into the live middleware, not just
// unit-tested in isolation - a "discovery-*" grant now lets a request
// through for a real compound namespace like "discovery-go-app".
func TestAuthenticated_ProjectScopedRoute_WildcardAllowedApps(t *testing.T) {
	sc, _ := newLifecycleTestCore(t, "discovery-go-app", "myapp")

	noop := func(ctx *fasthttp.RequestCtx) { ctx.SetStatusCode(fasthttp.StatusOK) }
	wrapped := sc.Authenticated(noop, v1.RBACConstraints{
		Roles:       []string{"user"},
		Permissions: []string{"create_res"},
	})

	token := mustSignTestToken(t, sc, jwt.MapClaims{
		"iss":          "sailor",
		"email":        "tester@sailor.dev",
		"roles":        []string{"user"},
		"permissions":  []string{"create_res"},
		"allowed_apps": []string{"discovery-*"},
	})

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod(fasthttp.MethodGet)
	ctx.Request.SetRequestURI("/api/v1/project/discovery-go-app/myapp/token")
	ctx.Request.Header.Set("x-token", token)
	ctx.SetUserValue("namespace", "discovery-go-app")
	ctx.SetUserValue("app", "myapp")

	wrapped(ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusOK {
		t.Fatalf("expected a discovery-* grant to cover discovery-go-app, got %d body=%s", ctx.Response.StatusCode(), ctx.Response.Body())
	}
}
