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

	"github.com/spf13/cobra"
)

// adminAppTokenCommand manages app tokens - revocable, project-scoped,
// 1-year-valid credentials for services (as opposed to human users), the
// primary replacement for the old shared instance-wide AccessKey/SecretKey
// pair embedded in a sailor:// URI.
func adminAppTokenCommand(cfg *CLIConfig) *cobra.Command {
	appTokenCmd := &cobra.Command{
		Use:   "app-token",
		Short: "Helps you manage app tokens for services",
	}

	var note string
	create := &cobra.Command{
		Use:   "create <namespace> <app>",
		Short: "Creates a new app token - the token is shown once and cannot be retrieved again",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			token, err := cfg.SailorClient.CreateAppToken(args[0], args[1], note)
			if err != nil {
				return err
			}

			fmt.Println("app token created - save this now, it cannot be shown again:")
			fmt.Println(token.Token)
			fmt.Println("id:", token.ID)
			fmt.Println("expires:", token.ExpiresAt.Format("2006-01-02 15:04 MST"))
			return nil
		},
	}
	create.Flags().StringVarP(&note, "note", "", "", "an optional human-readable label for this token")

	list := &cobra.Command{
		Use:   "list <namespace> <app>",
		Short: "Lists app tokens for a project (never the token strings themselves)",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			tokens, err := cfg.SailorClient.ListAppTokens(args[0], args[1])
			if err != nil {
				return err
			}

			b, err := json.MarshalIndent(tokens, "", "    ")
			if err != nil {
				return err
			}
			fmt.Println(string(b))
			return nil
		},
	}

	revoke := &cobra.Command{
		Use:   "revoke <namespace> <app> <id>",
		Short: "Revokes an app token immediately",
		Args:  cobra.ExactArgs(3),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := cfg.SailorClient.RevokeAppToken(args[0], args[1], args[2]); err != nil {
				return err
			}

			fmt.Println("app token revoked!")
			return nil
		},
	}

	appTokenCmd.AddCommand(create)
	appTokenCmd.AddCommand(list)
	appTokenCmd.AddCommand(revoke)
	return appTokenCmd
}
