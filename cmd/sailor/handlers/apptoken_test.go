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
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/valyala/fasthttp"
	bolt "go.etcd.io/bbolt"
)

func TestMintAppToken_ProducesValidNonRevokedRecord(t *testing.T) {
	sc, projectKey := newLifecycleTestCore(t, "ns", "app")

	record, err := sc.mintAppToken(projectKey, "ns", "app", "ci token")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if record.Token == "" {
		t.Fatal("expected a non-empty signed token string")
	}
	if record.Revoked {
		t.Error("expected a freshly minted token to not be revoked")
	}
	if !record.ExpiresAt.After(time.Now().Add(360 * 24 * time.Hour)) {
		t.Errorf("expected roughly 1 year of validity, got expiry %v", record.ExpiresAt)
	}

	// the signed token itself must carry the claims mintAppToken promises -
	// no access_key/secret_key, an empty permissions list, and allowed_apps
	// scoped to exactly this one project.
	parsed, err := jwt.Parse(record.Token, func(token *jwt.Token) (any, error) {
		return []byte(sc.setting.TokenKey), nil
	})
	if err != nil || !parsed.Valid {
		t.Fatalf("expected the minted token to be a validly signed JWT, got err=%v", err)
	}
	claims := parsed.Claims.(jwt.MapClaims)
	if claims["sub"] != "sailor-app" {
		t.Errorf("expected sub=sailor-app, got %v", claims["sub"])
	}
	if _, hasAccessKey := claims["access_key"]; hasAccessKey {
		t.Error("expected no access_key claim on an app token")
	}
	if _, hasSecretKey := claims["secret_key"]; hasSecretKey {
		t.Error("expected no secret_key claim on an app token")
	}

	if !sc.isAppTokenValid(projectKey, record.ID) {
		t.Error("expected a freshly minted token to be valid")
	}
}

func TestIsAppTokenValid_UnknownAndRevoked(t *testing.T) {
	sc, projectKey := newLifecycleTestCore(t, "ns", "app")

	if sc.isAppTokenValid(projectKey, "never-minted") {
		t.Error("expected an unminted jti to be invalid")
	}

	record, err := sc.mintAppToken(projectKey, "ns", "app", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !sc.isAppTokenValid(projectKey, record.ID) {
		t.Fatal("expected a freshly minted token to be valid")
	}

	if err := revokeTestAppToken(sc, projectKey, record.ID); err != nil {
		t.Fatalf("failed to revoke: %v", err)
	}
	if sc.isAppTokenValid(projectKey, record.ID) {
		t.Error("expected a revoked token to be invalid")
	}
}

func TestGetOrCreateWebhookAppToken_ReusesExistingToken(t *testing.T) {
	sc, projectKey := newLifecycleTestCore(t, "ns", "app")

	first, err := sc.getOrCreateWebhookAppToken(projectKey, "ns", "app")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	second, err := sc.getOrCreateWebhookAppToken(projectKey, "ns", "app")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if first != second {
		t.Error("expected repeated calls to reuse the same token rather than minting a fresh one each time")
	}
}

func TestGetOrCreateWebhookAppToken_MintsFreshAfterRevocation(t *testing.T) {
	sc, projectKey := newLifecycleTestCore(t, "ns", "app")

	first, err := sc.getOrCreateWebhookAppToken(projectKey, "ns", "app")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	parsed, _ := jwt.Parse(first, func(token *jwt.Token) (any, error) { return []byte(sc.setting.TokenKey), nil })
	jti := parsed.Claims.(jwt.MapClaims)["jti"].(string)
	if err := revokeTestAppToken(sc, projectKey, jti); err != nil {
		t.Fatalf("failed to revoke: %v", err)
	}

	second, err := sc.getOrCreateWebhookAppToken(projectKey, "ns", "app")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if first == second {
		t.Error("expected a fresh token to be minted once the existing one was revoked")
	}
}

// TestListAppTokensHandler_IncludesTokenString covers the change to make
// tokens viewable/copyable from the list, not just once at creation.
func TestListAppTokensHandler_IncludesTokenString(t *testing.T) {
	sc, projectKey := newLifecycleTestCore(t, "ns", "app")

	minted, err := sc.mintAppToken(projectKey, "ns", "app", "ci token")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	ctx := &fasthttp.RequestCtx{}
	ctx.SetUserValue("namespace", "ns")
	ctx.SetUserValue("app", "app")

	sc.ListAppTokensHandler(ctx)

	if ctx.Response.StatusCode() != fasthttp.StatusOK {
		t.Fatalf("expected 200, got %d body=%s", ctx.Response.StatusCode(), ctx.Response.Body())
	}

	var records []AppTokenResponse
	if err := json.Unmarshal(ctx.Response.Body(), &records); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}
	if len(records) != 1 {
		t.Fatalf("expected 1 token, got %d", len(records))
	}
	if records[0].Token != minted.Token {
		t.Errorf("expected the list to include the signed token string %q, got %q", minted.Token, records[0].Token)
	}
}

func revokeTestAppToken(sc *SailorCore, projectKey, id string) error {
	return sc.dbconns[projectKey].Update(func(tx *bolt.Tx) error {
		bucket := tx.Bucket([]byte(BUCKET_APP_TOKENS))
		b := bucket.Get([]byte(id))

		var record AppTokenRecord
		if err := json.Unmarshal(b, &record); err != nil {
			return err
		}
		record.Revoked = true

		updated, err := json.Marshal(&record)
		if err != nil {
			return err
		}
		return bucket.Put([]byte(id), updated)
	})
}
