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
	"fmt"
	"os"

	v1 "github.com/sailorhq/sailor/pkg/core/v1"
	"github.com/sailorhq/sailor/pkg/vault"
	"github.com/spf13/cobra"
)

// ResourceCommand groups every operation scoped to a single named resource:
// creating it, reading its deployed content, listing a project's resources,
// and its per-resource setting.
func ResourceCommand(cfg *CLIConfig) *cobra.Command {
	var ns string
	var app string
	resourceCmd := &cobra.Command{
		Use:   "resource",
		Short: "Helps you manage sailor resources",
	}
	resourceCmd.PersistentFlags().StringVarP(&ns, "namespace", "", cfg.Namespace, "namespace this resource belongs to")
	resourceCmd.PersistentFlags().StringVarP(&app, "app", "", cfg.App, "app this resource belongs to")

	var lang string
	var encrypted bool
	create := &cobra.Command{
		Use:   "create <name>",
		Short: "Creates a new resource",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if ns == "" || app == "" {
				return fmt.Errorf("namespace and app are required, set them with --namespace/--app or `sailor context use`")
			}

			err := cfg.SailorClient.CreateResource(ns, app, cfg.Token, args[0], encrypted, v1.ResourceSetting{
				Lang: lang,
			})
			if err != nil {
				return err
			}

			fmt.Println("resource created!")
			return nil
		},
	}
	create.Flags().StringVarP(&lang, "lang", "l", "json", "language of this resource's content")
	create.Flags().BoolVarP(&encrypted, "encrypted", "e", false, "mark this resource's deployment data as encrypted (per-field envelope encryption)")

	var output string
	get := &cobra.Command{
		Use:   "get <name>",
		Short: "Fetches a resource's deployed content",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if ns == "" || app == "" {
				return fmt.Errorf("namespace and app are required, set them with --namespace/--app or `sailor context use`")
			}

			return getResource(cfg, ns, app, args[0], output)
		},
	}
	get.Flags().StringVarP(&output, "output", "o", "", "write the resource content to a file instead of stdout")

	list := &cobra.Command{
		Use:   "list",
		Short: "Lists every resource created in the current project",
		RunE: func(cmd *cobra.Command, args []string) error {
			if ns == "" || app == "" {
				return fmt.Errorf("namespace and app are required, set them with --namespace/--app or `sailor context use`")
			}

			resources, err := cfg.SailorClient.GetResourceList(ns, app, cfg.Token)
			if err != nil {
				return err
			}

			for _, r := range resources {
				fmt.Println(r)
			}
			return nil
		},
	}

	settingCmd := &cobra.Command{
		Use:   "setting",
		Short: "Helps you manage a resource's setting",
	}

	settingGet := &cobra.Command{
		Use:   "get <name>",
		Short: "Fetches a resource's setting",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if ns == "" || app == "" {
				return fmt.Errorf("namespace and app are required, set them with --namespace/--app or `sailor context use`")
			}

			rs, err := cfg.SailorClient.GetResourceSetting(ns, app, args[0], cfg.Token)
			if err != nil {
				return err
			}

			b, err := json.MarshalIndent(&rs, "", "    ")
			if err != nil {
				return err
			}
			fmt.Println(string(b))
			return nil
		},
	}

	var settingLang string
	var settingFile string
	settingSet := &cobra.Command{
		Use:   "set <name>",
		Short: "Updates a resource's setting",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if ns == "" || app == "" {
				return fmt.Errorf("namespace and app are required, set them with --namespace/--app or `sailor context use`")
			}
			if settingLang == "" && settingFile == "" {
				return fmt.Errorf("either --lang or --file is required")
			}

			var rs v1.ResourceSetting
			if settingFile != "" {
				b, err := os.ReadFile(settingFile)
				if err != nil {
					return err
				}
				if err := json.Unmarshal(b, &rs); err != nil {
					return err
				}
			} else {
				rs = v1.ResourceSetting{Lang: settingLang}
			}

			if err := cfg.SailorClient.UpdateResourceSetting(rs, ns, app, args[0], cfg.Token); err != nil {
				return err
			}

			fmt.Println("resource setting updated!")
			return nil
		},
	}
	settingSet.Flags().StringVarP(&settingLang, "lang", "l", "", "set this resource's language")
	settingSet.Flags().StringVarP(&settingFile, "file", "f", "", "update the full setting (including signals) from a JSON file")

	settingCmd.AddCommand(settingGet)
	settingCmd.AddCommand(settingSet)

	resourceCmd.AddCommand(create)
	resourceCmd.AddCommand(get)
	resourceCmd.AddCommand(list)
	resourceCmd.AddCommand(settingCmd)
	return resourceCmd
}

// getResource fetches a resource's deployed content. Ideal v1 servers decrypt
// encrypted resources server-side (x-resource-decrypted: true); for legacy
// servers that return encrypted envelopes without x-resource-decrypted, it
// falls back to client-side decryption via GetKeyPair.
func getResource(cfg *CLIConfig, ns, app, resourceName, output string) error {
	resData, err := cfg.SailorClient.GetResource(ns, app, resourceName)
	if err != nil {
		return err
	}

	if resData.Encrypted && !resData.Decrypted {
		var encSecrets map[string]vault.SecretRecord
		if err := json.Unmarshal(resData.Data, &encSecrets); err != nil {
			return err
		}

		kp, err := cfg.SailorClient.GetKeyPair(ns, app)
		if err != nil {
			return err
		}

		kek, err := vault.DeriveKEK(kp.SecretKey, []byte(kp.AccessKey))
		if err != nil {
			return err
		}

		var secrets = make(map[string]string, len(encSecrets))
		for k, ev := range encSecrets {
			dek, err := vault.DecryptDEK(ev.EncryptedDEK, kek)
			if err != nil {
				return err
			}
			v, err := vault.DecryptWithDEK(ev.EncryptedSecret, dek)
			if err != nil {
				return err
			}

			secrets[k] = v
		}

		resData.Data, err = json.Marshal(&secrets)
		if err != nil {
			return err
		}
	}

	if output != "" {
		if err := os.WriteFile(output, resData.Data, 0600); err != nil {
			return err
		}
		if err := os.Chmod(output, 0600); err != nil {
			return err
		}
		fmt.Println("resource written to:", output)
		return nil
	}

	fmt.Println(string(resData.Data))
	return nil
}
