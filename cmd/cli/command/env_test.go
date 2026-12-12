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
package command

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func makeTestJWT(t *testing.T, exp int64) string {
	t.Helper()
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
	payloadBytes, err := json.Marshal(map[string]any{"exp": exp})
	if err != nil {
		t.Fatalf("failed to marshal payload: %v", err)
	}
	payload := base64.RawURLEncoding.EncodeToString(payloadBytes)
	return strings.Join([]string{header, payload, "fakesignature"}, ".")
}

func TestTokenExpiry_ValidToken(t *testing.T) {
	exp := time.Now().Add(5 * time.Hour).Unix()
	token := makeTestJWT(t, exp)

	got, ok := tokenExpiry(token)
	if !ok {
		t.Fatal("expected ok=true for a valid token")
	}
	if got.Unix() != exp {
		t.Errorf("expected exp %d, got %d", exp, got.Unix())
	}
}

func TestTokenExpiry_MalformedToken(t *testing.T) {
	cases := []string{"", "not-a-jwt", "only.two", "a.b.c.d"}
	for _, c := range cases {
		if _, ok := tokenExpiry(c); ok {
			t.Errorf("expected ok=false for malformed token %q", c)
		}
	}
}

func TestTokenExpiry_InvalidBase64Payload(t *testing.T) {
	token := "header.###notbase64###.sig"
	if _, ok := tokenExpiry(token); ok {
		t.Error("expected ok=false for an invalid base64 payload")
	}
}

func TestTokenExpiry_MissingExpClaim(t *testing.T) {
	header := base64.RawURLEncoding.EncodeToString([]byte(`{}`))
	payload := base64.RawURLEncoding.EncodeToString([]byte(`{"email":"a@b.com"}`))
	token := header + "." + payload + ".sig"
	if _, ok := tokenExpiry(token); ok {
		t.Error("expected ok=false when the exp claim is absent")
	}
}

func TestFormatExpiry(t *testing.T) {
	// wantAny lists acceptable substrings for each case - formatExpiry
	// truncates time.Until(exp) against a fresh time.Now(), so a few
	// milliseconds of real elapsed time between building "exp" here and
	// formatExpiry's own clock read can legitimately shift the truncated
	// unit down by one (e.g. 48h becomes "in 1d" rather than "in 2d").
	cases := []struct {
		name    string
		offset  time.Duration
		wantAny []string
	}{
		{"future days", 48 * time.Hour, []string{"in 2d", "in 1d"}},
		{"future hours", 3 * time.Hour, []string{"in 3h", "in 2h"}},
		{"future minutes", 10 * time.Minute, []string{"in 10m", "in 9m"}},
		{"expired", -1 * time.Hour, []string{"expired"}},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := formatExpiry(time.Now().Add(c.offset))
			for _, want := range c.wantAny {
				if strings.Contains(got, want) {
					return
				}
			}
			t.Errorf("formatExpiry(now%+v) = %q, want one of %v", c.offset, got, c.wantAny)
		})
	}
}

func TestUpdateConfig_Writes0600AndTightensLegacy0755(t *testing.T) {
	dir := filepath.Join(t.TempDir(), ".sailor")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	cfgPath := filepath.Join(dir, "config")
	if err := os.WriteFile(cfgPath, []byte(`{"env":"local"}`), 0755); err != nil {
		t.Fatalf("seed legacy config: %v", err)
	}

	exp := time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339)
	if err := updateToken("prod", "slr_usr_secret", exp, dir); err != nil {
		t.Fatalf("updateToken: %v", err)
	}

	dirInfo, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("stat dir: %v", err)
	}
	if got := dirInfo.Mode().Perm(); got != 0700 {
		t.Errorf("expected dir mode 0700, got %#o", got)
	}

	fileInfo, err := os.Stat(cfgPath)
	if err != nil {
		t.Fatalf("stat config: %v", err)
	}
	if got := fileInfo.Mode().Perm(); got != 0600 {
		t.Errorf("expected config mode 0600, got %#o", got)
	}

	loaded, err := GetConfig(dir)
	if err != nil {
		t.Fatalf("GetConfig: %v", err)
	}
	if loaded.Tokens["prod"] != "slr_usr_secret" {
		t.Errorf("unexpected token: %q", loaded.Tokens["prod"])
	}
	if loaded.TokenExpiry["prod"] != exp {
		t.Errorf("unexpected expiry: %q", loaded.TokenExpiry["prod"])
	}
}
