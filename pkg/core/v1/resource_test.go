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
package v1_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	v1 "github.com/sailorhq/sailor/pkg/core/v1"
)

func TestSailorResource_UnmarshalJSON_NewGatekeeperScript(t *testing.T) {
	var r v1.SailorResource
	err := json.Unmarshal([]byte(`{"gatekeeper_script":"required(rs.email);","setting":{"lang":"go"}}`), &r)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if r.GatekeeperScript != "required(rs.email);" {
		t.Errorf("expected script to be preserved, got %q", r.GatekeeperScript)
	}
	if r.Setting == nil || r.Setting.Lang != "go" {
		t.Errorf("expected setting to be decoded alongside the script, got %+v", r.Setting)
	}
}

func TestSailorResource_UnmarshalJSON_LegacyObjectSchemaIsDiscarded(t *testing.T) {
	// resources created before this was a plain "gatekeeper_script" string
	// may still have an object stored under the old "schema" key (a
	// go-validator rule map) — decoding must not fail, it should just
	// discard the legacy value.
	var r v1.SailorResource
	err := json.Unmarshal([]byte(`{"schema":{"strict":false},"setting":{"lang":"go"}}`), &r)
	if err != nil {
		t.Fatalf("expected legacy object-shaped schema to decode without error, got: %v", err)
	}
	if r.GatekeeperScript != "" {
		t.Errorf("expected legacy schema to be discarded to empty string, got %q", r.GatekeeperScript)
	}
	if r.Setting == nil || r.Setting.Lang != "go" {
		t.Errorf("expected setting to still be decoded correctly, got %+v", r.Setting)
	}
}

func TestSailorResource_UnmarshalJSON_OldSchemaKeyIsIgnored(t *testing.T) {
	// resources stored under the pre-rename "schema" key (even a valid
	// string value) have no "gatekeeper_script" key at all post-upgrade -
	// this must decode to an empty script, not an error, same as any other
	// resource predating this field.
	var r v1.SailorResource
	err := json.Unmarshal([]byte(`{"schema":"required(rs.email);","setting":{"lang":"go"}}`), &r)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if r.GatekeeperScript != "" {
		t.Errorf("expected the old \"schema\" key to be ignored, got %q", r.GatekeeperScript)
	}
}

func TestSailorResource_UnmarshalJSON_MissingGatekeeperScript(t *testing.T) {
	var r v1.SailorResource
	err := json.Unmarshal([]byte(`{"setting":{"lang":"go"}}`), &r)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if r.GatekeeperScript != "" {
		t.Errorf("expected empty script when absent, got %q", r.GatekeeperScript)
	}
}

func TestGetResourceList_ReturnsNames(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			t.Errorf("expected GET, got %s", r.Method)
		}
		if r.URL.Path != "/api/v1/project/ns_app/resources" {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}

		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`["config","secret","my-resource"]`))
	}))
	defer server.Close()

	client := v1.CoreV1(server.URL, "token")
	resources, err := client.GetResourceList("ns", "app", "token")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(resources) != 3 || resources[2] != "my-resource" {
		t.Errorf("unexpected resources: %+v", resources)
	}
}

func TestGetResourceList_ServerError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		w.Write([]byte(`{"message":"no such project in sailor"}`))
	}))
	defer server.Close()

	client := v1.CoreV1(server.URL, "token")
	if _, err := client.GetResourceList("ns", "app", "token"); err == nil {
		t.Error("expected an error on server failure")
	}
}

func TestIsResourceEncrypted(t *testing.T) {
	cases := []struct {
		name   string
		header string
		want   bool
	}{
		{"encrypted true", "true", true},
		{"encrypted false", "false", false},
		{"header absent", "", false},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if c.header != "" {
					w.Header().Set("x-resource-encrypted", c.header)
				}
				w.WriteHeader(http.StatusNotFound)
				w.Write([]byte(`{"message":"this resource was never deployed!"}`))
			}))
			defer server.Close()

			client := v1.CoreV1(server.URL, "token")
			got, err := client.IsResourceEncrypted("ns", "app", "my-resource")
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != c.want {
				t.Errorf("expected %v, got %v", c.want, got)
			}
		})
	}
}

func TestGetResource_SendsServerDecryptHeaderAndReadsDecryptedFlag(t *testing.T) {
	var gotDecryptHeader string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotDecryptHeader = r.Header.Get("X-Sailor-Decrypt")
		w.Header().Set("x-resource-version", "3")
		w.Header().Set("x-resource-encrypted", "true")
		w.Header().Set("x-resource-decrypted", "true")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"db_pass":"secret"}`))
	}))
	defer server.Close()

	client := v1.CoreV1(server.URL, "slr_usr_test")
	res, err := client.GetResource("payments", "checkout", "secrets")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if gotDecryptHeader != "server" {
		t.Errorf("expected X-Sailor-Decrypt=server, got %q", gotDecryptHeader)
	}
	if !res.Encrypted || !res.Decrypted {
		t.Errorf("expected Encrypted=true and Decrypted=true, got %+v", res)
	}
	if string(res.Data) != `{"db_pass":"secret"}` {
		t.Errorf("unexpected data: %s", string(res.Data))
	}
}
