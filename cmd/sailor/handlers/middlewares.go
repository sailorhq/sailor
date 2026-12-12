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
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/golang-jwt/jwt/v5"
	v1 "github.com/sailorhq/sailor/pkg/core/v1"
	"github.com/valyala/fasthttp"
	"go.uber.org/zap"
	"k8s.io/apimachinery/pkg/util/json"
)

func (sc *SailorCore) Authenticated(next fasthttp.RequestHandler, pnr v1.RBACConstraints) fasthttp.RequestHandler {
	return func(ctx *fasthttp.RequestCtx) {
		enc := json.NewEncoder(ctx)
		token := string(ctx.Request.Header.Peek("x-token"))
		if strings.TrimSpace(string(token)) == "" {
			ctx.SetStatusCode(http.StatusUnauthorized)
			enc.Encode(map[string]any{
				"message": "unable to authenticate",
			})
			return
		}

		jwtToken, err := jwt.Parse(token, func(token *jwt.Token) (any, error) {
			if _, ok := token.Method.(*jwt.SigningMethodHMAC); !ok {
				return nil, fmt.Errorf("invalid signing method")
			}
			return []byte(sc.setting.TokenKey), nil
		})
		if err != nil {
			sc.Log.Error("error while parsing token", zap.Error(err))

			ctx.SetStatusCode(http.StatusBadRequest)
			enc.Encode(map[string]any{
				"message": "invalid token",
			})
			return
		}

		if !jwtToken.Valid {
			ctx.SetStatusCode(http.StatusForbidden)
			enc.Encode(map[string]any{
				"message": "provided sailor token is not valid",
			})
			return
		}

		mc := jwtToken.Claims.(jwt.MapClaims)
		if issuer, err := mc.GetIssuer(); err != nil || issuer != "sailor" {
			sc.Log.Warn("a token with unknown issuer was used",
				zap.String("iss", issuer),
				zap.String("from_ip", ctx.RemoteIP().String()))

			ctx.SetStatusCode(fasthttp.StatusForbidden)
			enc.Encode(ResponseMessage{"invalid token #1"})
			return
		}

		if accessKey, ok := mc["access_key"].(string); ok && accessKey != sc.setting.AccessKey {
			// we will skip RBAC validations if we have an access key
			sc.Log.Warn("a token with invalid access key was used",
				zap.String("access_key", accessKey),
				zap.String("from_ip", ctx.RemoteIP().String()))

			ctx.SetStatusCode(fasthttp.StatusForbidden)
			enc.Encode(ResponseMessage{"invalid token #2"})
			return
		}

		// we enter the realm of RBAC validations

		hasValidRole := validateRBAC(mc, "roles", pnr.Roles)
		hasValidPermissions := validateRBAC(mc, "permissions", pnr.Permissions)

		// app tokens (mc["sub"] == "sailor-app") carry no "email" claim at
		// all - a plain type assertion here would panic on every app-token
		// request, so this is deliberately the safe two-value form.
		email, _ := mc["email"].(string)
		if !hasValidRole || !hasValidPermissions {
			sc.Log.Error("invalid permissions",
				zap.String("email", email),
				zap.Bool("role_check_passed", hasValidRole),
				zap.Bool("permission_check_passed", hasValidPermissions),
			)
			ctx.SetStatusCode(http.StatusUnauthorized)
			enc.Encode(map[string]any{
				"message": "insufficient permissions",
			})
			return
		}

		sc.Log.Info("valid roles and permissions",
			zap.String("email", email),
			zap.String("req_path", ctx.Request.URI().String()),
			zap.String("req_method", string(ctx.Request.Header.Method())),
		)

		params := extractSailorParams(ctx)

		// app tokens are revocable, unlike human tokens - check this before
		// anything else project-scoped runs. Human tokens (no "sub" ==
		// "sailor-app") skip this entirely: no added DB lookup, no
		// behavior change, for the existing login flow.
		if sub, _ := mc["sub"].(string); sub == "sailor-app" {
			jti, _ := mc["jti"].(string)
			if jti == "" || !sc.isAppTokenValid(params.ProjectKey, jti) {
				sc.Log.Warn("a revoked or unknown app token was used",
					zap.String("project", params.ProjectKey),
					zap.String("from_ip", ctx.RemoteIP().String()))
				ctx.SetStatusCode(fasthttp.StatusForbidden)
				enc.Encode(ResponseMessage{"app token revoked or unknown"})
				return
			}
		}

		// Only the literal create-project request is exempt from the
		// allowed_apps check below - a caller obviously can't already be
		// "allowed" on a project that doesn't exist yet (role/permission
		// checks above already gate who may create one). This used to be
		// `strings.HasPrefix(ctx.Path(), "/api/v1/project")`, which matches
		// every project-scoped route (tokens, resources, deployments, ...)
		// since they all share that prefix - silently disabling the
		// allowed_apps check everywhere, not just at creation.
		isProjectCreationPath := string(ctx.Method()) == fasthttp.MethodPut &&
			string(ctx.Path()) == fmt.Sprintf("/api/v1/project/%s/%s", params.Ns, params.App)
		if params.ProjectKey != "" && !isProjectCreationPath {
			// we will do validations only if we got the project key
			// if we don't have it we let the main handler throw an error
			isAllowedToPerformAction := isProjectAllowed(mc, params.ProjectKey, params.Ns)

			if !isAllowedToPerformAction {
				sc.Log.Error("invalid project access",
					zap.String("email", email),
					zap.String("failed_for_ns", params.Ns),
				)
				ctx.SetStatusCode(http.StatusUnauthorized)
				enc.Encode(map[string]any{
					"message": "insufficient access",
				})
				return
			}

			msg := fmt.Sprintf("access provided to %s for %s", email, params.ProjectKey)
			sc.Log.Info(msg,
				zap.String("req_path", ctx.Request.URI().String()),
				zap.String("req_method", string(ctx.Request.Header.Method())),
			)
		}

		ctx.SetUserValue("__sailor_claims", mc)
		next(ctx)
	}
}

func validateRBAC(claims jwt.MapClaims, key string, target []string) bool {
	if len(target) == 0 {
		// this just means that there is no permission needed to perform this
		// action.
		return true
	}

	var (
		dst []string
		ok  bool
	)

	// cannot find the required RBAC key
	if _, ok = claims[key].([]any); !ok {
		return false
	}

	// when getting claims from JWT it doesn't know if the array has string
	// values, but we know it for sure.
	for _, v := range claims[key].([]any) {
		dst = append(dst, v.(string))
	}

	for _, t := range target {
		if slices.Contains(dst, t) {
			return true
		}
	}

	return false
}

// isProjectAllowed reports whether the token's allowed_apps claim grants
// access to this project. Unlike validateRBAC (exact match only - correct
// for roles/permissions, which are never patterns), an allowed_apps entry
// ending in "*" is a genuine prefix wildcard: "discovery-*" grants every
// project whose namespace starts with "discovery-" (discovery-go-app,
// discovery-payments, ...), not just a project whose key happens to equal
// the literal string "discovery-*" character-for-character. An entry with
// no "*" must still match the project key exactly.
func isProjectAllowed(claims jwt.MapClaims, projectKey, ns string) bool {
	raw, ok := claims["allowed_apps"].([]any)
	if !ok {
		return false
	}

	for _, v := range raw {
		pattern, ok := v.(string)
		if !ok {
			continue
		}

		prefix, isWildcard := strings.CutSuffix(pattern, "*")
		if !isWildcard {
			if pattern == projectKey {
				return true
			}
			continue
		}

		// prefix still has its trailing "-" (e.g. "discovery-"); also accept
		// the namespace matching it with that "-" dropped, so a grant of
		// "{ns}-*" keeps covering the bare namespace ns itself, same as
		// before this fix.
		if strings.HasPrefix(projectKey, prefix) || strings.HasPrefix(ns, prefix) || ns == strings.TrimSuffix(prefix, "-") {
			return true
		}
	}

	return false
}

func (sc *SailorCore) ClientCallable(next fasthttp.RequestHandler) fasthttp.RequestHandler {
	return func(ctx *fasthttp.RequestCtx) {
		enc := json.NewEncoder(ctx)
		params := extractSailorParams(ctx)

		if params.ProjectKey == "" {
			ctx.SetStatusCode(http.StatusForbidden)
			enc.Encode(map[string]any{
				"message": "unable to identify sailor project",
			})
			return
		}

		if _, ok := sc.dbconns[params.ProjectKey]; !ok {
			next(ctx)
			return
		}

		// we identified that a token is passed, this is passed only when a client like CLI
		// or dashboard asks for resource, we check if the token is valid and user is
		// allowed to access this namespace and app
		sc.Authenticated(next, v1.RBACConstraints{
			Roles:       []string{"user"}, // TODO :: pick from constant
			AllowedApps: []string{params.ProjectKey, fmt.Sprintf("%s-*", params.Ns)},
		})(ctx)
	}
}
