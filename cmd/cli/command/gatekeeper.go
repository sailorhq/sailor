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
	"os"

	"github.com/spf13/cobra"
)

// GatekeeperCommand groups every operation on a resource's Gatekeeper
// script: reading it, saving it, dry-running it against sample data, and
// viewing its past versions.
func GatekeeperCommand(cfg *CLIConfig) *cobra.Command {
	var ns string
	var app string
	gatekeeperCmd := &cobra.Command{
		Use:   "gatekeeper",
		Short: "Helps you manage a resource's Gatekeeper script",
	}
	gatekeeperCmd.PersistentFlags().StringVarP(&ns, "namespace", "", cfg.Namespace, "namespace this resource belongs to")
	gatekeeperCmd.PersistentFlags().StringVarP(&app, "app", "", cfg.App, "app this resource belongs to")

	get := &cobra.Command{
		Use:   "get <resource-name>",
		Short: "Fetches the Gatekeeper script for a resource",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if ns == "" || app == "" {
				return fmt.Errorf("namespace and app are required, set them with --namespace/--app or `sailor context use`")
			}

			script, err := cfg.SailorClient.GetGatekeeperScript(ns, app, args[0])
			if err != nil {
				return err
			}

			fmt.Println(script)
			return nil
		},
	}

	var setFile string
	set := &cobra.Command{
		Use:   "set <resource-name>",
		Short: "Saves the Gatekeeper script for a resource",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if ns == "" || app == "" {
				return fmt.Errorf("namespace and app are required, set them with --namespace/--app or `sailor context use`")
			}
			if setFile == "" {
				return errors.New("--file is required")
			}

			b, err := os.ReadFile(setFile)
			if err != nil {
				return err
			}

			if err := cfg.SailorClient.UpdateGatekeeperScript(string(b), ns, app, args[0]); err != nil {
				return err
			}

			fmt.Println("gatekeeper script saved!")
			return nil
		},
	}
	set.Flags().StringVarP(&setFile, "file", "f", "", "the Gatekeeper script (JavaScript) file")

	var testFile string
	var testDataFile string
	test := &cobra.Command{
		Use:   "test <resource-name>",
		Short: "Dry-runs a Gatekeeper script against sample data",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if ns == "" || app == "" {
				return fmt.Errorf("namespace and app are required, set them with --namespace/--app or `sailor context use`")
			}
			if testFile == "" || testDataFile == "" {
				return errors.New("--file and --data are both required")
			}

			scriptBytes, err := os.ReadFile(testFile)
			if err != nil {
				return err
			}

			dataBytes, err := os.ReadFile(testDataFile)
			if err != nil {
				return err
			}

			var sampleData map[string]any
			if err := json.Unmarshal(dataBytes, &sampleData); err != nil {
				return fmt.Errorf("--data must be a JSON object: %w", err)
			}

			result, err := cfg.SailorClient.TestGatekeeperScript(ns, app, args[0], string(scriptBytes), sampleData)
			if err != nil {
				return err
			}

			if result.Error != "" {
				return fmt.Errorf("script error: %s", result.Error)
			}

			if result.Passed && len(result.Messages) == 0 {
				fmt.Println("passed - no messages")
				return nil
			}

			for _, m := range result.Messages {
				label := "error"
				if m.Severity == "warning" {
					label = "warning"
				}
				if m.Field != "" {
					fmt.Printf("[%s] %s: %s\n", label, m.Field, m.Message)
				} else {
					fmt.Printf("[%s] %s\n", label, m.Message)
				}
			}

			if !result.Passed {
				return errors.New("script did not pass")
			}
			fmt.Println("passed with warnings")
			return nil
		},
	}
	test.Flags().StringVarP(&testFile, "file", "f", "", "the Gatekeeper script (JavaScript) file to test")
	test.Flags().StringVarP(&testDataFile, "data", "d", "", "sample data (JSON object) file to test the script against")

	history := &cobra.Command{
		Use:   "history <resource-name>",
		Short: "Lists a resource's past Gatekeeper scripts, newest first",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if ns == "" || app == "" {
				return fmt.Errorf("namespace and app are required, set them with --namespace/--app or `sailor context use`")
			}

			entries, err := cfg.SailorClient.GetGatekeeperScriptHistory(ns, app, args[0])
			if err != nil {
				return err
			}

			if len(entries) == 0 {
				fmt.Println("no history - this script hasn't been overwritten yet")
				return nil
			}

			for _, e := range entries {
				fmt.Printf("--- %s by %s ---\n%s\n\n", e.UpdatedAt, e.UpdatedBy, e.Script)
			}
			return nil
		},
	}

	gatekeeperCmd.AddCommand(get)
	gatekeeperCmd.AddCommand(set)
	gatekeeperCmd.AddCommand(test)
	gatekeeperCmd.AddCommand(history)
	return gatekeeperCmd
}
