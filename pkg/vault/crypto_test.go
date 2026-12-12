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
	"testing"

	"github.com/sailorhq/sailor/pkg/vault"
)

// TestEnvelopeEncryption_FullRoundTrip mirrors the actual production chain
// (createdep.go's write path, and the read/rollback-revalidation path this
// migration wires in): derive a KEK from server settings, generate a DEK per
// secret, encrypt the secret with the DEK, encrypt the DEK with the KEK, then
// reverse all of it. This is the one test that would have caught a real bug
// if DecryptWithDEK/DecryptDEK's nonce-prefix convention ever drifted from
// EncryptWithDEK/EncryptDEK's.
func TestEnvelopeEncryption_FullRoundTrip(t *testing.T) {
	kek, err := vault.DeriveKEK("server-secret-key", []byte("server-access-key"))
	if err != nil {
		t.Fatalf("DeriveKEK failed: %v", err)
	}

	dek, err := vault.GenerateDEK()
	if err != nil {
		t.Fatalf("GenerateDEK failed: %v", err)
	}

	plaintext := "super-secret-value"
	encryptedSecret, _, err := vault.EncryptWithDEK(plaintext, dek)
	if err != nil {
		t.Fatalf("EncryptWithDEK failed: %v", err)
	}

	encryptedDEK, err := vault.EncryptDEK(dek, kek)
	if err != nil {
		t.Fatalf("EncryptDEK failed: %v", err)
	}

	// --- reverse it, as a later read/rollback would ---
	decryptedDEK, err := vault.DecryptDEK(encryptedDEK, kek)
	if err != nil {
		t.Fatalf("DecryptDEK failed: %v", err)
	}
	if string(decryptedDEK) != string(dek) {
		t.Errorf("decrypted DEK does not match original: got %x, want %x", decryptedDEK, dek)
	}

	decryptedSecret, err := vault.DecryptWithDEK(encryptedSecret, decryptedDEK)
	if err != nil {
		t.Fatalf("DecryptWithDEK failed: %v", err)
	}
	if decryptedSecret != plaintext {
		t.Errorf("decrypted secret = %q, want %q", decryptedSecret, plaintext)
	}
}

func TestGenerateDEK_LengthAndRandomness(t *testing.T) {
	a, err := vault.GenerateDEK()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(a) != vault.DEKLength {
		t.Errorf("expected DEK length %d, got %d", vault.DEKLength, len(a))
	}

	b, err := vault.GenerateDEK()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if string(a) == string(b) {
		t.Errorf("expected two generated DEKs to differ, got identical values")
	}
}

func TestDeriveKEK_DeterministicForSameInputs(t *testing.T) {
	kek1, err := vault.DeriveKEK("passphrase", []byte("salt"))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	kek2, err := vault.DeriveKEK("passphrase", []byte("salt"))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if string(kek1) != string(kek2) {
		t.Errorf("expected DeriveKEK to be deterministic for identical inputs")
	}
}

func TestDeriveKEK_DifferentSaltProducesDifferentKEK(t *testing.T) {
	kek1, err := vault.DeriveKEK("passphrase", []byte("salt-a"))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	kek2, err := vault.DeriveKEK("passphrase", []byte("salt-b"))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if string(kek1) == string(kek2) {
		t.Errorf("expected different salts to produce different KEKs")
	}
}

func TestDecryptWithDEK_WrongDEKFails(t *testing.T) {
	dek, _ := vault.GenerateDEK()
	wrongDEK, _ := vault.GenerateDEK()

	encrypted, _, err := vault.EncryptWithDEK("value", dek)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if _, err := vault.DecryptWithDEK(encrypted, wrongDEK); err == nil {
		t.Errorf("expected decryption with the wrong DEK to fail")
	}
}

func TestDecryptWithDEK_TooShortCiphertextFails(t *testing.T) {
	dek, _ := vault.GenerateDEK()
	if _, err := vault.DecryptWithDEK("dG9vc2hvcnQ=", dek); err == nil {
		t.Errorf("expected an error for ciphertext shorter than the nonce size")
	}
}

func TestDecryptDEK_WrongKEKFails(t *testing.T) {
	kek, _ := vault.DeriveKEK("passphrase", []byte("salt"))
	wrongKEK, _ := vault.DeriveKEK("different-passphrase", []byte("salt"))

	dek, _ := vault.GenerateDEK()
	encryptedDEK, err := vault.EncryptDEK(dek, kek)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if _, err := vault.DecryptDEK(encryptedDEK, wrongKEK); err == nil {
		t.Errorf("expected decryption with the wrong KEK to fail")
	}
}
