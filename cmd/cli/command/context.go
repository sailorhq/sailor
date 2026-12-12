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
	"fmt"

	"github.com/spf13/cobra"
)

// ContextCommand manages the current project (namespace + app) that every
// resource-scoped command defaults its --namespace/--app flags to, stored in
// ~/.sailor/config alongside env/host/token - a global default, not a
// per-repo file.
func ContextCommand(cfg *CLIConfig) *cobra.Command {
	contextCmd := &cobra.Command{
		Use:   "context",
		Short: "Helps you manage the current namespace/app context",
	}

	use := &cobra.Command{
		Use:   "use <namespace> <app>",
		Short: "Sets the current namespace and app context",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			readCfg, _ := GetConfig(cfg.SailorRoot)
			if readCfg == nil {
				readCfg = &CLIConfig{}
			}
			readCfg.Namespace = args[0]
			readCfg.App = args[1]
			if err := UpdateConfig(readCfg, cfg.SailorRoot); err != nil {
				return err
			}

			fmt.Printf("context set to %s/%s\n", args[0], args[1])
			return nil
		},
	}

	show := &cobra.Command{
		Use:   "show",
		Short: "Shows the current namespace/app context",
		RunE: func(cmd *cobra.Command, args []string) error {
			if cfg.Namespace == "" && cfg.App == "" {
				return fmt.Errorf("no context set, run `sailor context use <namespace> <app>`")
			}
			fmt.Printf("namespace: %s\napp: %s\n", cfg.Namespace, cfg.App)
			return nil
		},
	}

	contextCmd.AddCommand(use)
	contextCmd.AddCommand(show)
	return contextCmd
}
