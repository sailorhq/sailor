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
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/Masterminds/semver/v3"
	"github.com/spf13/cobra"
)

// FetchServerVersion fetches the running server's build version from the
// same unauthenticated endpoint `env load --host` already uses. Returns an
// empty string (no error) for an older server that doesn't send a version
// field at all.
func FetchServerVersion(host string) (string, error) {
	if host == "" {
		return "", errors.New("no host configured")
	}

	url := fmt.Sprintf("%s/api/v1/setting/manifest", strings.TrimRight(host, "/"))
	resp, err := http.Get(url)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("unexpected status fetching server version: %d", resp.StatusCode)
	}

	var m struct {
		Version string `json:"version"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&m); err != nil {
		return "", err
	}

	return m.Version, nil
}

// CompareVersions reports whether the client/server version skew is
// breaking, and a human-readable message describing the mismatch (empty if
// the versions match or either side couldn't be parsed as semver - an empty
// or dev-build version on either side is treated as "nothing to check
// against", not an error).
//
// Pre-1.0 aware: semver treats 0.x.y as "anything may break", so when either
// version has major 0, a MINOR difference is the breaking signal (major is
// meaningless pre-1.0). Once both sides are >=1.0, only a MAJOR difference
// is breaking, matching ordinary semver compatibility rules.
func CompareVersions(clientVersion, serverVersion string) (breaking bool, message string) {
	if clientVersion == "" || serverVersion == "" {
		return false, ""
	}

	cv, err := semver.NewVersion(clientVersion)
	if err != nil {
		return false, ""
	}
	sv, err := semver.NewVersion(serverVersion)
	if err != nil {
		return false, ""
	}

	if cv.Equal(sv) {
		return false, ""
	}

	if cv.Major() == 0 || sv.Major() == 0 {
		breaking = cv.Major() != sv.Major() || cv.Minor() != sv.Minor()
	} else {
		breaking = cv.Major() != sv.Major()
	}

	if breaking {
		return true, fmt.Sprintf("sailor CLI v%s is incompatible with server v%s - install a matching CLI version before continuing.", clientVersion, serverVersion)
	}
	return false, fmt.Sprintf("sailor CLI v%s differs from server v%s - consider upgrading/downgrading to match.", clientVersion, serverVersion)
}

// VersionCommand is exempt from the automatic pre-flight gate (see main.go)
// so it always works, even during a breaking-mismatch lockout - it's the
// tool for seeing exactly what's mismatched.
func VersionCommand(cfg *CLIConfig, cliVersion string) *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Shows the CLI and server versions",
		RunE: func(cmd *cobra.Command, args []string) error {
			if cliVersion == "" {
				fmt.Println("cli: (dev build, no version embedded)")
			} else {
				fmt.Println("cli:", cliVersion)
			}

			serverVersion, err := FetchServerVersion(cfg.SailorHost)
			if err != nil {
				fmt.Printf("server: unreachable (%v)\n", err)
				return nil
			}
			if serverVersion == "" {
				fmt.Println("server: (unknown - running an older sailor build)")
				return nil
			}
			fmt.Println("server:", serverVersion)

			breaking, message := CompareVersions(cliVersion, serverVersion)
			switch {
			case message != "" && breaking:
				fmt.Println("⛔", message)
			case message != "":
				fmt.Println("⚠", message)
			case cliVersion != "":
				fmt.Println("versions match")
			}
			return nil
		},
	}
}
