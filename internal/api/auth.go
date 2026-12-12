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
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/sailorhq/sailor/internal/contract"
	"github.com/sailorhq/sailor/internal/store"
	"github.com/valyala/fasthttp"
	"go.uber.org/zap"
)

// Settings are the instance-wide values authentication and encryption depend on.
type Settings struct {
	// MasterKey is the 32-byte server-only root key (from SAILOR_MASTER_KEY).
	// It never leaves the server; per-resource encryption keys and OIDC state
	// HMAC keys are derived from it via HKDF-SHA256.
	MasterKey []byte
	// InstanceID uniquely identifies this Sailor instance.
	InstanceID string
	// HostURL is the externally reachable address, embedded in the
	// credential-less sailor:// connection URI handed to consumers.
	HostURL string
}

// Context keys and opaque token prefixes.
const (
	principalKey = "__sailor_principal"
	emailKey     = "__sailor_email"

	// PrincipalUserValue is the request-context key the Authenticated
	// middleware stores the resolved *AuthPrincipal under. Exported so the
	// test harness can pre-authenticate a context for direct handler tests.
	PrincipalUserValue = principalKey

	TokenPrefixUser = "slr_usr_"
	TokenPrefixApp  = "slr_app_"
)

// HumanTokenValidity is how long a user login token stays valid.
const HumanTokenValidity = 15 * 24 * time.Hour

// AuthPrincipal is the live identity attached to a request context by the
// Authenticated middleware after verifying an opaque bearer token against the
// store.
type AuthPrincipal struct {
	TokenID     string
	Kind        store.AuthTokenKind
	Email       string
	ProjectKey  store.ProjectKey
	Roles       []string
	Permissions []string
	AllowedApps []string
}

// RBACConstraints is what a route requires.
//
// Both lists are OR-matched: a caller satisfying ANY entry passes.
type RBACConstraints struct {
	Roles       []string
	Permissions []string
}

// SecretScope returns the canonical HKDF / AAD domain scope for a project's
// encrypted resource. Ciphertext sealed for one project/resource cannot be
// opened under any other scope.
func SecretScope(key store.ProjectKey, resource string) string {
	return "project:" + string(key) + "/resource:" + resource
}

// GenerateOpaqueToken generates a cryptographically random 256-bit bearer
// token with the given prefix and returns both the raw token (shown once to
// the caller) and its hex-encoded SHA-256 hash (persisted in the store).
func GenerateOpaqueToken(prefix string) (raw, hash string, err error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", "", fmt.Errorf("generating random token: %w", err)
	}
	raw = prefix + base64.RawURLEncoding.EncodeToString(buf)
	return raw, HashToken(raw), nil
}

// HashToken returns the hex-encoded SHA-256 digest of a raw bearer token.
func HashToken(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// principalFrom returns the authenticated principal attached to ctx.
func principalFrom(ctx *fasthttp.RequestCtx) (*AuthPrincipal, bool) {
	p, ok := ctx.UserValue(principalKey).(*AuthPrincipal)
	return p, ok && p != nil
}

// hasPermission reports whether the authenticated principal holds ANY of the
// named permissions. Fails closed when no principal is attached.
func hasPermission(ctx *fasthttp.RequestCtx, perms ...string) bool {
	p, ok := principalFrom(ctx)
	if !ok {
		return false
	}
	for _, perm := range perms {
		if slices.Contains(p.Permissions, perm) {
			return true
		}
	}
	return false
}

// validateRBAC reports whether held satisfies a requirement.
//
// The match is OR across required, and it is an EXACT string comparison with
// no wildcard expansion ("super:*" is compared literally).
func validateRBAC(held, required []string) bool {
	if len(required) == 0 {
		return true
	}
	for _, req := range required {
		if slices.Contains(held, req) {
			return true
		}
	}
	return false
}

// isProjectAllowed reports whether allowedApps covers this project.
//
// An entry ending in "*" is a prefix wildcard ("payments-*" matches both
// "payments-india_checkout" and the bare namespace "payments_checkout"). An
// entry without "*" must match projectKey exactly.
func isProjectAllowed(allowedApps []string, projectKey, ns string) bool {
	for _, pattern := range allowedApps {
		prefix, isWildcard := strings.CutSuffix(pattern, "*")
		if !isWildcard {
			if pattern == projectKey {
				return true
			}
			continue
		}

		if strings.HasPrefix(projectKey, prefix) ||
			strings.HasPrefix(ns, prefix) ||
			ns == strings.TrimSuffix(prefix, "-") {
			return true
		}
	}
	return false
}

// Authenticated wraps a handler with opaque token verification and live RBAC
// authorization against the store.
func (c *Core) Authenticated(next fasthttp.RequestHandler, pnr RBACConstraints) fasthttp.RequestHandler {
	return func(ctx *fasthttp.RequestCtx) {
		rawToken := strings.TrimSpace(string(ctx.Request.Header.Peek("x-token")))
		if rawToken == "" {
			rawToken = strings.TrimSpace(string(ctx.Request.Header.Cookie(sailorTokenCookie)))
		}
		if rawToken == "" {
			c.fail(ctx, http.StatusUnauthorized, contract.MsgUnableToAuthenticate)
			return
		}

		tokenHash := HashToken(rawToken)
		p := extractParams(ctx)

		sctx, cancel := c.storeCtx()
		defer cancel()

		var (
			principal *AuthPrincipal
			status    int
			errMsg    string
		)

		err := c.store.Begin(sctx, func(tx store.Tx) error {
			tok, err := tx.GetAuthTokenByHash(tokenHash)
			if err != nil {
				if errors.Is(err, store.ErrNotFound) {
					status, errMsg = http.StatusUnauthorized, contract.MsgInvalidToken
					return nil
				}
				return err
			}

			if tok.Revoked || (!tok.ExpiresAt.IsZero() && time.Now().After(tok.ExpiresAt)) {
				status, errMsg = http.StatusUnauthorized, contract.MsgInvalidToken
				return nil
			}

			switch tok.Kind {
			case store.AuthTokenApp:
				// App tokens are strictly scoped to a single project and may
				// only invoke project-scoped routes that require no elevated
				// human permissions (e.g. GET /resource, POST /consumer-report).
				if p.ProjectKey == "" || tok.ProjectKey != p.ProjectKey {
					status, errMsg = http.StatusForbidden, contract.MsgInsufficientAccess
					return nil
				}
				if len(pnr.Permissions) > 0 || !validateRBAC([]string{RoleUser}, pnr.Roles) {
					status, errMsg = http.StatusForbidden, contract.MsgInsufficientPerms
					return nil
				}
				principal = &AuthPrincipal{
					TokenID:     tok.ID,
					Kind:        store.AuthTokenApp,
					ProjectKey:  tok.ProjectKey,
					Roles:       []string{RoleUser},
					AllowedApps: []string{string(tok.ProjectKey)},
				}
				return nil

			case store.AuthTokenUser:
				// Load live user record on every request so RBAC revocations
				// and allowed_apps changes take effect immediately.
				user, err := tx.GetUser(tok.UserEmail)
				if err != nil {
					if errors.Is(err, store.ErrNotFound) {
						status, errMsg = http.StatusUnauthorized, contract.MsgInvalidToken
						return nil
					}
					return err
				}

				if !validateRBAC(user.Roles, pnr.Roles) || !validateRBAC(user.Permissions, pnr.Permissions) {
					c.log.Warn("insufficient permissions",
						zap.String("email", user.Email),
						zap.String("path", string(ctx.Path())))
					status, errMsg = http.StatusForbidden, contract.MsgInsufficientPerms
					return nil
				}

				isProjectCreation := string(ctx.Method()) == fasthttp.MethodPut &&
					string(ctx.Path()) == fmt.Sprintf("/api/v1/project/%s/%s", p.Ns, p.App)

				if p.ProjectKey != "" && !isProjectCreation {
					if !isProjectAllowed(user.AllowedApps, string(p.ProjectKey), p.Ns) {
						c.log.Warn("project not in allowed_apps",
							zap.String("email", user.Email),
							zap.String("project", string(p.ProjectKey)))
						status, errMsg = http.StatusForbidden, contract.MsgInsufficientAccess
						return nil
					}
				}

				principal = &AuthPrincipal{
					TokenID:     tok.ID,
					Kind:        store.AuthTokenUser,
					Email:       user.Email,
					Roles:       user.Roles,
					Permissions: user.Permissions,
					AllowedApps: user.AllowedApps,
				}
				return nil

			default:
				status, errMsg = http.StatusUnauthorized, contract.MsgInvalidToken
				return nil
			}
		})
		if err != nil {
			c.log.Error("authenticating request", zap.Error(err))
			c.fail(ctx, http.StatusInternalServerError, contract.MsgUnableToAuthenticate)
			return
		}
		if status != 0 {
			c.fail(ctx, status, errMsg)
			return
		}

		ctx.SetUserValue(principalKey, principal)
		ctx.SetUserValue(emailKey, principal.Email)
		next(ctx)
	}
}
