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
	"strings"

	v1 "github.com/sailorhq/sailor/pkg/core/v1"
	"github.com/spf13/cobra"
)

// AdminCommand groups every sailor-instance-wide (as opposed to
// per-resource) operation: sailor-wide settings, project/user provisioning,
// RBAC, and audit log access.
func AdminCommand(cfg *CLIConfig) *cobra.Command {
	adminCmd := &cobra.Command{
		Use:   "admin",
		Short: "Helps you manage sailor instance-wide administration",
	}

	adminCmd.AddCommand(adminSettingCommand(cfg))
	adminCmd.AddCommand(adminProjectCommand(cfg))
	adminCmd.AddCommand(adminUserCommand(cfg))
	adminCmd.AddCommand(adminRBACCommand(cfg))
	adminCmd.AddCommand(adminAuditCommand(cfg))
	adminCmd.AddCommand(adminAppTokenCommand(cfg))
	return adminCmd
}

func adminSettingCommand(cfg *CLIConfig) *cobra.Command {
	settingCmd := &cobra.Command{
		Use:   "setting",
		Short: "Helps you manage sailor-wide settings",
	}

	get := &cobra.Command{
		Use:   "get",
		Short: "Fetches sailor-wide settings",
		RunE: func(cmd *cobra.Command, args []string) error {
			ss, err := cfg.SailorClient.GetSailorSetting(cfg.Token)
			if err != nil {
				return err
			}

			b, err := json.MarshalIndent(&ss, "", "    ")
			if err != nil {
				return err
			}
			fmt.Println(string(b))
			return nil
		},
	}

	var file string
	set := &cobra.Command{
		Use:   "set",
		Short: "Updates sailor-wide settings",
		RunE: func(cmd *cobra.Command, args []string) error {
			if file == "" {
				return errors.New("--file is required")
			}

			b, err := os.ReadFile(file)
			if err != nil {
				return err
			}

			var ss v1.SailorSetting
			if err := json.Unmarshal(b, &ss); err != nil {
				return err
			}

			if err := cfg.SailorClient.UpdateSailorSetting(ss, cfg.Token); err != nil {
				return err
			}

			fmt.Println("sailor settings updated!")
			return nil
		},
	}
	set.Flags().StringVarP(&file, "file", "f", "", "update settings from a JSON file")

	settingCmd.AddCommand(get)
	settingCmd.AddCommand(set)
	return settingCmd
}

func adminProjectCommand(cfg *CLIConfig) *cobra.Command {
	var ns string
	var app string
	projectCmd := &cobra.Command{
		Use:   "project",
		Short: "Helps you manage sailor projects",
	}

	create := &cobra.Command{
		Use:   "create",
		Short: "Creates a new sailor project",
		RunE: func(cmd *cobra.Command, args []string) error {
			if ns == "" || app == "" {
				return errors.New("--namespace and --app are required")
			}

			projResp, err := cfg.SailorClient.CreateProject(ns, app)
			if err != nil {
				return err
			}

			fmt.Println("project created:", projResp.Key)
			return nil
		},
	}
	create.Flags().StringVarP(&ns, "namespace", "", "", "namespace for the new project")
	create.Flags().StringVarP(&app, "app", "", "", "app for the new project")

	projectCmd.AddCommand(create)
	return projectCmd
}

func adminUserCommand(cfg *CLIConfig) *cobra.Command {
	userCmd := &cobra.Command{
		Use:   "user",
		Short: "Helps you manage sailor users",
	}

	create := &cobra.Command{
		Use:   "create",
		Short: "Creates a new sailor user",
		RunE: func(cmd *cobra.Command, args []string) error {
			var user string
			fmt.Print("sailor user: ")
			fmt.Scan(&user)

			cur, err := cfg.SailorClient.CreateUser(user)
			if err != nil {
				return err
			}

			fmt.Println(cur.Note)
			fmt.Println("password: ", cur.Pass)
			return nil
		},
	}

	userCmd.AddCommand(create)
	return userCmd
}

func adminRBACCommand(cfg *CLIConfig) *cobra.Command {
	var role string
	var perm string
	var app string
	rbacCmd := &cobra.Command{
		Use:   "rbac",
		Short: "Helps you manage sailor user RBAC",
	}
	rbacCmd.PersistentFlags().StringVarP(&role, "role", "", "", "comma-separated roles")
	rbacCmd.PersistentFlags().StringVarP(&perm, "perm", "", "", "comma-separated permissions")
	rbacCmd.PersistentFlags().StringVarP(&app, "app", "", "", "comma-separated allowed apps")

	get := &cobra.Command{
		Use:   "get <user>",
		Short: "Fetches a user's current RBAC state",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			u, err := cfg.SailorClient.GetUser(args[0])
			if err != nil {
				return err
			}

			b, err := json.MarshalIndent(u, "", "    ")
			if err != nil {
				return err
			}
			fmt.Println(string(b))
			return nil
		},
	}

	grant := &cobra.Command{
		Use:   "grant <user>",
		Short: "Grants roles/permissions/allowed apps to a sailor user",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var domains []string
			rbacReq := v1.RBACRequest{}
			if role != "" {
				domains = append(domains, "role")
				rbacReq.Addition.Roles = strings.Split(role, ",")
			}
			if perm != "" {
				domains = append(domains, "permission")
				rbacReq.Addition.Permissions = strings.Split(perm, ",")
			}
			if app != "" {
				domains = append(domains, "app")
				rbacReq.Addition.AllowedApps = strings.Split(app, ",")
			}

			if len(domains) == 0 {
				return errors.New("nothing to update - pass --role, --perm, and/or --app")
			}

			if err := cfg.SailorClient.UpdateRBAC(rbacReq, args[0]); err != nil {
				return err
			}

			fmt.Printf("granted %s\n", strings.Join(domains, "|"))
			return nil
		},
	}

	revoke := &cobra.Command{
		Use:   "revoke <user>",
		Short: "Revokes roles/permissions/allowed apps from a sailor user",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var domains []string
			rbacReq := v1.RBACRequest{}
			if role != "" {
				domains = append(domains, "role")
				rbacReq.Deletion.Roles = strings.Split(role, ",")
			}
			if perm != "" {
				domains = append(domains, "permission")
				rbacReq.Deletion.Permissions = strings.Split(perm, ",")
			}
			if app != "" {
				domains = append(domains, "app")
				rbacReq.Deletion.AllowedApps = strings.Split(app, ",")
			}

			if len(domains) == 0 {
				return errors.New("nothing to update - pass --role, --perm, and/or --app")
			}

			if err := cfg.SailorClient.UpdateRBAC(rbacReq, args[0]); err != nil {
				return err
			}

			fmt.Printf("revoked %s\n", strings.Join(domains, "|"))
			return nil
		},
	}

	rbacCmd.AddCommand(get)
	rbacCmd.AddCommand(grant)
	rbacCmd.AddCommand(revoke)
	return rbacCmd
}

func adminAuditCommand(cfg *CLIConfig) *cobra.Command {
	var limit int
	auditCmd := &cobra.Command{
		Use:   "audit",
		Short: "Helps you fetch audit logs",
		RunE: func(cmd *cobra.Command, args []string) error {
			events, err := cfg.SailorClient.GetAuditLogEvents(limit)
			if err != nil {
				return err
			}

			fmt.Printf("\nEvents (n=%d):\n\n", limit)
			for _, e := range *events {
				eventjson, _ := json.Marshal(&e)
				fmt.Println(string(eventjson))
			}
			return nil
		},
	}
	auditCmd.Flags().IntVarP(&limit, "limit", "", 10, "number of events to fetch")

	return auditCmd
}
