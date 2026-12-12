package vault

import (
	"encoding/base64"
	"encoding/hex"
	"testing"
)

func TestParseMasterKey(t *testing.T) {
	rawKey, err := GenerateMasterKey()
	if err != nil {
		t.Fatal(err)
	}

	if got, err := ParseMasterKey(hex.EncodeToString(rawKey)); err != nil || len(got) != 32 {
		t.Fatalf("hex parse failed: len=%d err=%v", len(got), err)
	}
	if got, err := ParseMasterKey(base64.StdEncoding.EncodeToString(rawKey)); err != nil || len(got) != 32 {
		t.Fatalf("base64 parse failed: len=%d err=%v", len(got), err)
	}
	if _, err := ParseMasterKey("sailor-v1-secret"); err == nil {
		t.Fatal("expected weak literal key to be rejected")
	}
	if _, err := ParseMasterKey("too-short"); err == nil {
		t.Fatal("expected short key to be rejected")
	}
}

func TestSealOpenScoped_RoundTripAndScopeIsolation(t *testing.T) {
	masterKey, err := GenerateMasterKey()
	if err != nil {
		t.Fatal(err)
	}
	otherKey, err := GenerateMasterKey()
	if err != nil {
		t.Fatal(err)
	}

	scopeA := "project:payments_checkout/resource:secret"
	scopeB := "project:auth_api/resource:secret"
	plain := []byte(`{"db_pass":"top-secret"}`)

	sealed, err := SealScoped(masterKey, scopeA, plain)
	if err != nil {
		t.Fatalf("SealScoped: %v", err)
	}
	if !IsScopedEnvelope(sealed) {
		t.Fatal("expected IsScopedEnvelope to be true")
	}
	if IsScopedEnvelope([]byte(`{"db_pass":{"encrypted_secret":"a","encrypted_dek":"b"}}`)) {
		t.Fatal("legacy SecretRecord map must not match IsScopedEnvelope")
	}

	got, err := OpenScoped(masterKey, scopeA, sealed)
	if err != nil {
		t.Fatalf("OpenScoped: %v", err)
	}
	if string(got) != string(plain) {
		t.Fatalf("got %q, want %q", got, plain)
	}

	// Cross-scope transplantation must fail AAD + subkey check.
	if _, err := OpenScoped(masterKey, scopeB, sealed); err == nil {
		t.Fatal("expected cross-scope OpenScoped to fail")
	}

	// Wrong master key must fail.
	if _, err := OpenScoped(otherKey, scopeA, sealed); err == nil {
		t.Fatal("expected wrong master key OpenScoped to fail")
	}

	// Canary must differ across master keys and be deterministic.
	c1 := MasterKeyCanary(masterKey)
	c2 := MasterKeyCanary(otherKey)
	if c1 == "" || c1 == c2 || c1 != MasterKeyCanary(masterKey) {
		t.Fatalf("unexpected canaries: c1=%q c2=%q", c1, c2)
	}
}

func TestHashAndVerifyPassword_Argon2id(t *testing.T) {
	encoded, err := HashPassword("correct-horse-battery-staple")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	ok, err := VerifyPassword("correct-horse-battery-staple", encoded)
	if err != nil || !ok {
		t.Fatalf("VerifyPassword valid = %v, err=%v", ok, err)
	}
	ok, err = VerifyPassword("wrong-password", encoded)
	if err != nil || ok {
		t.Fatalf("VerifyPassword wrong = %v, err=%v", ok, err)
	}

	// Two hashes of the same password must have different salts.
	encoded2, err := HashPassword("correct-horse-battery-staple")
	if err != nil {
		t.Fatal(err)
	}
	if encoded == encoded2 {
		t.Fatal("expected distinct random salts for identical passwords")
	}
}
