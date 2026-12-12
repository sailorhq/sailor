package v1

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// GatekeeperMessage is one entry from a Gatekeeper script's results - either
// a blocking rule failure ("error") or a non-blocking one ("warning").
type GatekeeperMessage struct {
	Severity string `json:"severity"`
	Message  string `json:"message"`
	Field    string `json:"field,omitempty"`
}

// GatekeeperTestResult is the outcome of dry-running a Gatekeeper script
// against sample data, without touching any stored resource.
type GatekeeperTestResult struct {
	Passed   bool                `json:"passed"`
	Messages []GatekeeperMessage `json:"messages,omitempty"`
	Error    string              `json:"error,omitempty"`
}

// GatekeeperScriptHistoryEntry is a Gatekeeper script that was previously
// saved on a resource, before being overwritten by a newer one.
type GatekeeperScriptHistoryEntry struct {
	Script    string `json:"script"`
	UpdatedBy string `json:"updated_by"`
	UpdatedAt string `json:"updated_at"`
}

// GetGatekeeperScript returns the Gatekeeper script (JavaScript source)
// configured for a resource, or an empty string if none is set.
func (c *CoreAPIClient) GetGatekeeperScript(ns, app, name string) (string, error) {
	if name == "" {
		return "", errors.New("resource must have a name")
	}
	url := fmt.Sprintf("%s/api/v1/resource/%s/%s/%s/gatekeeper", c.BaseURL, ns, app, name)

	// Create the PUT request
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return "", fmt.Errorf("failed to create request: %w", err)
	}

	// Set headers
	req.Header.Set("x-token", c.Token)
	req.Header.Set("Content-Type", "application/json")

	// Make the request
	resp, err := c.Client.Do(req)
	if err != nil {
		return "", fmt.Errorf("failed to make request: %w", err)
	}
	defer resp.Body.Close()

	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}

	if resp.StatusCode == http.StatusNotFound {
		return "", nil
	}

	if resp.StatusCode != 200 {
		return "", serverMessageToErr(b)
	}

	return string(b), nil
}

// UpdateGatekeeperScript sets the Gatekeeper script (JavaScript source) used
// to validate deployment data for a resource.
func (c *CoreAPIClient) UpdateGatekeeperScript(script string, ns, app, name string) error {
	if name == "" {
		return errors.New("resource must have a name")
	}
	url := fmt.Sprintf("%s/api/v1/resource/%s/%s/%s/gatekeeper", c.BaseURL, ns, app, name)

	// Create the PUT request
	req, err := http.NewRequest("POST", url, strings.NewReader(script))
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}

	// Set headers
	req.Header.Set("x-token", c.Token)
	req.Header.Set("Content-Type", "text/plain")

	// Make the request
	resp, err := c.Client.Do(req)
	if err != nil {
		return fmt.Errorf("failed to make request: %w", err)
	}
	defer resp.Body.Close()

	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}

	if resp.StatusCode != 200 {
		return serverMessageToErr(b)
	}

	return nil
}

// TestGatekeeperScript dry-runs a script against sample data without saving
// it or touching any stored resource - useful for trying out a script while
// editing it. Always returns a result (Passed/Messages/Error) rather than an
// error for the script's own outcome; err is only for transport/request
// failures.
func (c *CoreAPIClient) TestGatekeeperScript(ns, app, name, script string, sampleData map[string]any) (*GatekeeperTestResult, error) {
	if name == "" {
		return nil, errors.New("resource must have a name")
	}
	url := fmt.Sprintf("%s/api/v1/resource/%s/%s/%s/gatekeeper/test", c.BaseURL, ns, app, name)

	body, err := json.Marshal(&struct {
		Script     string         `json:"script"`
		SampleData map[string]any `json:"sample_data"`
	}{Script: script, SampleData: sampleData})
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequest("POST", url, bytes.NewReader(body))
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

	var result GatekeeperTestResult
	if err := json.Unmarshal(b, &result); err != nil {
		return nil, err
	}

	return &result, nil
}

// GetGatekeeperScriptHistory lists a resource's past Gatekeeper scripts,
// newest first. A resource with no history returns an empty slice.
func (c *CoreAPIClient) GetGatekeeperScriptHistory(ns, app, name string) ([]GatekeeperScriptHistoryEntry, error) {
	if name == "" {
		return nil, errors.New("resource must have a name")
	}
	url := fmt.Sprintf("%s/api/v1/resource/%s/%s/%s/gatekeeper/history", c.BaseURL, ns, app, name)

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

	var history []GatekeeperScriptHistoryEntry
	if err := json.Unmarshal(b, &history); err != nil {
		return nil, err
	}

	return history, nil
}
