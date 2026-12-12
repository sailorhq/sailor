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
	"encoding/json"
	"fmt"
)

// EncryptSecretData envelope-encrypts a flat secret map into the JSON shape
// persisted as an encrypted resource's release content: one SecretRecord per
// key, each under its own DEK, every DEK wrapped by a KEK derived from the
// instance's own key material. Mirrors v0's createdep.go exactly, so a value
// encrypted here decrypts identically through DecryptSecretData or through
// the SDK's own client-side decryption path.
func EncryptSecretData(secrets map[string]string, secretKey, accessKey string) ([]byte, error) {
	kek, err := DeriveKEK(secretKey, []byte(accessKey))
	if err != nil {
		return nil, fmt.Errorf("deriving KEK: %w", err)
	}

	records := make(map[string]SecretRecord, len(secrets))
	for k, v := range secrets {
		dek, err := GenerateDEK()
		if err != nil {
			return nil, fmt.Errorf("generating DEK for %q: %w", k, err)
		}

		encryptedSecret, _, err := EncryptWithDEK(v, dek)
		if err != nil {
			return nil, fmt.Errorf("encrypting value for %q: %w", k, err)
		}

		encryptedDEK, err := EncryptDEK(dek, kek)
		if err != nil {
			return nil, fmt.Errorf("encrypting DEK for %q: %w", k, err)
		}

		records[k] = SecretRecord{
			EncryptedSecret: encryptedSecret,
			EncryptedDEK:    encryptedDEK,
		}
	}

	return json.Marshal(records)
}

// DecryptSecretData reverses EncryptSecretData: given a stored release's
// ciphertext content, it reconstructs the plaintext secret map. Used
// server-side only -- "Sailor decrypts, not the plug" -- so a plug never
// needs the instance's KEK material.
func DecryptSecretData(content []byte, secretKey, accessKey string) (map[string]string, error) {
	var records map[string]SecretRecord
	if err := json.Unmarshal(content, &records); err != nil {
		return nil, fmt.Errorf("decoding stored secret records: %w", err)
	}

	kek, err := DeriveKEK(secretKey, []byte(accessKey))
	if err != nil {
		return nil, fmt.Errorf("deriving KEK: %w", err)
	}

	secrets := make(map[string]string, len(records))
	for k, rec := range records {
		dek, err := DecryptDEK(rec.EncryptedDEK, kek)
		if err != nil {
			return nil, fmt.Errorf("decrypting DEK for %q: %w", k, err)
		}

		plain, err := DecryptWithDEK(rec.EncryptedSecret, dek)
		if err != nil {
			return nil, fmt.Errorf("decrypting value for %q: %w", k, err)
		}

		secrets[k] = plain
	}

	return secrets, nil
}
