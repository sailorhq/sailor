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
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"syscall"
	"time"

	"github.com/pkg/browser"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

var AdminUsername = "admin@super.sailor"

const oidcLoginTimeout = 2 * time.Minute

type oidcLoopbackResult struct {
	token     string
	expiresAt string
}

func LoginCommand(cfg *CLIConfig) *cobra.Command {
	var oidc bool
	var isAdmin bool

	login := &cobra.Command{
		Use:   "login [username]",
		Short: "Helps you login to a Sailor Instance",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if cfg.Env == "" {
				return errors.New("env not set. do [ sailor env use <name> ]")
			}

			if len(args) == 1 && strings.TrimSpace(args[0]) != "" {
				cfg.User = args[0]
				if err := updateUser(cfg.User, cfg.SailorRoot); err != nil {
					return err
				}
			}

			if oidc {
				return oidcLoginFlow(cfg, browser.OpenURL, oidcLoginTimeout)
			}

			return basicLoginFlow(cfg, isAdmin)
		},
	}

	login.Flags().BoolVarP(&oidc, "oidc", "", false, "use oidc flow for user authentication")
	login.Flags().BoolVarP(&isAdmin, "admin", "", false, "use admin user as login username")

	passwd := &cobra.Command{
		Use:   "passwd",
		Short: "Helps update password for a sailor user",
		RunE: func(cmd *cobra.Command, args []string) error {
			var user string
			fmt.Print("sailor user: ")
			fmt.Scan(&user)
			if strings.TrimSpace(user) == "" {
				return errors.New("user value cannot be empty")
			}

			fmt.Print("current pass (leave empty if super admin): ")
			oldBytes, err := term.ReadPassword(int(syscall.Stdin))
			if err != nil {
				return err
			}

			fmt.Print("\nnew pass: ")
			bytePassword, err := term.ReadPassword(int(syscall.Stdin))
			if err != nil {
				return err
			}

			if err := cfg.SailorClient.ChangePasswordWithOld(user, string(oldBytes), string(bytePassword)); err != nil {
				return err
			}

			fmt.Println("\npassword updated!")
			return nil
		},
	}
	login.AddCommand(passwd)

	return login
}

// oidcLoginFlow starts an ephemeral localhost loopback callback listener on
// 127.0.0.1:0, opens the Sailor server's OIDC authorize endpoint with
// cli_port and a cryptographically random cli_state, waits for the verified
// callback, and saves the opaque session token with 0600 permissions.
func oidcLoginFlow(cfg *CLIConfig, openBrowser func(string) error, timeout time.Duration) error {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("starting local OIDC callback listener: %w", err)
	}
	defer ln.Close()

	stateBuf := make([]byte, 32)
	if _, err := rand.Read(stateBuf); err != nil {
		return fmt.Errorf("generating OIDC state: %w", err)
	}
	cliState := base64.RawURLEncoding.EncodeToString(stateBuf)

	port := ln.Addr().(*net.TCPAddr).Port
	resCh := make(chan oidcLoopbackResult, 1)

	mux := http.NewServeMux()
	mux.HandleFunc("/callback", func(w http.ResponseWriter, r *http.Request) {
		gotState := r.URL.Query().Get("state")
		if subtle.ConstantTimeCompare([]byte(gotState), []byte(cliState)) != 1 {
			http.Error(w, "invalid login state", http.StatusBadRequest)
			return
		}
		tok := strings.TrimSpace(r.URL.Query().Get("token"))
		if tok == "" {
			http.Error(w, "missing token", http.StatusBadRequest)
			return
		}
		exp := strings.TrimSpace(r.URL.Query().Get("expires_at"))

		select {
		case resCh <- oidcLoopbackResult{token: tok, expiresAt: exp}:
		default:
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("Sailor login succeeded. You may close this browser tab.\n"))
	})

	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	defer func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
	}()

	authURL := fmt.Sprintf("%s/api/v1/auth/oidc?cli_port=%d&cli_state=%s",
		strings.TrimRight(cfg.SailorHost, "/"), port, url.QueryEscape(cliState))
	if err := openBrowser(authURL); err != nil {
		return err
	}

	fmt.Println("\nwaiting for browser OIDC login to complete...")
	select {
	case res := <-resCh:
		if err := updateToken(cfg.Env, res.token, res.expiresAt, cfg.SailorRoot); err != nil {
			return err
		}
		fmt.Println("logged in via OIDC!")
		return nil
	case <-time.After(timeout):
		return errors.New("OIDC login timed out waiting for browser callback")
	}
}

func basicLoginFlow(cfg *CLIConfig, isAdmin bool) error {
	var user string
	if isAdmin {
		user = AdminUsername
	} else if cfg.User != "" {
		user = cfg.User
	} else {
		fmt.Print("sailor user: ")
		fmt.Scan(&user)
	}

	if strings.TrimSpace(user) == "" {
		return errors.New("user cannot be empty")
	}

	fmt.Print("sailor pass: ")
	bytePassword, err := term.ReadPassword(int(syscall.Stdin))
	if err != nil {
		return err
	}

	pass := string(bytePassword)
	loginResp, err := cfg.SailorClient.LoginBasic(user, pass)
	if err != nil {
		return err
	}

	if err := updateToken(cfg.Env, loginResp.Token, loginResp.ExpiresAt, cfg.SailorRoot); err != nil {
		return err
	}

	fmt.Println("\n\nlogged in as: ", user)
	return nil
}

func updateUser(user, basePath string) error {
	readCfg, _ := GetConfig(basePath)
	if readCfg == nil {
		return UpdateConfig(&CLIConfig{
			User: user,
		}, basePath)
	}

	readCfg.User = user
	return UpdateConfig(readCfg, basePath)
}
