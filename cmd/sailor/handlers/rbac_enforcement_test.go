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

// The Authenticated/validateRBAC middleware had zero test coverage before
// this file - every other handler test in this package calls handlers
// directly, bypassing it entirely. These tests exercise the real middleware
// end-to-end (a real signed JWT, parsed for real) rather than injecting
// claims straight into the fasthttp context, since that's the one thing no
// other test in this package proves.

import (
	"encoding/json"
	"testing"

	"github.com/golang-jwt/jwt/v5"
	v1 "github.com/sailorhq/sailor/pkg/core/v1"
	"github.com/valyala/fasthttp"
	bolt "go.etcd.io/bbolt"
)

func mustSignTestToken(t *testing.T, sc *SailorCore, claims jwt.MapClaims) string {
	t.Helper()
	token, err := jwtFromClaims(claims, sc.setting.TokenKey)
	if err != nil {
		t.Fatalf("failed to sign test token: %v", err)
	}
	return token
}

func newAuthenticatedTestCtx(ns, app, kind, name, token string) *fasthttp.RequestCtx {
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.Set("x-token", token)
	ctx.SetUserValue("namespace", ns)
	ctx.SetUserValue("app", app)
	resourceName := name
	if resourceName == "" {
		resourceName = kind
	}
	ctx.SetUserValue("name", resourceName)
	return ctx
}

func TestAuthenticated_RejectsMissingPermission(t *testing.T) {
	sc, _ := newLifecycleTestCore(t, "ns", "app")
	createTestResource(t, sc, "ns", "app", KindConfig, "")

	wrapped := sc.Authenticated(sc.GetResourceGatekeeperScriptHandler, v1.RBACConstraints{
		Roles:       []string{"user"},
		Permissions: []string{"view_gatekeeper"},
	})

	token := mustSignTestToken(t, sc, jwt.MapClaims{
		"iss":          "sailor",
		"email":        "tester@sailor.dev",
		"roles":        []string{"user"},
		"permissions":  []string{}, // missing view_gatekeeper
		"allowed_apps": []string{"ns_app"},
	})

	ctx := newAuthenticatedTestCtx("ns", "app", KindConfig, "", token)
	wrapped(ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusUnauthorized {
		t.Fatalf("expected 401 for a token missing the required permission, got %d body=%s", ctx.Response.StatusCode(), ctx.Response.Body())
	}
}

func TestAuthenticated_AllowsRequestWithPermission(t *testing.T) {
	sc, _ := newLifecycleTestCore(t, "ns", "app")
	createTestResource(t, sc, "ns", "app", KindConfig, "")

	wrapped := sc.Authenticated(sc.GetResourceGatekeeperScriptHandler, v1.RBACConstraints{
		Roles:       []string{"user"},
		Permissions: []string{"view_gatekeeper"},
	})

	token := mustSignTestToken(t, sc, jwt.MapClaims{
		"iss":          "sailor",
		"email":        "tester@sailor.dev",
		"roles":        []string{"user"},
		"permissions":  []string{"view_gatekeeper"},
		"allowed_apps": []string{"ns_app"},
	})

	ctx := newAuthenticatedTestCtx("ns", "app", KindConfig, "", token)
	wrapped(ctx)

	// the resource has no gatekeeper script set, so the real handler behind
	// the middleware responds 404 - the point here is just that we got past
	// the middleware to the real handler at all, not 401/403.
	if ctx.Response.StatusCode() != fasthttp.StatusNotFound {
		t.Fatalf("expected the request to reach the real handler (404, no script set), got %d body=%s", ctx.Response.StatusCode(), ctx.Response.Body())
	}
}

func TestAuthenticated_RejectsMissingRole(t *testing.T) {
	sc, _ := newLifecycleTestCore(t, "ns", "app")
	createTestResource(t, sc, "ns", "app", KindConfig, "")

	wrapped := sc.Authenticated(sc.GetResourceGatekeeperScriptHandler, v1.RBACConstraints{
		Roles:       []string{"admin"},
		Permissions: []string{"view_gatekeeper"},
	})

	token := mustSignTestToken(t, sc, jwt.MapClaims{
		"iss":          "sailor",
		"email":        "tester@sailor.dev",
		"roles":        []string{"user"}, // not "admin"
		"permissions":  []string{"view_gatekeeper"},
		"allowed_apps": []string{"ns_app"},
	})

	ctx := newAuthenticatedTestCtx("ns", "app", KindConfig, "", token)
	wrapped(ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusUnauthorized {
		t.Fatalf("expected 401 for a token missing the required role, got %d body=%s", ctx.Response.StatusCode(), ctx.Response.Body())
	}
}

func TestAuthenticated_RejectsMissingToken(t *testing.T) {
	sc, _ := newLifecycleTestCore(t, "ns", "app")

	wrapped := sc.Authenticated(sc.GetResourceGatekeeperScriptHandler, v1.RBACConstraints{})

	ctx := newAuthenticatedTestCtx("ns", "app", KindConfig, "", "")
	wrapped(ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusUnauthorized {
		t.Fatalf("expected 401 with no token at all, got %d", ctx.Response.StatusCode())
	}
}

func TestAuthenticated_AllowsValidAppToken(t *testing.T) {
	sc, projectKey := newLifecycleTestCore(t, "ns", "app")
	createTestResource(t, sc, "ns", "app", KindConfig, "")

	record, err := sc.mintAppToken(projectKey, "ns", "app", "test token")
	if err != nil {
		t.Fatalf("failed to mint app token: %v", err)
	}

	wrapped := sc.ClientCallable(sc.GetResourceHandler)
	ctx := newAuthenticatedTestCtx("ns", "app", KindConfig, "", record.Token)
	wrapped(ctx)

	// no deployment exists yet, so the real handler 404s - the point is
	// that the app token got past ClientCallable/Authenticated at all.
	if ctx.Response.StatusCode() != fasthttp.StatusNotFound {
		t.Fatalf("expected the app token to reach the real handler (404, never deployed), got %d body=%s", ctx.Response.StatusCode(), ctx.Response.Body())
	}
}

func TestAuthenticated_RejectsRevokedAppToken(t *testing.T) {
	sc, projectKey := newLifecycleTestCore(t, "ns", "app")
	createTestResource(t, sc, "ns", "app", KindConfig, "")

	record, err := sc.mintAppToken(projectKey, "ns", "app", "test token")
	if err != nil {
		t.Fatalf("failed to mint app token: %v", err)
	}

	err = sc.dbconns[projectKey].Update(func(tx *bolt.Tx) error {
		bucket := tx.Bucket([]byte(BUCKET_APP_TOKENS))
		record.Revoked = true
		b, err := json.Marshal(record)
		if err != nil {
			return err
		}
		return bucket.Put([]byte(record.ID), b)
	})
	if err != nil {
		t.Fatalf("failed to revoke app token: %v", err)
	}

	wrapped := sc.ClientCallable(sc.GetResourceHandler)
	ctx := newAuthenticatedTestCtx("ns", "app", KindConfig, "", record.Token)
	wrapped(ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusForbidden {
		t.Fatalf("expected 403 for a revoked app token, got %d body=%s", ctx.Response.StatusCode(), ctx.Response.Body())
	}
}

func TestAuthenticated_RejectsUnknownAppToken(t *testing.T) {
	sc, _ := newLifecycleTestCore(t, "ns", "app")
	createTestResource(t, sc, "ns", "app", KindConfig, "")

	// a well-formed, validly-signed app-shaped token whose jti was never
	// actually minted/stored - e.g. a forged or since-deleted-project token.
	token := mustSignTestToken(t, sc, jwt.MapClaims{
		"iss": "sailor", "sub": "sailor-app", "aud": "sailor",
		"jti": "apptok-never-minted",
		"roles": []string{"user"}, "permissions": []string{},
		"allowed_apps": []string{"ns_app"},
	})

	wrapped := sc.ClientCallable(sc.GetResourceHandler)
	ctx := newAuthenticatedTestCtx("ns", "app", KindConfig, "", token)
	wrapped(ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusForbidden {
		t.Fatalf("expected 403 for an unknown app token jti, got %d body=%s", ctx.Response.StatusCode(), ctx.Response.Body())
	}
}

func TestAuthenticated_RejectsWrongProjectAccess(t *testing.T) {
	sc, _ := newLifecycleTestCore(t, "ns", "app")
	createTestResource(t, sc, "ns", "app", KindConfig, "")

	wrapped := sc.Authenticated(sc.GetResourceGatekeeperScriptHandler, v1.RBACConstraints{
		Roles:       []string{"user"},
		Permissions: []string{"view_gatekeeper"},
	})

	token := mustSignTestToken(t, sc, jwt.MapClaims{
		"iss":          "sailor",
		"email":        "tester@sailor.dev",
		"roles":        []string{"user"},
		"permissions":  []string{"view_gatekeeper"},
		"allowed_apps": []string{"other-ns_other-app"}, // not this project
	})

	ctx := newAuthenticatedTestCtx("ns", "app", KindConfig, "", token)
	wrapped(ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusUnauthorized {
		t.Fatalf("expected 401 for a token not granted access to this project, got %d body=%s", ctx.Response.StatusCode(), ctx.Response.Body())
	}
}
