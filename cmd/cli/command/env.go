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
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	v1 "github.com/sailorhq/sailor/pkg/core/v1"
	"github.com/spf13/cobra"
)

// EnvCommand manages which Sailor instance/environment the CLI talks to -
// separate from `sailor context`, which manages which project (namespace +
// app) on that instance you're working with.
func EnvCommand(cfg *CLIConfig) *cobra.Command {
	envCmd := &cobra.Command{
		Use:   "env",
		Short: "Helps you manage which Sailor environment you're talking to",
	}

	use := &cobra.Command{
		Use:   "use <name>",
		Short: "Switches the active environment",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			env := args[0]
			for _, envConfig := range cfg.Manifest.Envs {
				if strings.EqualFold(env, envConfig.Name) {
					if err := updateEnv(envConfig.Name, cfg.SailorRoot); err != nil {
						return err
					}
					fmt.Printf("switched to %s\n", envConfig.Name)
					if cfg.Tokens[envConfig.Name] == "" {
						fmt.Printf("no saved token for %s, run `sailor login`\n", envConfig.Name)
					}
					return nil
				}
			}

			return fmt.Errorf("no environment named: %s", env)
		},
	}

	var host string
	var file string
	load := &cobra.Command{
		Use:   "load",
		Short: "Loads (or refreshes) the environment manifest",
		RunE: func(cmd *cobra.Command, args []string) error {
			if host == "" && file == "" {
				return errors.New("either --host or --file is required")
			}
			if host != "" && file != "" {
				return errors.New("--host and --file are mutually exclusive")
			}

			var manifest v1.SailorManifest
			if host != "" {
				manifestURL := fmt.Sprintf("%s/api/v1/setting/manifest", strings.TrimRight(host, "/"))
				resp, err := http.Get(manifestURL)
				if err != nil {
					return err
				}
				defer resp.Body.Close()

				if resp.StatusCode != 200 {
					return fmt.Errorf("error while fetching manifest, status: %d", resp.StatusCode)
				}

				b, err := io.ReadAll(resp.Body)
				if err != nil {
					return err
				}
				if err := json.Unmarshal(b, &manifest); err != nil {
					return err
				}
			} else {
				b, err := os.ReadFile(file)
				if err != nil {
					return err
				}
				if err := json.Unmarshal(b, &manifest); err != nil {
					return err
				}
			}

			if err := updateManifest(&manifest, cfg.SailorRoot); err != nil {
				return err
			}
			fmt.Println("sailor manifest loaded!")
			return nil
		},
	}
	load.Flags().StringVarP(&host, "host", "", "", "load the manifest from a running sailor instance")
	load.Flags().StringVarP(&file, "file", "f", "", "load the manifest from a local file")

	show := &cobra.Command{
		Use:   "show",
		Short: "Shows the current environment",
		RunE: func(cmd *cobra.Command, args []string) error {
			if cfg.Env == "" {
				return errors.New("no environment set, run `sailor env use <name>`")
			}
			fmt.Printf("env: %s\nhost: %s\n", cfg.Env, cfg.SailorHost)
			if len(cfg.Manifest.Envs) > 0 {
				fmt.Println("available environments:")
				for _, e := range cfg.Manifest.Envs {
					status := ""
					if tok := cfg.Tokens[e.Name]; tok != "" {
						status = " (logged in"
						if expStr := cfg.TokenExpiry[e.Name]; expStr != "" {
							if exp, err := time.Parse(time.RFC3339, expStr); err == nil {
								status += ", " + formatExpiry(exp)
							}
						} else if exp, ok := tokenExpiry(tok); ok {
							status += ", " + formatExpiry(exp)
						}
						status += ")"
					}
					fmt.Printf("  - %s (%s)%s\n", e.Name, e.Host, status)
				}
			}
			return nil
		},
	}

	envCmd.AddCommand(use)
	envCmd.AddCommand(load)
	envCmd.AddCommand(show)
	return envCmd
}

// tokenExpiry reads the "exp" claim straight out of a JWT's payload segment,
// without verifying its signature - fine here, since this only ever reads a
// token this CLI itself already stored locally, purely for display.
func tokenExpiry(token string) (time.Time, bool) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return time.Time{}, false
	}

	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return time.Time{}, false
	}

	var claims struct {
		Exp int64 `json:"exp"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil || claims.Exp == 0 {
		return time.Time{}, false
	}

	return time.Unix(claims.Exp, 0), true
}

// formatExpiry renders a token's expiry both as an absolute timestamp and
// relative to now, so `sailor env show` reads naturally at a glance.
func formatExpiry(exp time.Time) string {
	until := time.Until(exp)
	if until < 0 {
		return fmt.Sprintf("expired %s", exp.Format("2006-01-02 15:04 MST"))
	}

	switch {
	case until >= 24*time.Hour:
		return fmt.Sprintf("expires %s (in %dd)", exp.Format("2006-01-02 15:04 MST"), int(until.Hours()/24))
	case until >= time.Hour:
		return fmt.Sprintf("expires %s (in %dh)", exp.Format("2006-01-02 15:04 MST"), int(until.Hours()))
	default:
		return fmt.Sprintf("expires %s (in %dm)", exp.Format("2006-01-02 15:04 MST"), int(until.Minutes()))
	}
}

func updateManifest(manifest *v1.SailorManifest, basePath string) error {
	readCfg, _ := GetConfig(basePath)
	if readCfg == nil {
		return UpdateConfig(&CLIConfig{
			Manifest: *manifest,
		}, basePath)
	}

	readCfg.Manifest = *manifest
	return UpdateConfig(readCfg, basePath)
}

func updateToken(env, token, expiresAt, basePath string) error {
	readCfg, _ := GetConfig(basePath)
	if readCfg == nil {
		readCfg = &CLIConfig{}
	}
	if readCfg.Tokens == nil {
		readCfg.Tokens = make(map[string]string)
	}
	if readCfg.TokenExpiry == nil {
		readCfg.TokenExpiry = make(map[string]string)
	}
	readCfg.Tokens[env] = token
	if expiresAt != "" {
		readCfg.TokenExpiry[env] = expiresAt
	} else {
		delete(readCfg.TokenExpiry, env)
	}
	return UpdateConfig(readCfg, basePath)
}

func updateEnv(env string, basePath string) error {
	readCfg, _ := GetConfig(basePath)
	if readCfg == nil {
		return UpdateConfig(&CLIConfig{
			Env: env,
		}, basePath)
	}

	readCfg.Env = env
	return UpdateConfig(readCfg, basePath)
}

func GetConfig(basePath string) (*CLIConfig, error) {
	configPath := filepath.Join(basePath, "config")
	b, err := os.ReadFile(configPath)
	if err != nil {
		return nil, err
	}

	var cliConfig CLIConfig
	if err := json.Unmarshal(b, &cliConfig); err != nil {
		return nil, err
	}

	return &cliConfig, nil
}

// UpdateConfig atomically writes ~/.sailor/config with owner-only 0600
// permissions, tightening any legacy 0755 config file in place.
func UpdateConfig(config *CLIConfig, basePath string) error {
	if err := os.MkdirAll(basePath, 0700); err != nil {
		return err
	}
	_ = os.Chmod(basePath, 0700)

	b, err := json.Marshal(&config)
	if err != nil {
		return err
	}

	tmp, err := os.CreateTemp(basePath, ".config-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(0600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(b); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}

	configPath := filepath.Join(basePath, "config")
	if err := os.Rename(tmpPath, configPath); err != nil {
		return err
	}
	cleanup = false
	return os.Chmod(configPath, 0600)
}
