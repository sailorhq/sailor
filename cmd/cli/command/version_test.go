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
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestCompareVersions(t *testing.T) {
	cases := []struct {
		name             string
		client           string
		server           string
		wantBreaking     bool
		wantMessageEmpty bool
	}{
		{"identical versions", "0.0.4", "0.0.4", false, true},
		{"patch diff pre-1.0", "0.0.4", "0.0.5", false, false},
		{"patch diff post-1.0", "1.2.3", "1.2.9", false, false},
		{"minor diff pre-1.0 is breaking", "0.0.4", "0.1.0", true, false},
		{"minor diff post-1.0 is not breaking", "1.2.3", "1.3.0", false, false},
		{"major diff post-1.0 is breaking", "1.2.3", "2.0.0", true, false},
		{"major diff pre-1.0 vs post-1.0 is breaking", "0.9.0", "1.0.0", true, false},
		{"empty client version is a no-op", "", "1.0.0", false, true},
		{"empty server version is a no-op", "1.0.0", "", false, true},
		{"both empty is a no-op", "", "", false, true},
		{"malformed client version is a no-op", "not-a-version", "1.0.0", false, true},
		{"malformed server version is a no-op", "1.0.0", "not-a-version", false, true},
		{"v-prefixed versions parse fine", "v1.2.3", "v1.2.3", false, true},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			breaking, message := CompareVersions(c.client, c.server)
			if breaking != c.wantBreaking {
				t.Errorf("breaking = %v, want %v", breaking, c.wantBreaking)
			}
			if (message == "") != c.wantMessageEmpty {
				t.Errorf("message = %q, wantEmpty = %v", message, c.wantMessageEmpty)
			}
		})
	}
}

func TestFetchServerVersion_Success(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/setting/manifest" {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"envs":[],"version":"0.0.5"}`))
	}))
	defer server.Close()

	version, err := FetchServerVersion(server.URL)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if version != "0.0.5" {
		t.Errorf("expected version 0.0.5, got %q", version)
	}
}

func TestFetchServerVersion_OlderServerWithNoVersionField(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"envs":[]}`))
	}))
	defer server.Close()

	version, err := FetchServerVersion(server.URL)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if version != "" {
		t.Errorf("expected empty version for an older server, got %q", version)
	}
}

func TestFetchServerVersion_EmptyHost(t *testing.T) {
	if _, err := FetchServerVersion(""); err == nil {
		t.Error("expected an error for an empty host")
	}
}

func TestFetchServerVersion_ServerError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	if _, err := FetchServerVersion(server.URL); err == nil {
		t.Error("expected an error for a 500 response")
	}
}
