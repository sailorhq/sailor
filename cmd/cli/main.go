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
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/mitchellh/go-homedir"
	"github.com/sailorhq/sailor/cmd/cli/command"
	v1 "github.com/sailorhq/sailor/pkg/core/v1"
	"github.com/spf13/cobra"
)

var Version string

func main() {
	var env string
	var version bool
	var rootCmd = &cobra.Command{
		Use:   "sailor",
		Short: "Sailor is a resource management and delivery system for cloud-native apps",
		RunE: func(cmd *cobra.Command, args []string) error {
			if version {
				fmt.Println(Version)
				return nil
			}
			return nil
		},
	}

	cfg, err := loadConfig(env)
	if err != nil {
		panic(err.Error())
	}

	rootCmd.PersistentFlags().StringVarP(&env, "env", "", "", "Helps set explicit environment")
	rootCmd.PersistentFlags().BoolVarP(&version, "version", "", false, "Your Sailor CLI version")

	fmt.Println("🐧 working on: ", cfg.Env)

	rootCmd.AddCommand(command.LoginCommand(cfg))
	rootCmd.AddCommand(command.EnvCommand(cfg))
	rootCmd.AddCommand(command.ContextCommand(cfg))
	rootCmd.AddCommand(command.ResourceCommand(cfg))
	rootCmd.AddCommand(command.DeploymentCommand(cfg))
	rootCmd.AddCommand(command.GatekeeperCommand(cfg))
	rootCmd.AddCommand(command.AdminCommand(cfg))
	rootCmd.AddCommand(command.VersionCommand(cfg, Version))

	checkServerVersion(rootCmd, cfg)

	// cobra already prints "Error: <message>" plus usage for any command
	// that returns a non-nil error - just exit non-zero, don't panic (a
	// stack trace on a mundane validation failure, like a missing flag, is
	// exactly the confusing/unscriptable behavior this CLI overhaul fixed).
	if err := rootCmd.Execute(); err != nil {
		os.Exit(1)
	}
}

// exemptFromVersionCheck are top-level commands that always run regardless
// of a version mismatch - login/env/context are the tools needed to actually
// fix a mismatch (switch environment, refresh the manifest, re-auth), and
// version is how you see what's mismatched in the first place. Blocking any
// of these would be a lockout with no escape hatch.
var exemptFromVersionCheck = map[string]bool{
	"login":   true,
	"env":     true,
	"context": true,
	"version": true,
	"help":    true,
}

// checkServerVersion runs a pre-flight, unauthenticated version check before
// the real command's request is sent - this has to happen BEFORE dispatch,
// not via a response header on the real request, because by the time a
// response is visible any mutation it performed has already happened
// server-side. A network failure here is not fatal: the check is skipped
// and the real command proceeds to fail or succeed on its own merits, same
// as if this check didn't exist.
func checkServerVersion(rootCmd *cobra.Command, cfg *command.CLIConfig) {
	if cfg.SailorHost == "" {
		return
	}

	cmd, _, err := rootCmd.Find(os.Args[1:])
	if err != nil || cmd == rootCmd {
		return
	}

	top := cmd
	for top.Parent() != nil && top.Parent() != rootCmd {
		top = top.Parent()
	}
	if exemptFromVersionCheck[top.Name()] {
		return
	}

	serverVersion, err := command.FetchServerVersion(cfg.SailorHost)
	if err != nil || serverVersion == "" {
		return
	}

	breaking, message := command.CompareVersions(Version, serverVersion)
	if message == "" {
		return
	}

	fmt.Fprintln(os.Stderr, message)
	if breaking {
		os.Exit(1)
	}
}

func loadConfig(overrideEnv string) (*command.CLIConfig, error) {
	home, err := homedir.Dir()
	if err != nil {
		return nil, err
	}

	sailorRoot := filepath.Join(home, ".sailor")
	if f, _ := os.Stat(sailorRoot); f == nil {
		if err := os.Mkdir(sailorRoot, 0700); err != nil {
			return nil, errors.New("error while loading sailor workspace")
		}
	} else {
		_ = os.Chmod(sailorRoot, 0700)
	}

	var config command.CLIConfig
	config.SailorRoot = sailorRoot

	sailorConfig := filepath.Join(sailorRoot, "config")
	if f, _ := os.Stat(sailorConfig); f != nil {

		b, err := os.ReadFile(sailorConfig)
		if err != nil {
			return nil, err
		}

		if err := json.Unmarshal(b, &config); err != nil {
			return nil, err
		}

		if config.Env != "" {
			for _, envConfig := range config.Manifest.Envs {
				if strings.EqualFold(envConfig.Name, config.Env) {
					config.SailorHost = envConfig.Host
				}
			}
		}
	} else {
		fmt.Println("manifest not loaded, do [ sailor env load --file <path> ] or [ sailor env load --host <url> ]")
		fmt.Println("using default environment: local")
		config.SailorHost = "http://localhost:7766"
		config.Env = "local"
	}

	// this means that user has overriden the env with flag
	if overrideEnv != "" {
		config.Env = overrideEnv
		for _, envConfig := range config.Manifest.Envs {
			if strings.EqualFold(envConfig.Name, config.Env) {
				config.SailorHost = envConfig.Host
			}
		}
	}

	if config.Manifest.Envs == nil {
		fmt.Println("manifest not loaded, do [ sailor env load --file <path> ] or [ sailor env load --host <url> ]")
		fmt.Println("using default environment: local")
		config.SailorHost = "http://localhost:7766"
		config.Env = "local"
	}

	if config.Tokens == nil {
		config.Tokens = make(map[string]string)
	}
	if config.TokenExpiry == nil {
		config.TokenExpiry = make(map[string]string)
	}
	config.Token = config.Tokens[config.Env]

	if config.SailorHost != "" {
		config.SailorClient = v1.CoreV1(config.SailorHost, config.Token)
	}

	if config.Namespace != "" && config.App != "" {
		fmt.Println("🐧 context: ", config.Namespace+"/"+config.App)
	}

	return &config, nil
}
