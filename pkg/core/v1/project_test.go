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
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	v1 "github.com/sailorhq/sailor/pkg/core/v1"
)

// TODO :: plugin fasthttp server for testing
func TestCreateProject(t *testing.T) {
	tests := []struct {
		name               string
		namespace          string
		app                string
		token              string
		serverResponse     func(w http.ResponseWriter, r *http.Request)
		expectError        bool
		expectedStatus     int
		expectedSailorURI  string
	}{
		{
			name:      "successful request returns key and sailor_uri",
			namespace: "sailor",
			app:       "backend-core",
			token:     "valid-token-123",
			serverResponse: func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "PUT" {
					t.Errorf("Expected PUT method, got %s", r.Method)
				}

				expectedPath := "/api/v1/project/sailor/backend-core"
				if r.URL.Path != expectedPath {
					t.Errorf("Expected path %s, got %s", expectedPath, r.URL.Path)
				}

				if r.Header.Get("x-token") != "valid-token-123" {
					t.Errorf("Expected x-token header to be 'valid-token-123', got '%s'", r.Header.Get("x-token"))
				}

				if r.Header.Get("Content-Type") != "application/json" {
					t.Errorf("Expected Content-Type header to be 'application/json', got '%s'", r.Header.Get("Content-Type"))
				}

				w.WriteHeader(http.StatusOK)
				w.Write([]byte(`{"key":"sailor_backend-core","sailor_uri":"sailor://ak:sk@localhost/sailor/backend-core"}`))
			},
			expectError:       false,
			expectedStatus:    http.StatusOK,
			expectedSailorURI: "sailor://ak:sk@localhost/sailor/backend-core",
		},
		{
			name:      "server error returns error",
			namespace: "sailor",
			app:       "backend-core",
			token:     "valid-token-123",
			serverResponse: func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusInternalServerError)
				w.Write([]byte(`{"message": "internal server error"}`))
			},
			expectError:    true,
			expectedStatus: http.StatusInternalServerError,
		},
		{
			name:      "different namespace and app",
			namespace: "test-ns",
			app:       "test-app",
			token:     "test-token",
			serverResponse: func(w http.ResponseWriter, r *http.Request) {
				expectedPath := "/api/v1/project/test-ns/test-app"
				if r.URL.Path != expectedPath {
					t.Errorf("Expected path %s, got %s", expectedPath, r.URL.Path)
				}

				w.WriteHeader(http.StatusOK)
				w.Write([]byte(`{"key":"test-ns_test-app","sailor_uri":"sailor://ak:sk@localhost/test-ns/test-app"}`))
			},
			expectError:       false,
			expectedStatus:    http.StatusOK,
			expectedSailorURI: "sailor://ak:sk@localhost/test-ns/test-app",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create test server
			server := httptest.NewServer(http.HandlerFunc(tt.serverResponse))
			defer server.Close()

			// Create client with test server URL
			client := v1.CoreV1(server.URL, tt.token)

			// Make the request
			resp, err := client.CreateProject(tt.namespace, tt.app)

			// Check error expectation
			if tt.expectError && err == nil {
				t.Errorf("Expected error but got none")
			}
			if !tt.expectError && err != nil {
				t.Errorf("Expected no error but got: %v", err)
			}

			if resp != nil {
				expectedKey := fmt.Sprintf("%s_%s", tt.namespace, tt.app)
				if resp.Key != expectedKey {
					t.Errorf("expected key %q, got %q", expectedKey, resp.Key)
				}
				if tt.expectedSailorURI != "" && resp.SailorURI != tt.expectedSailorURI {
					t.Errorf("expected sailor_uri %q, got %q", tt.expectedSailorURI, resp.SailorURI)
				}
			}
		})
	}
}
