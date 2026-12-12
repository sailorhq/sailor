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
package v1

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
)

type CreateUserResponse struct {
	Note string `json:"note"`
	Pass string `json:"pass"`
}

// User is a sailor user's RBAC-relevant state - deliberately narrower than
// the server's internal DBUser (no password hash).
type User struct {
	Email       string   `json:"email"`
	Username    string   `json:"username"`
	Permissions []string `json:"permissions"`
	Roles       []string `json:"roles"`
	AllowedApps []string `json:"allowed_apps"`
}

func (c *CoreAPIClient) CreateUser(user string) (*CreateUserResponse, error) {
	// Construct the URL
	url := fmt.Sprintf("%s/api/v1/auth/user", c.BaseURL)

	b, err := json.Marshal(map[string]string{"email": user})
	if err != nil {
		return nil, err
	}

	// Create the PUT request
	req, err := http.NewRequest("PUT", url, bytes.NewBuffer(b))
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	// Set headers
	req.Header.Set("x-token", c.Token)
	req.Header.Set("Content-Type", "application/json")

	// Make the request
	resp, err := c.Client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to make request: %w", err)
	}
	defer resp.Body.Close()

	b, err = io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	if resp.StatusCode != 200 {
		return nil, serverMessageToErr(b)
	}

	var cur CreateUserResponse
	if err := json.Unmarshal(b, &cur); err != nil {
		return nil, err
	}

	return &cur, nil
}

// GetUser fetches a sailor user's current RBAC state (roles, permissions,
// allowed apps). Admin-only server-side.
func (c *CoreAPIClient) GetUser(user string) (*User, error) {
	url := fmt.Sprintf("%s/api/v1/auth/user/%s", c.BaseURL, user)

	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	req.Header.Set("x-token", c.Token)
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.Client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to make request: %w", err)
	}
	defer resp.Body.Close()

	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	if resp.StatusCode != 200 {
		return nil, serverMessageToErr(b)
	}

	var u User
	if err := json.Unmarshal(b, &u); err != nil {
		return nil, err
	}

	return &u, nil
}
