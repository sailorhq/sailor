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
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"
)

// DeploymentCommand groups every operation on a resource's deployment
// history: creating a new version, listing history, and activating a
// specific version.
func DeploymentCommand(cfg *CLIConfig) *cobra.Command {
	var ns string
	var app string
	deploymentCmd := &cobra.Command{
		Use:   "deployment",
		Short: "Helps you manage a resource's deployments",
	}
	deploymentCmd.PersistentFlags().StringVarP(&ns, "namespace", "", cfg.Namespace, "namespace this resource belongs to")
	deploymentCmd.PersistentFlags().StringVarP(&app, "app", "", cfg.App, "app this resource belongs to")

	var file string
	var desc string
	var pinVersion string
	var localVersion int
	create := &cobra.Command{
		Use:   "create <resource-name>",
		Short: "Creates a new deployment for a resource",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if ns == "" || app == "" {
				return fmt.Errorf("namespace and app are required, set them with --namespace/--app or `sailor context use`")
			}
			if file == "" {
				return errors.New("--file is required")
			}

			resourceName := args[0]

			if desc == "" {
				reader := bufio.NewReader(os.Stdin)
				fmt.Print("description: ")
				line, _ := reader.ReadString('\n')
				desc = strings.TrimSpace(line)
			}
			if desc == "" {
				return errors.New("deployment description is required, pass --desc or enter one when prompted")
			}

			b, err := os.ReadFile(file)
			if err != nil {
				return err
			}

			// Whether this is encrypted secret_data or plain data is decided
			// by the resource itself, not by the shape of the file content -
			// a flat JSON object of strings is also valid, ordinary
			// (unencrypted) content.
			encrypted, err := cfg.SailorClient.IsResourceEncrypted(ns, app, resourceName)
			if err != nil {
				return err
			}

			var data string
			var secretData map[string]string
			if encrypted {
				if err := json.Unmarshal(b, &secretData); err != nil {
					return fmt.Errorf("resource %q is encrypted, so --file must contain a flat JSON object of string values: %w", resourceName, err)
				}
			} else {
				data = string(b)
			}

			version, err := cfg.SailorClient.CreateDeployment(ns, app, resourceName, desc, pinVersion, localVersion, data, secretData)
			if err != nil {
				return err
			}

			fmt.Printf("Deployment: %v created!\n", *version)
			if pinVersion != "" {
				fmt.Printf("> This deployment is pinned to release-tag: %s \n", pinVersion)
			}

			return nil
		},
	}
	create.Flags().StringVarP(&file, "file", "f", "", "resource data file")
	create.Flags().StringVarP(&desc, "desc", "m", "", "deployment description (prompted for if omitted)")
	create.Flags().IntVarP(&localVersion, "version", "v", 0, "current local version, for optimistic concurrency")
	create.Flags().StringVarP(&pinVersion, "pin", "", "", "pin this deployment with a release-tag")

	var listVersion string
	list := &cobra.Command{
		Use:   "list <resource-name>",
		Short: "Lists a resource's deployment history",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if ns == "" || app == "" {
				return fmt.Errorf("namespace and app are required, set them with --namespace/--app or `sailor context use`")
			}
			if listVersion == "" {
				listVersion = "all"
			}

			depResp, err := cfg.SailorClient.GetDeployment(ns, app, args[0], cfg.Token, listVersion)
			if err != nil {
				return err
			}

			if len(depResp.Deployments) == 0 {
				fmt.Println("no deployments for this resource!")
				return nil
			}

			fmt.Printf("\n\nDeployments:\n\n")
			for _, dep := range depResp.Deployments {
				fmt.Println("Version:", dep.Version)
				fmt.Println("Date:", dep.CreatedAt)
				fmt.Println("	", dep.Description)
			}

			return nil
		},
	}
	list.Flags().StringVarP(&listVersion, "version", "v", "", "list only this version")

	var activateVersion string
	activate := &cobra.Command{
		Use:   "activate <resource-name>",
		Short: "Activates a specific deployment version, making it live",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if ns == "" || app == "" {
				return fmt.Errorf("namespace and app are required, set them with --namespace/--app or `sailor context use`")
			}
			if activateVersion == "" {
				return errors.New("--version is required")
			}

			if err := cfg.SailorClient.Deploy(ns, app, args[0], cfg.Token, activateVersion); err != nil {
				return err
			}

			fmt.Printf("Activated: ver.%s\n", activateVersion)
			return nil
		},
	}
	activate.Flags().StringVarP(&activateVersion, "version", "v", "", "the version to activate")

	deploymentCmd.AddCommand(create)
	deploymentCmd.AddCommand(list)
	deploymentCmd.AddCommand(activate)
	return deploymentCmd
}
