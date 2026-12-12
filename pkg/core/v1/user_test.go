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
	"net/http"
	"net/http/httptest"
	"testing"

	v1 "github.com/sailorhq/sailor/pkg/core/v1"
)

func TestGetUser_ReturnsRBACState(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			t.Errorf("expected GET, got %s", r.Method)
		}
		if r.URL.Path != "/api/v1/auth/user/dev@sailor.dev" {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}

		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"email":"dev@sailor.dev","username":"dev","permissions":["create_resource"],"roles":["user"],"allowed_apps":["app1"]}`))
	}))
	defer server.Close()

	client := v1.CoreV1(server.URL, "token")
	u, err := client.GetUser("dev@sailor.dev")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if u.Email != "dev@sailor.dev" || len(u.Permissions) != 1 || u.Permissions[0] != "create_resource" {
		t.Errorf("unexpected user: %+v", u)
	}
}

func TestGetUser_NotFound(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		w.Write([]byte(`{"message":"no such sailor user"}`))
	}))
	defer server.Close()

	client := v1.CoreV1(server.URL, "token")
	if _, err := client.GetUser("nobody@sailor.dev"); err == nil {
		t.Error("expected an error for a nonexistent user")
	}
}
