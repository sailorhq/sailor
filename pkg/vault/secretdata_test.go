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
package vault_test

import (
	"encoding/json"
	"testing"

	"github.com/sailorhq/sailor/pkg/vault"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testSecretKey = "server-secret-key"
	testAccessKey = "server-access-key"
)

func TestEncryptSecretData_RoundTripsThroughDecrypt(t *testing.T) {
	secrets := map[string]string{
		"api_key":    "shh-do-not-tell",
		"db_pass":    "hunter2",
		"empty_val":  "",
		"unicode_ok": "héllo wörld 🔐",
	}

	content, err := vault.EncryptSecretData(secrets, testSecretKey, testAccessKey)
	require.NoError(t, err, "encrypting must succeed with valid key material")

	got, err := vault.DecryptSecretData(content, testSecretKey, testAccessKey)
	require.NoError(t, err, "decrypting content this package itself encrypted must succeed")

	assert.Equal(t, secrets, got, "round trip must reproduce every value exactly, including empty and unicode values")
}

func TestEncryptSecretData_StoresCiphertextNotPlaintext(t *testing.T) {
	secrets := map[string]string{"api_key": "shh-do-not-tell"}

	content, err := vault.EncryptSecretData(secrets, testSecretKey, testAccessKey)
	require.NoError(t, err)

	var records map[string]vault.SecretRecord
	require.NoError(t, json.Unmarshal(content, &records), "stored content must be the SecretRecord JSON shape v0 persisted")

	rec, ok := records["api_key"]
	require.True(t, ok, "expected an api_key record")
	assert.NotContains(t, rec.EncryptedSecret, "shh-do-not-tell",
		"the stored record must never contain the plaintext secret")
	assert.NotEmpty(t, rec.EncryptedDEK, "expected a non-empty encrypted DEK")
}

func TestEncryptSecretData_DifferentKeysProduceDifferentCiphertext(t *testing.T) {
	secrets := map[string]string{"api_key": "shh-do-not-tell"}

	a, err := vault.EncryptSecretData(secrets, testSecretKey, testAccessKey)
	require.NoError(t, err)
	b, err := vault.EncryptSecretData(secrets, "a-different-secret-key", testAccessKey)
	require.NoError(t, err)

	assert.NotEqual(t, a, b, "a different instance key must produce different ciphertext for the same plaintext")

	// And decrypting "a" with "b"'s key material must fail rather than
	// silently return garbage -- a wrong KEK must not be confused with "no
	// such secret".
	_, err = vault.DecryptSecretData(a, "a-different-secret-key", testAccessKey)
	assert.Error(t, err, "decrypting with the wrong instance key must fail")
}

func TestDecryptSecretData_RejectsMalformedContent(t *testing.T) {
	_, err := vault.DecryptSecretData([]byte("not json at all"), testSecretKey, testAccessKey)
	assert.Error(t, err, "malformed content must be a decode error, not a panic or a silently empty map")
}

func TestEncryptSecretData_EmptyMapProducesEmptyRecordSet(t *testing.T) {
	content, err := vault.EncryptSecretData(map[string]string{}, testSecretKey, testAccessKey)
	require.NoError(t, err)

	got, err := vault.DecryptSecretData(content, testSecretKey, testAccessKey)
	require.NoError(t, err)
	assert.Empty(t, got)
}
