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
package vault

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"golang.org/x/crypto/hkdf"
)

const (
	// ScopedEnvelopeVersion is the current Ideal v1 ciphertext format version.
	ScopedEnvelopeVersion = 2
	// ScopedAlgorithm identifies the AEAD cipher used in ScopedEnvelope.
	ScopedAlgorithm = "AES-256-GCM"
	// MinMasterKeyBytes enforces 256-bit minimum entropy for SAILOR_MASTER_KEY.
	MinMasterKeyBytes = 32
)

// ScopedEnvelope is the Ideal v1 at-rest ciphertext envelope. Each ciphertext
// is encrypted under a scope-derived HKDF subkey and authenticated with the
// scope string as AES-GCM Additional Authenticated Data (AAD), preventing
// cross-project or cross-resource ciphertext transplantation.
type ScopedEnvelope struct {
	Version    int    `json:"v"`
	Algorithm  string `json:"alg"`
	Ciphertext string `json:"ct"`
}

var disallowedWeakKeys = map[string]bool{
	"sailor-v1-secret": true,
	"sailor-v1-token":  true,
	"sailor-v1-access": true,
	"secret":           true,
	"changeme":         true,
}

// ParseMasterKey parses a master key supplied via environment or flag.
// It accepts:
//   - a 64+ character hex string (decoding to >= 32 bytes), or
//   - a standard/raw/URL base64 string decoding to >= 32 bytes, or
//   - a raw passphrase of >= 32 bytes (not matching disallowed weak literals).
func ParseMasterKey(raw string) ([]byte, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, errors.New("master key is empty")
	}
	if disallowedWeakKeys[strings.ToLower(s)] {
		return nil, errors.New("master key matches a disallowed insecure default")
	}

	if len(s) >= 64 && len(s)%2 == 0 {
		if b, err := hex.DecodeString(s); err == nil && len(b) >= MinMasterKeyBytes {
			return b, nil
		}
	}

	for _, enc := range []*base64.Encoding{
		base64.StdEncoding,
		base64.RawStdEncoding,
		base64.URLEncoding,
		base64.RawURLEncoding,
	} {
		if b, err := enc.DecodeString(s); err == nil && len(b) >= MinMasterKeyBytes {
			return b, nil
		}
	}

	if len(s) < MinMasterKeyBytes {
		return nil, fmt.Errorf("master key must be at least %d bytes", MinMasterKeyBytes)
	}
	return []byte(s), nil
}

// GenerateMasterKey generates a fresh 32-byte cryptographically random master key.
func GenerateMasterKey() ([]byte, error) {
	key := make([]byte, MinMasterKeyBytes)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	return key, nil
}

// MasterKeyCanary returns a non-reversible HMAC-SHA256 fingerprint of masterKey
// persisted in instance_settings so startup fails fast if the wrong key is mounted.
func MasterKeyCanary(masterKey []byte) string {
	mac := hmac.New(sha256.New, masterKey)
	mac.Write([]byte("sailor-v1-master-key-canary"))
	return hex.EncodeToString(mac.Sum(nil))
}

// DeriveSubkey derives a 32-byte purpose-bound subkey from masterKey via HKDF-SHA256.
func DeriveSubkey(masterKey []byte, scope string) ([]byte, error) {
	if len(masterKey) < MinMasterKeyBytes {
		return nil, fmt.Errorf("master key too short: got %d bytes, want at least %d", len(masterKey), MinMasterKeyBytes)
	}
	if scope == "" {
		return nil, errors.New("scope must not be empty")
	}
	r := hkdf.New(sha256.New, masterKey, nil, []byte("sailor/v1/"+scope))
	sub := make([]byte, 32)
	if _, err := io.ReadFull(r, sub); err != nil {
		return nil, err
	}
	return sub, nil
}

// SealScoped encrypts plaintext under a scope-derived subkey using AES-256-GCM
// with scope bound as AAD and returns the JSON-encoded ScopedEnvelope.
func SealScoped(masterKey []byte, scope string, plaintext []byte) ([]byte, error) {
	subkey, err := DeriveSubkey(masterKey, scope)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(subkey)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, NonceSize)
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	sealed := gcm.Seal(nonce, nonce, plaintext, []byte(scope))
	env := ScopedEnvelope{
		Version:    ScopedEnvelopeVersion,
		Algorithm:  ScopedAlgorithm,
		Ciphertext: base64.StdEncoding.EncodeToString(sealed),
	}
	return json.Marshal(env)
}

// OpenScoped decrypts and authenticates a JSON-encoded ScopedEnvelope for scope.
func OpenScoped(masterKey []byte, scope string, data []byte) ([]byte, error) {
	var env ScopedEnvelope
	if err := json.Unmarshal(data, &env); err != nil {
		return nil, fmt.Errorf("decoding scoped envelope: %w", err)
	}
	if env.Version != ScopedEnvelopeVersion || env.Algorithm != ScopedAlgorithm || env.Ciphertext == "" {
		return nil, errors.New("invalid or unsupported scoped envelope")
	}
	raw, err := base64.StdEncoding.DecodeString(env.Ciphertext)
	if err != nil {
		return nil, fmt.Errorf("decoding ciphertext: %w", err)
	}
	if len(raw) < NonceSize {
		return nil, errors.New("ciphertext too short")
	}
	subkey, err := DeriveSubkey(masterKey, scope)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(subkey)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	plain, err := gcm.Open(nil, raw[:NonceSize], raw[NonceSize:], []byte(scope))
	if err != nil {
		return nil, fmt.Errorf("decrypting scoped envelope: %w", err)
	}
	return plain, nil
}

// IsScopedEnvelope reports whether data is already a v2 ScopedEnvelope JSON blob.
func IsScopedEnvelope(data []byte) bool {
	var env ScopedEnvelope
	if err := json.Unmarshal(data, &env); err != nil {
		return false
	}
	return env.Version == ScopedEnvelopeVersion && env.Algorithm == ScopedAlgorithm && env.Ciphertext != ""
}
