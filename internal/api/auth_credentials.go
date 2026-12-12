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
	"crypto/subtle"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/sailorhq/sailor/internal/contract"
	"github.com/sailorhq/sailor/internal/store"
	"github.com/sailorhq/sailor/pkg/vault"
	"github.com/valyala/fasthttp"
)

// --- basic login ---

// LoginResponse carries a freshly minted opaque user session token.
type LoginResponse struct {
	Token       string `json:"token"`
	ExpiresAt   string `json:"expires_at,omitempty"`
	Fingerprint string `json:"fp,omitempty"`
}

// verifyUserPassword checks pass against Argon2id first, falling back to the
// legacy SHA-256 hash when a migrated user has not yet logged in since cutover.
func verifyUserPassword(u store.User, pass []byte) (ok bool, needsUpgrade bool) {
	if u.PasswordArgon2 != "" {
		valid, err := vault.VerifyPassword(string(pass), u.PasswordArgon2)
		return err == nil && valid, false
	}
	var zero [32]byte
	if u.PasswordHash != zero {
		sum := sha256.Sum256(pass)
		if subtle.ConstantTimeCompare(sum[:], u.PasswordHash[:]) == 1 {
			return true, true
		}
	}
	return false, false
}

// AuthBasicHandler exchanges x-user/x-pass credentials for an opaque user
// bearer token stored as a SHA-256 hash in auth_token. Legacy SHA-256 password
// hashes are transparently upgraded to Argon2id upon successful verification.
func (c *Core) AuthBasicHandler(ctx *fasthttp.RequestCtx) {
	username := strings.TrimSpace(string(ctx.Request.Header.Peek("x-user")))
	pass := ctx.Request.Header.Peek("x-pass")

	if username == "" || len(pass) == 0 {
		c.fail(ctx, http.StatusUnauthorized, "invalid credentials")
		return
	}

	sctx, cancel := c.storeCtx()
	defer cancel()

	var (
		rawToken  string
		expiresAt time.Time
	)
	err := c.store.Begin(sctx, func(tx store.Tx) error {
		u, err := tx.GetUser(username)
		if err != nil {
			return errors.New("invalid credentials")
		}

		ok, needsUpgrade := verifyUserPassword(u, pass)
		if !ok {
			return errors.New("invalid credentials")
		}

		if needsUpgrade {
			argonHash, err := vault.HashPassword(string(pass))
			if err != nil {
				return errors.New("error while upgrading credentials")
			}
			u.PasswordArgon2 = argonHash
			u.PasswordHash = [32]byte{}
			if err := tx.PutUser(u); err != nil {
				return err
			}
		}

		tokID, err := generateID("usrtok", 24)
		if err != nil {
			return errors.New("error while creating token")
		}
		raw, hash, err := GenerateOpaqueToken(TokenPrefixUser)
		if err != nil {
			return errors.New("error while creating token")
		}

		now := time.Now().UTC()
		expires := now.Add(HumanTokenValidity)

		if err := tx.PutAuthToken(store.AuthToken{
			ID:        tokID,
			TokenHash: hash,
			Kind:      store.AuthTokenUser,
			UserEmail: u.Email,
			CreatedAt: now,
			ExpiresAt: expires,
		}); err != nil {
			return err
		}

		rawToken = raw
		expiresAt = expires
		return nil
	})
	if err != nil {
		c.fail(ctx, http.StatusUnauthorized, err.Error())
		return
	}

	writeJSON(ctx, http.StatusOK, LoginResponse{
		Token:     rawToken,
		ExpiresAt: expiresAt.Format(time.RFC3339),
	})
}

// --- password change ---

var (
	errInvalidOldPass = errors.New("invalid current password")
	errUserNotFound   = errors.New("User not found")
)

// ChangePasswordHandler updates a user's password to a new Argon2id hash and
// revokes all existing sessions for that user.
//
// Authorization rules:
//   - Callers with super:* may reset any user's password without x-old-pass.
//   - Non-admin callers may only change their own password (x-user == caller
//     email) and MUST present a valid x-old-pass header.
func (c *Core) ChangePasswordHandler(ctx *fasthttp.RequestCtx) {
	principal, ok := principalFrom(ctx)
	if !ok {
		c.fail(ctx, http.StatusForbidden, contract.MsgInsufficientPerms)
		return
	}

	username := strings.TrimSpace(string(ctx.Request.Header.Peek("x-user")))
	newPass := ctx.Request.Header.Peek("x-pass")
	oldPass := ctx.Request.Header.Peek("x-old-pass")

	if username == "" {
		c.fail(ctx, http.StatusBadRequest, "x-user header is required")
		return
	}
	if len(newPass) == 0 {
		c.fail(ctx, http.StatusBadRequest, "x-pass header is required")
		return
	}

	isAdmin := hasPermission(ctx, PermSuperAdmin)
	if !isAdmin {
		if !strings.EqualFold(username, principal.Email) {
			c.fail(ctx, http.StatusForbidden, contract.MsgInsufficientPerms)
			return
		}
		if len(oldPass) == 0 {
			c.fail(ctx, http.StatusBadRequest, "x-old-pass header is required")
			return
		}
	}

	sctx, cancel := c.storeCtx()
	defer cancel()

	err := c.store.Begin(sctx, func(tx store.Tx) error {
		u, err := tx.GetUser(username)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return errUserNotFound
			}
			return err
		}

		if !isAdmin {
			if valid, _ := verifyUserPassword(u, oldPass); !valid {
				return errInvalidOldPass
			}
		}

		argonHash, err := vault.HashPassword(string(newPass))
		if err != nil {
			return err
		}

		u.PasswordArgon2 = argonHash
		u.PasswordHash = [32]byte{}
		if err := tx.PutUser(u); err != nil {
			return err
		}

		if err := tx.RevokeUserTokens(u.Email); err != nil {
			return err
		}

		return tx.AppendAudit(store.AuditEvent{
			Timestamp: time.Now(), Username: actorFrom(ctx),
			Action:  "change_password",
			Details: map[string]any{"target_user": username},
		})
	})
	if err != nil {
		if errors.Is(err, errInvalidOldPass) {
			c.fail(ctx, http.StatusUnauthorized, err.Error())
			return
		}
		c.fail(ctx, http.StatusInternalServerError, err.Error())
		return
	}

	// Bare 200 preserved for wire compatibility with existing clients.
}
