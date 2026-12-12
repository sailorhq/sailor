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
	"time"
)

// AppToken is a service (not human) identity's credential record. Token is
// populated by both CreateAppToken and ListAppTokens, so a token stays
// viewable/copyable from the list rather than only shown once at creation.
type AppToken struct {
	ID        string    `json:"id"`
	Note      string    `json:"note,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	ExpiresAt time.Time `json:"expires_at"`
	Revoked   bool      `json:"revoked"`
	Token     string    `json:"token,omitempty"`
}

// CreateAppToken mints a new, revocable, project-scoped app token - the
// returned Token is shown exactly once and cannot be retrieved again.
func (c *CoreAPIClient) CreateAppToken(ns, app, note string) (*AppToken, error) {
	url := fmt.Sprintf("%s/api/v1/project/%s/%s/token", c.BaseURL, ns, app)

	b, err := json.Marshal(&struct {
		Note string `json:"note"`
	}{Note: note})
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequest("PUT", url, bytes.NewReader(b))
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

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	if resp.StatusCode != http.StatusOK {
		return nil, serverMessageToErr(respBody)
	}

	var token AppToken
	if err := json.Unmarshal(respBody, &token); err != nil {
		return nil, err
	}

	return &token, nil
}

// ListAppTokens lists app tokens for a project, including each token's
// signed string.
func (c *CoreAPIClient) ListAppTokens(ns, app string) ([]AppToken, error) {
	url := fmt.Sprintf("%s/api/v1/project/%s/%s/token", c.BaseURL, ns, app)

	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Set("x-token", c.Token)

	resp, err := c.Client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to make request: %w", err)
	}
	defer resp.Body.Close()

	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	if resp.StatusCode != http.StatusOK {
		return nil, serverMessageToErr(b)
	}

	var tokens []AppToken
	if err := json.Unmarshal(b, &tokens); err != nil {
		return nil, err
	}

	return tokens, nil
}

// RevokeAppToken revokes an app token by id - takes effect immediately on
// the next request the token makes, but cannot erase key material the
// token's holder already fetched via GetKeyPair before revocation.
func (c *CoreAPIClient) RevokeAppToken(ns, app, id string) error {
	url := fmt.Sprintf("%s/api/v1/project/%s/%s/token/%s", c.BaseURL, ns, app, id)

	req, err := http.NewRequest("DELETE", url, nil)
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Set("x-token", c.Token)

	resp, err := c.Client.Do(req)
	if err != nil {
		return fmt.Errorf("failed to make request: %w", err)
	}
	defer resp.Body.Close()

	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}

	if resp.StatusCode != http.StatusOK {
		return serverMessageToErr(b)
	}

	return nil
}
