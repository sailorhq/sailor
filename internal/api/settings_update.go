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

package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/sailorhq/sailor/internal/store"
	"github.com/sailorhq/sailor/pkg/vault"
	"github.com/valyala/fasthttp"
)

const (
	redactedSecretPlaceholder = "********"
	settingsOIDCScope         = "settings:oidc"
	settingsS3Scope           = "settings:s3"
)

// oidcValidation is the subset of the oidc block this handler checks.
type oidcValidation struct {
	ClientID     string   `json:"client_id"`
	ClientSecret string   `json:"client_secret"`
	IssuerURL    string   `json:"issuer_url"`
	RedirectURL  string   `json:"redirect_url"`
	Scopes       []string `json:"scopes"`
}

// s3Validation is the subset of the s3 block this handler checks.
type s3Validation struct {
	Bucket    string `json:"bucket"`
	Region    string `json:"region"`
	AccessKey string `json:"accessKey"`
	SecretKey string `json:"secretKey"`
}

// UpdateSettingsHandler replaces the oidc/s3/rxs/console blocks and,
// conditionally, hostURL.
//
// "Replace", not merge, and that distinction is v0's and is kept exactly: a
// request that omits "oidc" does not leave a previously configured oidc
// block alone, it WIPES it, because v0 builds the new settings object field
// by field from the decoded request rather than patching the stored one.
// hostURL is the one field that is conditional — only overwritten when the
// request's value is non-empty — which is why it needs separate handling
// from the four blocks beside it.
//
// accessKey, secretKey and the token signing key are never touched here,
// however the request spells them: v0 decodes them (they have json tags on
// the request type) and then simply never copies them into what it stores.
func (c *Core) UpdateSettingsHandler(ctx *fasthttp.RequestCtx) {
	var incoming map[string]json.RawMessage
	if err := json.Unmarshal(ctx.Request.Body(), &incoming); err != nil {
		c.fail(ctx, http.StatusBadRequest, err.Error())
		return
	}

	if raw, ok := incoming["oidc"]; ok && string(raw) != "null" {
		var v oidcValidation
		if err := json.Unmarshal(raw, &v); err != nil {
			c.fail(ctx, http.StatusBadRequest, err.Error())
			return
		}
		if v.ClientID == "" || v.ClientSecret == "" || v.IssuerURL == "" ||
			v.RedirectURL == "" || len(v.Scopes) == 0 {
			c.fail(ctx, http.StatusBadRequest,
				"oidc validations failed, some required fields are empty")
			return
		}
		if !slices.Contains(v.Scopes, "email") {
			c.fail(ctx, http.StatusBadRequest, "oidc:scopes must contain email")
			return
		}
	}

	if raw, ok := incoming["s3"]; ok && string(raw) != "null" {
		var v s3Validation
		if err := json.Unmarshal(raw, &v); err != nil {
			c.fail(ctx, http.StatusBadRequest, err.Error())
			return
		}
		if v.Bucket == "" || v.Region == "" || v.AccessKey == "" || v.SecretKey == "" {
			c.fail(ctx, http.StatusBadRequest,
				"s3 setting validation failed, some required fields are not provided")
			return
		}
	}

	var hostURL string
	if raw, ok := incoming["hostURL"]; ok {
		_ = json.Unmarshal(raw, &hostURL) // a decode failure just leaves it "", which updates nothing
	}

	sctx, cancel := c.storeCtx()
	defer cancel()

	err := c.store.Begin(sctx, func(tx store.Tx) error {
		current, err := tx.GetSettings()
		if err != nil {
			current = store.InstanceSettings{}
		}
		if current.Raw == nil {
			current.Raw = map[string]any{}
		}

		prevOIDC, _ := current.Raw["oidc"].(map[string]any)
		prevS3, _ := current.Raw["s3"].(map[string]any)

		for _, key := range []string{"oidc", "s3", "rxs", "console"} {
			var decoded any
			if raw, ok := incoming[key]; ok {
				_ = json.Unmarshal(raw, &decoded)
			}
			if key == "oidc" {
				if m, ok := decoded.(map[string]any); ok {
					if err := sealOrPreserveSettingSecret(m, prevOIDC, "client_secret", c.settings.MasterKey, settingsOIDCScope); err != nil {
						return err
					}
				}
			}
			if key == "s3" {
				if m, ok := decoded.(map[string]any); ok {
					if err := sealOrPreserveSettingSecret(m, prevS3, "secretKey", c.settings.MasterKey, settingsS3Scope); err != nil {
						return err
					}
				}
			}
			// Set even when absent (decoded stays nil): an omitted block becomes
			// an explicit null, replacing whatever was configured before.
			current.Raw[key] = decoded
		}

		if hostURL != "" {
			current.HostURL = hostURL
		}

		if err := tx.PutSettings(current); err != nil {
			return err
		}

		return tx.AppendAudit(store.AuditEvent{
			Timestamp: time.Now(), Username: actorFrom(ctx),
			Action: "update_settings",
		})
	})
	if err != nil {
		var verr *validationError
		if errors.As(err, &verr) {
			c.fail(ctx, http.StatusBadRequest, verr.msg)
			return
		}
		c.fail(ctx, http.StatusInternalServerError, err.Error())
		return
	}

	c.ok(ctx)
}

// sealOrPreserveSettingSecret seals a secret field in an incoming settings
// block using the master key and scope. If the caller submits the redacted
// placeholder ("********"), the previously persisted sealed secret is
// preserved; if no previous secret exists, the request is rejected.
func sealOrPreserveSettingSecret(incoming, prev map[string]any, field string, masterKey []byte, scope string) error {
	val, _ := incoming[field].(string)
	if val == "" {
		return nil
	}
	if val == redactedSecretPlaceholder {
		prevVal, _ := prev[field].(string)
		if prevVal == "" {
			return &validationError{msg: field + " is required"}
		}
		incoming[field] = prevVal
		return nil
	}
	if vault.IsScopedEnvelope([]byte(val)) {
		return nil
	}
	sealed, err := vault.SealScoped(masterKey, scope, []byte(val))
	if err != nil {
		return err
	}
	incoming[field] = string(sealed)
	return nil
}

// UpdateManifestHandler replaces the manifest block.
//
// Wholesale, like the blocks UpdateSettingsHandler manages: the new manifest
// is exactly what the request carried, not a patch onto the old one.
func (c *Core) UpdateManifestHandler(ctx *fasthttp.RequestCtx) {
	var body struct {
		Envs []ManifestEnv `json:"envs"`
	}
	if err := json.Unmarshal(ctx.Request.Body(), &body); err != nil {
		c.fail(ctx, http.StatusBadRequest, err.Error())
		return
	}

	// Round-tripped through JSON rather than stored as the typed struct
	// above: memstore's PutSettings does NOT serialise -- it copies the Go
	// values as-is -- so a []ManifestEnv written here would read back as
	// []ManifestEnv, while pgstore's round trip through a jsonb column
	// would read back as []any. manifestEnvsFrom expects the latter;
	// normalising here is what keeps both backends answering identically.
	b, err := json.Marshal(body)
	if err != nil {
		c.fail(ctx, http.StatusInternalServerError, err.Error())
		return
	}
	var manifestRaw any
	if err := json.Unmarshal(b, &manifestRaw); err != nil {
		c.fail(ctx, http.StatusInternalServerError, err.Error())
		return
	}

	sctx, cancel := c.storeCtx()
	defer cancel()

	err = c.store.Begin(sctx, func(tx store.Tx) error {
		current, err := tx.GetSettings()
		if err != nil {
			current = store.InstanceSettings{}
		}
		if current.Raw == nil {
			current.Raw = map[string]any{}
		}
		current.Raw["manifest"] = manifestRaw
		if err := tx.PutSettings(current); err != nil {
			return err
		}

		return tx.AppendAudit(store.AuditEvent{
			Timestamp: time.Now(), Username: actorFrom(ctx),
			Action: "update_manifest",
		})
	})
	if err != nil {
		c.fail(ctx, http.StatusInternalServerError, err.Error())
		return
	}

	c.ok(ctx)
}
