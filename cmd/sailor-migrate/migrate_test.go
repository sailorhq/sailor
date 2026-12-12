package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/sailorhq/sailor/internal/api"
	"github.com/sailorhq/sailor/internal/store"
	"github.com/sailorhq/sailor/pkg/vault"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func testMasterKey(seed byte) []byte {
	k := make([]byte, 32)
	for i := range k {
		k[i] = seed + byte(i)
	}
	return k
}

func TestReencryptReleaseContent_MigratesAndIsIdempotent(t *testing.T) {
	masterKey := testMasterKey(7)
	scope := api.SecretScope(store.NewProjectKey("payments", "checkout"), "secrets")

	legacyBlob, err := vault.EncryptSecretData(map[string]string{
		"db_pass": "s3cr3t!",
		"api_key": "tok_live_123",
	}, "legacy-secret", "legacy-access")
	require.NoError(t, err)

	// First pass migrates legacy blob -> ScopedEnvelope.
	sealed, migrated, err := reencryptReleaseContent(legacyBlob, "legacy-secret", "legacy-access", masterKey, scope)
	require.NoError(t, err)
	assert.True(t, migrated)
	assert.True(t, vault.IsScopedEnvelope(sealed))
	assert.NotContains(t, string(sealed), "s3cr3t!")

	plain, err := vault.OpenScoped(masterKey, scope, sealed)
	require.NoError(t, err)
	assert.JSONEq(t, `{"api_key":"tok_live_123","db_pass":"s3cr3t!"}`, string(plain))

	// Second pass is idempotent (already migrated).
	sealed2, migrated2, err := reencryptReleaseContent(sealed, "", "", masterKey, scope)
	require.NoError(t, err)
	assert.False(t, migrated2)
	assert.Equal(t, sealed, sealed2)

	// Wrong master key on already-migrated envelope must fail verification.
	_, _, err = reencryptReleaseContent(sealed, "", "", testMasterKey(99), scope)
	assert.Error(t, err)

	// Wrong legacy key on unmigrated blob must fail.
	_, _, err = reencryptReleaseContent(legacyBlob, "wrong-secret", "legacy-access", masterKey, scope)
	assert.Error(t, err)

	// Missing legacy keys on unmigrated blob must fail.
	_, _, err = reencryptReleaseContent(legacyBlob, "", "", masterKey, scope)
	assert.Error(t, err)
}

func TestSealSettingsSecrets_SealsPlaintextAndIsIdempotent(t *testing.T) {
	masterKey := testMasterKey(3)
	raw := map[string]any{
		"oidc": bson.D{
			{Key: "client_id", Value: "cid"},
			{Key: "client_secret", Value: "my-oidc-secret"},
		},
		"s3": map[string]any{
			"bucket":    "b1",
			"secretKey": "my-s3-secret",
		},
	}

	n, err := sealSettingsSecrets(raw, masterKey)
	require.NoError(t, err)
	assert.Equal(t, 2, n)

	oidcSealed := raw["oidc"].(map[string]any)["client_secret"].(string)
	s3Sealed := raw["s3"].(map[string]any)["secretKey"].(string)
	assert.True(t, vault.IsScopedEnvelope([]byte(oidcSealed)))
	assert.True(t, vault.IsScopedEnvelope([]byte(s3Sealed)))

	plainOIDC, err := vault.OpenScoped(masterKey, settingsOIDCScope, []byte(oidcSealed))
	require.NoError(t, err)
	assert.Equal(t, "my-oidc-secret", string(plainOIDC))

	plainS3, err := vault.OpenScoped(masterKey, settingsS3Scope, []byte(s3Sealed))
	require.NoError(t, err)
	assert.Equal(t, "my-s3-secret", string(plainS3))

	// Second run is a verified no-op.
	n2, err := sealSettingsSecrets(raw, masterKey)
	require.NoError(t, err)
	assert.Equal(t, 0, n2)

	// Wrong master key fails verification.
	_, err = sealSettingsSecrets(raw, testMasterKey(88))
	assert.Error(t, err)
}

func TestWriteTokensFile_WritesMode0600(t *testing.T) {
	outPath := filepath.Join(t.TempDir(), "sub", "migrated-app-tokens.json")
	tokens := map[string]MintedProjectToken{
		"payments_checkout": {
			SailorURI:   "sailor://sailor.example.com/payments/checkout",
			SailorToken: "slr_app_abc123",
			TokenID:     "apptok-001",
			ExpiresAt:   "2027-12-13T00:00:00Z",
		},
	}

	require.NoError(t, writeTokensFile(outPath, tokens))

	info, err := os.Stat(outPath)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0600), info.Mode().Perm())

	b, err := os.ReadFile(outPath)
	require.NoError(t, err)
	var decoded map[string]MintedProjectToken
	require.NoError(t, json.Unmarshal(b, &decoded))
	assert.Equal(t, tokens, decoded)
}
