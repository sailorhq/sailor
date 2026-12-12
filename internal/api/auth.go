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

package api

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/sailorhq/sailor/internal/contract"
	"github.com/valyala/fasthttp"
	"go.uber.org/zap"
)

// Settings are the instance-wide values authentication depends on.
//
// v0 keeps these in its admin database and caches them on the core. They are
// injected here instead, so the middleware does not care where they came
// from and can be tested without a store.
type Settings struct {
	// AccessKey identifies this instance. Human tokens carry it as a claim
	// and the middleware cross-checks it, so a token minted by a different
	// instance is refused even when the signing key happens to match.
	AccessKey string
	// SecretKey is the envelope-encryption passphrase.
	SecretKey string
	// TokenKey signs and verifies JWTs.
	TokenKey string
	// HostURL is the externally reachable address, embedded in the
	// sailor:// connection URI handed to consumers.
	HostURL string
}

// Claim and subject constants.
const (
	claimsKey = "__sailor_claims"
	emailKey  = "__sailor_email"

	issuerSailor    = "sailor"
	subjectAppToken = "sailor-app"
	subjectBasic    = "sailor-basic"
	subjectOIDC     = "sailor-oidc"
)

// HumanTokenValidity is how long a basic-auth login token stays valid.
//
// Long enough that a CLI user is not forced to re-authenticate constantly
// across a multi-day workflow.
const HumanTokenValidity = 15 * 24 * time.Hour

// RBACConstraints is what a route requires.
//
// Both lists are OR-matched: a caller satisfying ANY entry passes. That is
// what lets one route serve both a super-admin and a narrowly-scoped user.
type RBACConstraints struct {
	Roles       []string
	Permissions []string
}

// parseToken verifies a token's signature and standard claims.
func parseToken(token string, s Settings) (jwt.MapClaims, error) {
	parsed, err := jwt.Parse(token, func(t *jwt.Token) (any, error) {
		// Without this check a token using "none", or an asymmetric algorithm
		// whose public key an attacker can supply, would be accepted. It is
		// the single most important line in this file.
		if _, ok := t.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, fmt.Errorf("invalid signing method %q", t.Method.Alg())
		}
		return []byte(s.TokenKey), nil
	})
	if err != nil {
		return nil, err
	}
	if !parsed.Valid {
		return nil, errors.New("token is not valid")
	}

	claims, ok := parsed.Claims.(jwt.MapClaims)
	if !ok {
		return nil, errors.New("token claims are not a map")
	}
	return claims, nil
}

// checkIssuer refuses a token this instance did not mint.
func checkIssuer(claims jwt.MapClaims) error {
	iss, err := claims.GetIssuer()
	if err != nil || iss != issuerSailor {
		return fmt.Errorf("unexpected issuer %q", iss)
	}
	return nil
}

// checkAccessKey cross-checks the instance identity carried by human tokens.
//
// Deliberately "if present, must match" rather than "must be present": app
// tokens carry NO access_key claim, because a JWT payload is plainly
// base64-decodable and embedding the instance's master key there would hand
// it out to anyone holding the token.
func checkAccessKey(claims jwt.MapClaims, s Settings) error {
	ak, ok := claims["access_key"].(string)
	if !ok {
		return nil
	}
	if ak != s.AccessKey {
		return fmt.Errorf("access key does not belong to this instance")
	}
	return nil
}

// isAppToken reports whether these claims came from a project-scoped app
// token rather than a human login.
func isAppToken(claims jwt.MapClaims) bool {
	sub, _ := claims["sub"].(string)
	return sub == subjectAppToken
}

// emailFrom returns the caller's identity, or "" for an app token.
//
// The two-value assertion is load-bearing: app tokens carry no email claim at
// all, so a plain assertion would panic on every app-token request.
func emailFrom(claims jwt.MapClaims) string {
	email, _ := claims["email"].(string)
	return email
}

// validateRBAC reports whether claims satisfy a requirement.
//
// Two properties worth stating because both are easy to assume otherwise:
// the match is OR across target, and it is an EXACT string comparison with no
// wildcard expansion. "super:*" is a literal, not a pattern — which is why
// the bootstrap admin, holding exactly that permission and the "admin" role,
// cannot satisfy a route asking for "create_res" and the "user" role.
func validateRBAC(claims jwt.MapClaims, key string, target []string) bool {
	if len(target) == 0 {
		// The route requires nothing.
		return true
	}

	raw, ok := claims[key].([]any)
	if !ok {
		return false
	}

	held := make([]string, 0, len(raw))
	for _, v := range raw {
		// Claims arrive from JSON as []any. A non-string entry is malformed
		// data, not a reason to fail the whole request.
		if s, ok := v.(string); ok {
			held = append(held, s)
		}
	}

	for _, t := range target {
		if slices.Contains(held, t) {
			return true
		}
	}
	return false
}

// isProjectAllowed reports whether the token's allowed_apps claim covers this
// project.
//
// Unlike validateRBAC, an entry ending in "*" IS a genuine prefix wildcard:
// "payments-*" grants every project whose namespace starts with "payments-",
// not just one literally named "payments-*". An entry without "*" must match
// the project key exactly.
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

		// prefix still carries its trailing "-" (e.g. "payments-"). The third
		// clause matters because a project key joins ns and app with "_", so
		// a grant of "payments-*" would otherwise miss the project
		// "payments_checkout" in the bare "payments" namespace.
		if strings.HasPrefix(projectKey, prefix) ||
			strings.HasPrefix(ns, prefix) ||
			ns == strings.TrimSuffix(prefix, "-") {
			return true
		}
	}
	return false
}

// Authenticated wraps a handler with token verification and authorization.
//
// The order of checks, and the status code each produces, is v0's and is
// recorded in the conformance vectors. The two "invalid token #N" messages
// are deliberately opaque: an operator can find the branch in the logs, while
// a caller learns only that the token was refused.
func (c *Core) Authenticated(next fasthttp.RequestHandler, pnr RBACConstraints) fasthttp.RequestHandler {
	return func(ctx *fasthttp.RequestCtx) {
		token := strings.TrimSpace(string(ctx.Request.Header.Peek("x-token")))
		if token == "" {
			c.fail(ctx, http.StatusUnauthorized, contract.MsgUnableToAuthenticate)
			return
		}

		claims, err := parseToken(token, c.settings)
		if err != nil {
			c.log.Error("parsing token", zap.Error(err))
			c.fail(ctx, http.StatusBadRequest, contract.MsgInvalidToken)
			return
		}

		if err := checkIssuer(claims); err != nil {
			c.log.Warn("token with unknown issuer",
				zap.String("from_ip", ctx.RemoteIP().String()))
			c.fail(ctx, fasthttp.StatusForbidden, contract.MsgInvalidTokenIssuer)
			return
		}

		if err := checkAccessKey(claims, c.settings); err != nil {
			c.log.Warn("token with an access key from another instance",
				zap.String("from_ip", ctx.RemoteIP().String()))
			c.fail(ctx, fasthttp.StatusForbidden, contract.MsgInvalidTokenAccessKey)
			return
		}

		email := emailFrom(claims)

		if !validateRBAC(claims, "roles", pnr.Roles) ||
			!validateRBAC(claims, "permissions", pnr.Permissions) {
			c.log.Error("insufficient permissions",
				zap.String("email", email),
				zap.String("path", string(ctx.Path())))
			c.fail(ctx, http.StatusUnauthorized, contract.MsgInsufficientPerms)
			return
		}

		p := extractParams(ctx)

		// Only the literal create-project request is exempt from the
		// allowed_apps check: a caller cannot already be "allowed" on a
		// project that does not exist yet, and the role/permission checks
		// above already gate who may create one.
		//
		// v0 originally tested strings.HasPrefix(path, "/api/v1/project"),
		// which matches EVERY project-scoped route — tokens, resources,
		// deployments — and so silently disabled the allowed_apps check
		// everywhere rather than only at creation.
		isProjectCreation := string(ctx.Method()) == fasthttp.MethodPut &&
			string(ctx.Path()) == fmt.Sprintf("/api/v1/project/%s/%s", p.Ns, p.App)

		if p.ProjectKey != "" && !isProjectCreation {
			if !isProjectAllowed(claims, string(p.ProjectKey), p.Ns) {
				c.log.Error("project not in allowed_apps",
					zap.String("email", email),
					zap.String("project", string(p.ProjectKey)))
				c.fail(ctx, http.StatusUnauthorized, contract.MsgInsufficientAccess)
				return
			}
		}

		ctx.SetUserValue(claimsKey, claims)
		ctx.SetUserValue(emailKey, email)
		next(ctx)
	}
}
