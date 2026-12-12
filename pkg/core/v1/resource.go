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
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
)

type DeploySetting struct {
	K8s bool `json:"k8s"`
	S3  bool `json:"s3"`
}

type ResourceSetting struct {
	Lang    string                   `json:"lang"`
	Signals map[string]SignalSetting `json:"signals"` // map of plug name and it's signal settings
}

type SignalSetting struct {
	ProjectCreate  bool `json:"project_create"`
	ResourceCreate bool `json:"resource_create"`
	DeployCreate   bool `json:"deploy_create"`
	Deploy         bool `json:"deploy"`
}

type SailorResource struct {
	// GatekeeperScript holds the Gatekeeper script (JavaScript source) used
	// to validate deployment data for this resource — the one barrier that
	// guards whatever is active for it.
	GatekeeperScript string `json:"gatekeeper_script"`
	// Encrypted marks this resource's deployment data as a flat
	// map[string]string, individually envelope-encrypted per value —
	// orthogonal to what the resource is named or what Lang it declares.
	// Set at creation and not meant to change afterward.
	Encrypted bool             `json:"encrypted"`
	Setting   *ResourceSetting `json:"setting"`
}

// UnmarshalJSON tolerates resources stored before this was a plain string
// keyed "gatekeeper_script" — it used to be a go-validator rule map keyed
// "schema" (e.g. {"schema": {"strict": false}}). Legacy values are discarded
// rather than migrated, per the clean-cut decision made when Gatekeeper
// replaced the old Schema format — a resource with no "gatekeeper_script"
// key at all (including one still holding the old "schema" key) just
// decodes to an empty string, same as it always has; decoding must not
// hard-fail just because an old record predates this field, or every
// handler that loads a pre-existing resource breaks.
func (r *SailorResource) UnmarshalJSON(data []byte) error {
	type alias SailorResource
	aux := struct {
		GatekeeperScript json.RawMessage `json:"gatekeeper_script"`
		*alias
	}{
		alias: (*alias)(r),
	}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}

	var script string
	if len(aux.GatekeeperScript) > 0 {
		if err := json.Unmarshal(aux.GatekeeperScript, &script); err != nil {
			script = "" // legacy object-shaped schema (or any other non-string value)
		}
	}
	r.GatekeeperScript = script
	return nil
}

type ResourceData struct {
	Version int    `json:"version"`
	Data    []byte `json:"data"`
	// Encrypted is read from the x-resource-encrypted response header on the
	// same GET - the server has no separate, less-permissioned endpoint for
	// this, since a client fetching content needs to know how to interpret
	// it with the same auth footprint as reading the content itself.
	Encrypted bool `json:"-"`
	// Decrypted is true when the server already decrypted an encrypted
	// resource server-side (x-resource-decrypted: true) and returned plaintext
	// JSON directly.
	Decrypted bool `json:"-"`
}

// CreateResource creates a resource inside sailor instance
func (c *CoreAPIClient) CreateResource(ns, app, token, name string, encrypted bool, setting ResourceSetting) error {
	if name == "" {
		return errors.New("resource must have a name")
	}
	url := fmt.Sprintf("%s/api/v1/resource/%s/%s/%s", c.BaseURL, ns, app, name)

	b, err := json.Marshal(&struct {
		Encrypted bool            `json:"encrypted"`
		Setting   ResourceSetting `json:"setting"`
	}{Encrypted: encrypted, Setting: setting})
	if err != nil {
		return err
	}

	// Create the PUT request
	req, err := http.NewRequest("PUT", url, bytes.NewBuffer(b))
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}

	// Set headers
	req.Header.Set("x-token", token)
	req.Header.Set("Content-Type", "application/json")

	// Make the request
	resp, err := c.Client.Do(req)
	if err != nil {
		return fmt.Errorf("failed to make request: %w", err)
	}
	defer resp.Body.Close()

	b, err = io.ReadAll(resp.Body)
	if err != nil {
		return err
	}

	if resp.StatusCode != 200 {
		return serverMessageToErr(b)
	}

	return nil
}

// IsResourceEncrypted reports whether a resource is encrypted, read from the
// x-resource-encrypted header on the resource content endpoint - available
// as soon as the resource is created (even before it's ever deployed), and
// with the same authorization footprint as reading the resource's content,
// unlike GetResourceSetting which needs the separate view_setting
// permission. Useful for a client deciding how to shape a deployment
// request before it has any existing content to read.
func (c *CoreAPIClient) IsResourceEncrypted(ns, app, name string) (bool, error) {
	if name == "" {
		return false, errors.New("resource must have a name")
	}
	url := fmt.Sprintf("%s/api/v1/resource/%s/%s/%s", c.BaseURL, ns, app, name)

	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return false, fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Set("x-token", c.Token)

	resp, err := c.Client.Do(req)
	if err != nil {
		return false, fmt.Errorf("failed to make request: %w", err)
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)

	return resp.Header.Get("x-resource-encrypted") == "true", nil
}

// GetResource gets a resource inside sailor instance
func (c *CoreAPIClient) GetResource(ns, app, name string) (*ResourceData, error) {
	if name == "" {
		return nil, errors.New("resource must have a name")
	}
	url := fmt.Sprintf("%s/api/v1/resource/%s/%s/%s", c.BaseURL, ns, app, name)

	// Create the PUT request
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	// Set headers
	req.Header.Set("x-token", c.Token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Sailor-Decrypt", "server")

	// Make the request
	resp, err := c.Client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to make request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusOK && resp.Header.Get("x-resource-version") == "" {
		return nil, errors.New("resource version not found in response header")
	}

	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	if resp.StatusCode != 200 {
		return nil, serverMessageToErr(b)
	}

	version, err := strconv.Atoi(resp.Header.Get("x-resource-version"))
	if err != nil {
		return nil, err
	}

	return &ResourceData{
		Version:   version,
		Data:      b,
		Encrypted: resp.Header.Get("x-resource-encrypted") == "true",
		Decrypted: resp.Header.Get("x-resource-decrypted") == "true",
	}, nil
}

// GetResourceList lists the names of every resource created inside a project.
func (c *CoreAPIClient) GetResourceList(ns, app, token string) ([]string, error) {
	url := fmt.Sprintf("%s/api/v1/project/%s_%s/resources", c.BaseURL, ns, app)

	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	req.Header.Set("x-token", token)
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

	var resources []string
	if err := json.Unmarshal(b, &resources); err != nil {
		return nil, err
	}

	return resources, nil
}
