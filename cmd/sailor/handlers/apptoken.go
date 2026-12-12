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
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/valyala/fasthttp"
	bolt "go.etcd.io/bbolt"
)

// AppTokenRecord is the API-facing metadata for an app token, without the
// signed token string itself - see AppTokenResponse for the shape that
// includes it.
type AppTokenRecord struct {
	ID        string    `json:"id"`
	Note      string    `json:"note,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	ExpiresAt time.Time `json:"expires_at"`
	Revoked   bool      `json:"revoked"`
}

// appTokenStorage is the full bolt-persisted record, including the signed
// token string - needed so getOrCreateWebhookAppToken can find and reuse an
// already-issued token across repeated pod admissions.
type appTokenStorage struct {
	AppTokenRecord
	Token string `json:"token"`
}

// AppTokenResponse rides the signed token string alongside its record -
// returned from both CreateAppTokenHandler and ListAppTokensHandler, so a
// token stays viewable/copyable from the project's token list rather than
// only being shown once at creation time.
type AppTokenResponse struct {
	AppTokenRecord
	Token string `json:"token"`
}

// mintAppToken builds and persists a new app token record for a project.
// Deliberately does NOT embed access_key/secret_key claims (unlike human
// tokens) - an app token that leaked would otherwise hand out the
// instance's master decryption key forever, un-revocably, since JWT
// payloads are plainly base64-decodable offline. Instead, holders fetch key
// material fresh via GetKeyPairHandler, which checks this same revocation
// record on every call.
func (sc *SailorCore) mintAppToken(projectKey, ns, app, note string) (*appTokenStorage, error) {
	tokenID := generateUniqueKey("apptok", 24)
	now := time.Now()
	expiresAt := now.Add(APP_TOKEN_VALIDITY)

	claims := jwt.MapClaims{
		"iss": "sailor",
		"sub": "sailor-app",
		"aud": "sailor",
		"jti": tokenID,
		"ns":  ns,
		"app": app,
		"exp": expiresAt.Unix(),
		"iat": now.Unix(),
		// literal string, not a routes-package constant: routes imports
		// handlers, so handlers importing routes here would be a cycle.
		"roles":        []string{"user"},
		"permissions":  []string{},
		"allowed_apps": []string{projectKey},
	}

	token, err := jwtFromClaims(claims, sc.setting.TokenKey)
	if err != nil {
		return nil, err
	}

	storage := appTokenStorage{
		AppTokenRecord: AppTokenRecord{
			ID:        tokenID,
			Note:      note,
			CreatedAt: now,
			ExpiresAt: expiresAt,
		},
		Token: token,
	}

	err = sc.dbconns[projectKey].Update(func(tx *bolt.Tx) error {
		bucket, err := tx.CreateBucketIfNotExists([]byte(BUCKET_APP_TOKENS))
		if err != nil {
			return err
		}

		b, err := json.Marshal(&storage)
		if err != nil {
			return err
		}
		return bucket.Put([]byte(tokenID), b)
	})
	if err != nil {
		return nil, err
	}

	return &storage, nil
}

// getOrCreateWebhookAppToken returns a still-valid (non-revoked,
// non-expired) app token for a project if one already exists, minting a
// fresh one otherwise - called on every pod admission, so this avoids
// issuing a brand new 1-year token on every single pod restart.
func (sc *SailorCore) getOrCreateWebhookAppToken(projectKey, ns, app string) (string, error) {
	var existing *appTokenStorage
	err := sc.dbconns[projectKey].View(func(tx *bolt.Tx) error {
		bucket := tx.Bucket([]byte(BUCKET_APP_TOKENS))
		if bucket == nil {
			return nil
		}

		return bucket.ForEach(func(_, v []byte) error {
			if existing != nil {
				return nil
			}
			var storage appTokenStorage
			if err := json.Unmarshal(v, &storage); err != nil {
				return nil
			}
			if !storage.Revoked && time.Now().Before(storage.ExpiresAt) && storage.Token != "" {
				existing = &storage
			}
			return nil
		})
	})
	if err != nil {
		return "", err
	}
	if existing != nil {
		return existing.Token, nil
	}

	storage, err := sc.mintAppToken(projectKey, ns, app, "auto-provisioned by k8s admission webhook")
	if err != nil {
		return "", err
	}
	return storage.Token, nil
}

// CreateAppTokenHandler mints a new app token scoped to exactly one
// project, for admin/CLI-driven provisioning (as opposed to the admission
// webhook's own automatic get-or-create path).
func (sc *SailorCore) CreateAppTokenHandler(ctx *fasthttp.RequestCtx) {
	enc := json.NewEncoder(ctx)

	params := extractSailorParams(ctx)
	if params.Ns == "" || params.App == "" {
		ctx.SetStatusCode(http.StatusBadRequest)
		enc.Encode(ResponseMessage{Message: "namespace or app should not be empty"})
		return
	}

	if _, ok := sc.dbconns[params.ProjectKey]; !ok {
		ctx.SetStatusCode(http.StatusInternalServerError)
		enc.Encode(ResponseMessage{Message: "no such project in sailor"})
		return
	}

	var req struct {
		Note string `json:"note"`
	}
	json.Unmarshal(ctx.Request.Body(), &req)

	storage, err := sc.mintAppToken(params.ProjectKey, params.Ns, params.App, req.Note)
	if err != nil {
		ctx.SetStatusCode(http.StatusInternalServerError)
		enc.Encode(ResponseMessage{Message: err.Error()})
		return
	}

	enc.Encode(AppTokenResponse{AppTokenRecord: storage.AppTokenRecord, Token: storage.Token})
}

// ListAppTokensHandler lists app tokens for a project, including each
// token's signed string - callers with view access to a project's tokens
// can always see and copy them again, not just once at creation.
func (sc *SailorCore) ListAppTokensHandler(ctx *fasthttp.RequestCtx) {
	enc := json.NewEncoder(ctx)

	params := extractSailorParams(ctx)
	if params.Ns == "" || params.App == "" {
		ctx.SetStatusCode(http.StatusBadRequest)
		enc.Encode(ResponseMessage{Message: "namespace or app should not be empty"})
		return
	}

	if _, ok := sc.dbconns[params.ProjectKey]; !ok {
		ctx.SetStatusCode(http.StatusInternalServerError)
		enc.Encode(ResponseMessage{Message: "no such project in sailor"})
		return
	}

	records := make([]AppTokenResponse, 0)
	err := sc.dbconns[params.ProjectKey].View(func(tx *bolt.Tx) error {
		bucket := tx.Bucket([]byte(BUCKET_APP_TOKENS))
		if bucket == nil {
			return nil
		}

		return bucket.ForEach(func(_, v []byte) error {
			var storage appTokenStorage
			if err := json.Unmarshal(v, &storage); err != nil {
				return err
			}
			records = append(records, AppTokenResponse{AppTokenRecord: storage.AppTokenRecord, Token: storage.Token})
			return nil
		})
	})
	if err != nil {
		ctx.SetStatusCode(http.StatusInternalServerError)
		enc.Encode(ResponseMessage{Message: err.Error()})
		return
	}

	enc.Encode(records)
}

// RevokeAppTokenHandler marks an app token revoked - Authenticated checks
// this flag on every request an app token makes, so revocation takes
// effect immediately (though, as with any credential system, it cannot
// erase key material a caller already fetched via GetKeyPairHandler before
// revocation).
func (sc *SailorCore) RevokeAppTokenHandler(ctx *fasthttp.RequestCtx) {
	enc := json.NewEncoder(ctx)

	params := extractSailorParams(ctx)
	if params.Ns == "" || params.App == "" {
		ctx.SetStatusCode(http.StatusBadRequest)
		enc.Encode(ResponseMessage{Message: "namespace or app should not be empty"})
		return
	}

	tokenID, ok := ctx.UserValue("id").(string)
	if !ok || tokenID == "" {
		ctx.SetStatusCode(http.StatusBadRequest)
		enc.Encode(ResponseMessage{Message: "token id should not be empty"})
		return
	}

	if _, ok := sc.dbconns[params.ProjectKey]; !ok {
		ctx.SetStatusCode(http.StatusInternalServerError)
		enc.Encode(ResponseMessage{Message: "no such project in sailor"})
		return
	}

	err := sc.dbconns[params.ProjectKey].Update(func(tx *bolt.Tx) error {
		bucket := tx.Bucket([]byte(BUCKET_APP_TOKENS))
		if bucket == nil {
			return fmt.Errorf("no such app token: %s", tokenID)
		}

		b := bucket.Get([]byte(tokenID))
		if b == nil {
			return fmt.Errorf("no such app token: %s", tokenID)
		}

		var storage appTokenStorage
		if err := json.Unmarshal(b, &storage); err != nil {
			return err
		}
		storage.Revoked = true

		updated, err := json.Marshal(&storage)
		if err != nil {
			return err
		}
		return bucket.Put([]byte(tokenID), updated)
	})
	if err != nil {
		ctx.SetStatusCode(http.StatusInternalServerError)
		enc.Encode(ResponseMessage{Message: err.Error()})
		return
	}

	enc.Encode(ResponseMessage{Message: "ok"})
}

// isAppTokenValid reports whether an app token (by jti, within a project)
// exists and is not revoked. Called from Authenticated for any JWT whose
// "sub" claim is "sailor-app" - human tokens never hit this path.
func (sc *SailorCore) isAppTokenValid(projectKey, tokenID string) bool {
	db, ok := sc.dbconns[projectKey]
	if !ok {
		return false
	}

	valid := false
	db.View(func(tx *bolt.Tx) error {
		bucket := tx.Bucket([]byte(BUCKET_APP_TOKENS))
		if bucket == nil {
			return nil
		}

		b := bucket.Get([]byte(tokenID))
		if b == nil {
			return nil
		}

		var storage appTokenStorage
		if err := json.Unmarshal(b, &storage); err != nil {
			return nil
		}
		valid = !storage.Revoked
		return nil
	})

	return valid
}
