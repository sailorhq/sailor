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
	"crypto/sha256"
	"errors"
	"net/http"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/sailorhq/sailor/internal/store"
	"github.com/valyala/fasthttp"
)

// --- basic login ---

// LoginResponse carries a freshly minted human token.
//
// Fingerprint is NEVER set by either handler that returns this -- v0's
// pkg/core/v1.LoginResponse carries it for a THIRD caller this package does
// not implement, and both AuthBasicHandler and GetTokenHandler simply leave
// it at its zero value. It still has to be present on the wire: the field
// has no omitempty in v0, so "fp" is a key callers can rely on seeing.
type LoginResponse struct {
	Token       string `json:"token"`
	Fingerprint string `json:"fp"`
}

// AuthBasicHandler exchanges x-user/x-pass credentials for a JWT.
//
// UNAUTHENTICATED by design — it is one of the three routes in this API that
// present credentials in their own headers rather than an existing token,
// because this is where a token comes from in the first place. The CLI's
// `sailor login` and this package's own capture tooling both call it.
//
// The minted token embeds access_key and secret_key as claims. A JWT payload
// is plainly base64-decodable by anyone holding it, so this hands out the
// instance master key to every human login — the problem decision 6 replaces
// with a single scoped app token. Reproduced because it is the contract.
func (c *Core) AuthBasicHandler(ctx *fasthttp.RequestCtx) {
	username := string(ctx.Request.Header.Peek("x-user"))
	pass := ctx.Request.Header.Peek("x-pass")

	sctx, cancel := c.storeCtx()
	defer cancel()

	var token string
	err := c.store.Begin(sctx, func(tx store.Tx) error {
		u, err := tx.GetUser(username)
		if err != nil {
			return errors.New("no such user")
		}
		if sha256.Sum256(pass) != u.PasswordHash {
			return errors.New("invalid credentials")
		}

		now := time.Now()
		signed, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
			"iss":          issuerSailor,
			"sub":          subjectBasic,
			"aud":          issuerSailor,
			"exp":          now.Add(HumanTokenValidity).Unix(),
			"iat":          now.Unix(),
			"email":        u.Email,
			"roles":        u.Roles,
			"permissions":  u.Permissions,
			"allowed_apps": u.AllowedApps,
			"access_key":   c.settings.AccessKey,
			"secret_key":   c.settings.SecretKey,
		}).SignedString([]byte(c.settings.TokenKey))
		if err != nil {
			return errors.New("error while creating token")
		}

		token = signed
		return nil
	})
	if err != nil {
		c.fail(ctx, http.StatusUnauthorized, err.Error())
		return
	}

	writeJSON(ctx, http.StatusOK, LoginResponse{Token: token})
}

// --- OIDC token pickup ---

// GetTokenHandler hands over a stashed OIDC session token and clears it.
//
// UNAUTHENTICATED: the caller has no x-token yet — the token being picked up
// IS the x-token every other route requires. x-user plus the fp query
// parameter (the fingerprint the callback stashed alongside it) stand in for
// credentials instead.
//
// Nothing in v1 writes Token/Fingerprint onto a user yet — that is the OIDC
// callback's job, and the callback needs a live identity provider to script
// at all. So this handler's error paths are captured from a live v0 server,
// but its success path is proven by a handler test that seeds a user with
// SeedUserWithOIDCSession, which is the only way to reach that state without
// one.
func (c *Core) GetTokenHandler(ctx *fasthttp.RequestCtx) {
	fingerprint := string(ctx.QueryArgs().Peek("fp"))
	if fingerprint == "" {
		c.fail(ctx, http.StatusBadRequest, "unknown caller")
		return
	}

	username := string(ctx.Request.Header.Peek("x-user"))
	if username == "" {
		c.fail(ctx, http.StatusBadRequest, "invalid request")
		return
	}

	sctx, cancel := c.storeCtx()
	defer cancel()

	var token string
	err := c.store.Begin(sctx, func(tx store.Tx) error {
		u, err := tx.GetUser(username)
		if err != nil {
			return err
		}
		if u.Fingerprint != fingerprint {
			return errors.New("unable to verify authenticity")
		}

		token = u.Token
		u.Token = ""
		u.Fingerprint = ""
		return tx.PutUser(u)
	})
	if err != nil {
		// v0's own status code for this branch, preserved as-is: a mismatch
		// here is as much a client error as a 400, but the recorded contract
		// is 500 and compatibility is absolute.
		c.fail(ctx, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(ctx, http.StatusOK, LoginResponse{Token: token})
}

// --- password change ---

// ChangePasswordHandler overwrites a user's password hash.
//
// No old-password check: anyone who can reach this endpoint (admin role,
// super:* permission) can set ANY user's password with no proof they knew
// the previous one. Reproduced as a known defect rather than quietly fixed —
// fixing it is a wire change to what the endpoint requires.
//
// On success this writes NOTHING: no status set, no body encoded, which
// fasthttp serves as a bare 200 with an empty body. That is v0's actual
// behaviour, not an oversight here — every other handler in this package
// calls c.ok or writeJSON on success, and this is the one exception,
// preserved because the recorded vector has no envelope to compare against.
func (c *Core) ChangePasswordHandler(ctx *fasthttp.RequestCtx) {
	username := ctx.Request.Header.Peek("x-user")
	pass := ctx.Request.Header.Peek("x-pass")

	sctx, cancel := c.storeCtx()
	defer cancel()

	err := c.store.Begin(sctx, func(tx store.Tx) error {
		u, err := tx.GetUser(string(username))
		if err != nil {
			return errors.New("User not found")
		}
		u.PasswordHash = sha256.Sum256(pass)
		if err := tx.PutUser(u); err != nil {
			return err
		}

		return tx.AppendAudit(store.AuditEvent{
			Timestamp: time.Now(), Username: actorFrom(ctx),
			Action:  "change_password",
			Details: map[string]any{"target_user": string(username)},
		})
	})
	if err != nil {
		c.fail(ctx, http.StatusInternalServerError, err.Error())
		return
	}

	// Deliberately no response: see the doc comment above.
}
