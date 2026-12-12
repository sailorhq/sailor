package command

import (
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestOIDCLoginFlow_LoopbackVerifiesStateAndPersistsToken(t *testing.T) {
	dir := filepath.Join(t.TempDir(), ".sailor")
	cfg := &CLIConfig{
		Env:        "prod",
		SailorHost: "https://sailor.example.com",
		SailorRoot: dir,
	}

	exp := time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339)

	fakeBrowser := func(authURL string) error {
		u, err := url.Parse(authURL)
		if err != nil {
			return err
		}
		port := u.Query().Get("cli_port")
		state := u.Query().Get("cli_state")
		if port == "" || state == "" {
			return fmt.Errorf("missing cli_port or cli_state in %s", authURL)
		}

		go func() {
			// Wrong state must be rejected with 400 and not complete login.
			badURL := fmt.Sprintf("http://127.0.0.1:%s/callback?state=wrong&token=slr_usr_evil", port)
			resp, err := http.Get(badURL)
			if err == nil {
				_ = resp.Body.Close()
			}

			// Valid state delivers the real opaque token.
			goodURL := fmt.Sprintf("http://127.0.0.1:%s/callback?state=%s&token=%s&expires_at=%s",
				port, url.QueryEscape(state), url.QueryEscape("slr_usr_valid_token"), url.QueryEscape(exp))
			resp2, err := http.Get(goodURL)
			if err == nil {
				_ = resp2.Body.Close()
			}
		}()
		return nil
	}

	if err := oidcLoginFlow(cfg, fakeBrowser, 5*time.Second); err != nil {
		t.Fatalf("oidcLoginFlow failed: %v", err)
	}

	loaded, err := GetConfig(dir)
	if err != nil {
		t.Fatalf("GetConfig: %v", err)
	}
	if loaded.Tokens["prod"] != "slr_usr_valid_token" {
		t.Fatalf("expected valid token, got %q", loaded.Tokens["prod"])
	}
	if loaded.TokenExpiry["prod"] != exp {
		t.Fatalf("expected expiry %q, got %q", exp, loaded.TokenExpiry["prod"])
	}

	info, err := os.Stat(filepath.Join(dir, "config"))
	if err != nil {
		t.Fatalf("stat config: %v", err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("expected 0600 config permissions, got %#o", info.Mode().Perm())
	}
}
