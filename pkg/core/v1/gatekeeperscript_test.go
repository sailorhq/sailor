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

func TestTestGatekeeperScript_Passed(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			t.Errorf("expected POST, got %s", r.Method)
		}
		if r.URL.Path != "/api/v1/resource/ns/app/my-resource/gatekeeper/test" {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}

		var body struct {
			Script     string         `json:"script"`
			SampleData map[string]any `json:"sample_data"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("failed to decode request body: %v", err)
		}
		if body.SampleData["replicas"] != float64(3) {
			t.Errorf("expected replicas=3 in request body, got %v", body.SampleData)
		}

		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"passed":true}`))
	}))
	defer server.Close()

	client := v1.CoreV1(server.URL, "token")
	result, err := client.TestGatekeeperScript("ns", "app", "my-resource", "required(rs.replicas);", map[string]any{"replicas": float64(3)})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !result.Passed {
		t.Errorf("expected Passed=true, got %+v", result)
	}
}

func TestTestGatekeeperScript_FailedWithMessages(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"passed":false,"messages":[{"severity":"error","message":"replicas is required","field":"replicas"}]}`))
	}))
	defer server.Close()

	client := v1.CoreV1(server.URL, "token")
	result, err := client.TestGatekeeperScript("ns", "app", "my-resource", "required(rs.replicas);", map[string]any{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Passed {
		t.Errorf("expected Passed=false, got %+v", result)
	}
	if len(result.Messages) != 1 || result.Messages[0].Field != "replicas" {
		t.Errorf("expected one message for field replicas, got %+v", result.Messages)
	}
}

func TestTestGatekeeperScript_EmptyNameErrors(t *testing.T) {
	client := v1.CoreV1("http://unused", "token")
	if _, err := client.TestGatekeeperScript("ns", "app", "", "script", nil); err == nil {
		t.Error("expected an error for an empty resource name")
	}
}

func TestGetGatekeeperScriptHistory_ReturnsEntries(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			t.Errorf("expected GET, got %s", r.Method)
		}
		if r.URL.Path != "/api/v1/resource/ns/app/my-resource/gatekeeper/history" {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}

		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`[{"script":"required(rs.a);","updated_by":"a@sailor.dev","updated_at":"2025-01-01T00:00:00Z"}]`))
	}))
	defer server.Close()

	client := v1.CoreV1(server.URL, "token")
	history, err := client.GetGatekeeperScriptHistory("ns", "app", "my-resource")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(history) != 1 || history[0].UpdatedBy != "a@sailor.dev" {
		t.Errorf("unexpected history: %+v", history)
	}
}

func TestGetGatekeeperScriptHistory_EmptyHistory(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`[]`))
	}))
	defer server.Close()

	client := v1.CoreV1(server.URL, "token")
	history, err := client.GetGatekeeperScriptHistory("ns", "app", "my-resource")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(history) != 0 {
		t.Errorf("expected empty history, got %+v", history)
	}
}
