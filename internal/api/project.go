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
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"time"

	"github.com/sailorhq/sailor/internal/store"
	"github.com/valyala/fasthttp"
)

// AppTokenValidity is how long an app token stays valid.
//
// A service should not need re-provisioning more than about once a year.
// Long-lived credentials are tolerable here precisely BECAUSE they are
// revocable by jti — which is the whole reason app tokens exist alongside
// the instance key pair.
const AppTokenValidity = 365 * 24 * time.Hour

// DefaultAppTokenNote is attached to the token minted with a new project.
// Recorded in the conformance vectors, so its wording is contractual.
const DefaultAppTokenNote = "default token created with project"

// k8sObjectName is the naming rule a namespace or app must satisfy.
//
// Enforced here because a project's name becomes a ConfigMap and Secret name
// in a cluster. Accepting something Kubernetes will not is a failure that
// surfaces at publish time, far from the request that caused it.
var k8sObjectName = regexp.MustCompile(`^[a-z0-9-]+$`)

func validateK8sObjectName(v, field string) error {
	if len(v) < 3 || len(v) > 63 {
		return fmt.Errorf("%s must be between 3 and 63 characters", field)
	}
	if !k8sObjectName.MatchString(v) {
		return fmt.Errorf("%s must contain only lowercase letters, numbers and hyphens", field)
	}
	return nil
}

// AppTokenRecord is a token's metadata, without the signed string.
type AppTokenRecord struct {
	ID        string    `json:"id"`
	Note      string    `json:"note,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	ExpiresAt time.Time `json:"expires_at"`
	Revoked   bool      `json:"revoked"`
}

// AppTokenResponse is the record plus the raw opaque token, returned ONCE at
// creation time. Subsequent list calls return AppTokenRecord without Token.
type AppTokenResponse struct {
	AppTokenRecord
	Token string `json:"token,omitempty"`
}

// ProjectResponse is the create-project body.
type ProjectResponse struct {
	Key       string            `json:"key"`
	SailorURI string            `json:"sailor_uri"`
	AppToken  *AppTokenResponse `json:"app_token,omitempty"`
}

// ProjectListItem is one entry in the project list.
type ProjectListItem struct {
	Ns        string `json:"ns"`
	App       string `json:"app"`
	SailorURI string `json:"sailor_uri"`
}

// CreateProjectHandler creates a project and mints its default app token.
func (c *Core) CreateProjectHandler(ctx *fasthttp.RequestCtx) {
	p := extractParams(ctx)

	if err := validateK8sObjectName(p.Ns, "namespace"); err != nil {
		c.fail(ctx, http.StatusBadRequest, err.Error())
		return
	}
	if err := validateK8sObjectName(p.App, "app"); err != nil {
		c.fail(ctx, http.StatusBadRequest, err.Error())
		return
	}

	sctx, cancel := c.storeCtx()
	defer cancel()

	var minted *AppTokenResponse

	err := c.store.Begin(sctx, func(tx store.Tx) error {
		if err := tx.CreateProject(store.Project{Ns: p.Ns, App: p.App}); err != nil {
			return err
		}

		tokResp, err := c.mintAppToken(tx, p.ProjectKey, DefaultAppTokenNote)
		if err != nil {
			return err
		}

		minted = tokResp

		return tx.AppendAudit(store.AuditEvent{
			Timestamp: time.Now(), Username: actorFrom(ctx), Namespace: p.Ns, App: p.App,
			Action: "create_project",
		})
	})
	if err != nil {
		c.fail(ctx, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(ctx, http.StatusOK, ProjectResponse{
		Key:       string(p.ProjectKey),
		SailorURI: c.sailorURI(p.Ns, p.App),
		AppToken:  minted,
	})
}

// GetProjectsHandler lists every project.
//
// Deliberately NOT covered by a conformance vector: its body is accumulated
// instance state rather than anything a scenario establishes, so no recording
// could reproduce it on a fresh server. Owned by a handler test instead.
func (c *Core) GetProjectsHandler(ctx *fasthttp.RequestCtx) {
	sctx, cancel := c.storeCtx()
	defer cancel()

	var projects []store.Project
	err := c.store.Begin(sctx, func(tx store.Tx) error {
		var err error
		projects, err = tx.ListProjects()
		return err
	})
	if err != nil {
		c.fail(ctx, http.StatusInternalServerError, err.Error())
		return
	}

	principal, hasPrincipal := principalFrom(ctx)
	isSuperAdmin := hasPermission(ctx, PermSuperAdmin)

	out := make([]ProjectListItem, 0, len(projects))
	for _, pr := range projects {
		if !isSuperAdmin {
			if !hasPrincipal {
				continue
			}
			pk := string(store.NewProjectKey(pr.Ns, pr.App))
			if !isProjectAllowed(principal.AllowedApps, pk, pr.Ns) {
				continue
			}
		}
		out = append(out, ProjectListItem{
			Ns:        pr.Ns,
			App:       pr.App,
			SailorURI: c.sailorURI(pr.Ns, pr.App),
		})
	}

	writeJSON(ctx, http.StatusOK, out)
}

// GetResourceListHandler lists a project's resource names.
//
// Addressed through the COMBINED {projectKey} segment, unlike every resource
// route which takes {ns}/{app} as two. The shapes are not interchangeable.
func (c *Core) GetResourceListHandler(ctx *fasthttp.RequestCtx) {
	p := extractParams(ctx)
	if p.ProjectKey == "" {
		c.fail(ctx, http.StatusBadRequest, "unable to identify sailor project")
		return
	}

	sctx, cancel := c.storeCtx()
	defer cancel()

	var names []string
	err := c.store.Begin(sctx, func(tx store.Tx) error {
		var err error
		names, err = tx.ListResourceNames(p.ProjectKey)
		return err
	})
	if err != nil {
		c.fail(ctx, http.StatusInternalServerError, err.Error())
		return
	}

	if names == nil {
		names = []string{}
	}
	writeJSON(ctx, http.StatusOK, names)
}

// CreateAppTokenHandler mints a project-scoped token.
func (c *Core) CreateAppTokenHandler(ctx *fasthttp.RequestCtx) {
	p := extractParams(ctx)
	if p.Ns == "" || p.App == "" {
		c.fail(ctx, http.StatusBadRequest, "namespace or app should not be empty")
		return
	}

	var req struct {
		Note string `json:"note"`
	}
	_ = json.Unmarshal(p.Body, &req)

	sctx, cancel := c.storeCtx()
	defer cancel()

	var minted *AppTokenResponse
	err := c.store.Begin(sctx, func(tx store.Tx) error {
		if _, err := tx.GetProject(p.ProjectKey); err != nil {
			return err
		}
		tokResp, err := c.mintAppToken(tx, p.ProjectKey, req.Note)
		if err != nil {
			return err
		}
		minted = tokResp

		return tx.AppendAudit(store.AuditEvent{
			Timestamp: time.Now(), Username: actorFrom(ctx), Namespace: p.Ns, App: p.App,
			Action:  "create_app_token",
			Details: map[string]any{"token_id": tokResp.ID, "note": tokResp.Note},
		})
	})
	if err != nil {
		c.fail(ctx, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(ctx, http.StatusOK, minted)
}

// ListAppTokensHandler lists a project's app token metadata, newest first.
// Raw token strings are never stored and never returned after creation.
func (c *Core) ListAppTokensHandler(ctx *fasthttp.RequestCtx) {
	p := extractParams(ctx)
	if p.Ns == "" || p.App == "" {
		c.fail(ctx, http.StatusBadRequest, "namespace or app should not be empty")
		return
	}

	sctx, cancel := c.storeCtx()
	defer cancel()

	var tokens []store.AppToken
	err := c.store.Begin(sctx, func(tx store.Tx) error {
		var err error
		tokens, err = tx.ListAppTokens(p.ProjectKey)
		return err
	})
	if err != nil {
		c.fail(ctx, http.StatusInternalServerError, err.Error())
		return
	}

	out := make([]AppTokenRecord, 0, len(tokens))
	for _, tok := range tokens {
		out = append(out, appTokenToRecord(tok))
	}

	writeJSON(ctx, http.StatusOK, out)
}

// RevokeAppTokenHandler marks an app token revoked in both the per-project
// audit record and the auth_token index so it is immediately rejected.
func (c *Core) RevokeAppTokenHandler(ctx *fasthttp.RequestCtx) {
	p := extractParams(ctx)
	id, _ := ctx.UserValue("id").(string)
	if id == "" {
		c.fail(ctx, http.StatusBadRequest, "token id is required")
		return
	}

	sctx, cancel := c.storeCtx()
	defer cancel()

	err := c.store.Begin(sctx, func(tx store.Tx) error {
		tok, err := tx.GetAppToken(p.ProjectKey, id)
		if err != nil {
			return err
		}
		tok.Revoked = true
		if err := tx.PutAppToken(p.ProjectKey, tok); err != nil {
			return err
		}
		if err := tx.RevokeAuthToken(id); err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}

		return tx.AppendAudit(store.AuditEvent{
			Timestamp: time.Now(), Username: actorFrom(ctx), Namespace: p.Ns, App: p.App,
			Action:  "revoke_app_token",
			Details: map[string]any{"token_id": id},
		})
	})
	if err != nil {
		c.fail(ctx, http.StatusInternalServerError, err.Error())
		return
	}

	c.ok(ctx)
}

// mintAppToken generates a 256-bit opaque project-scoped app token, persists
// only its SHA-256 hash into auth_token and app_token, and returns the raw
// token once to the caller.
func (c *Core) mintAppToken(tx store.Tx, key store.ProjectKey, note string) (*AppTokenResponse, error) {
	id, err := generateID("apptok", 24)
	if err != nil {
		return nil, err
	}

	raw, hash, err := GenerateOpaqueToken(TokenPrefixApp)
	if err != nil {
		return nil, err
	}

	now := time.Now().UTC()
	expires := now.Add(AppTokenValidity)

	if err := tx.PutAuthToken(store.AuthToken{
		ID:         id,
		TokenHash:  hash,
		Kind:       store.AuthTokenApp,
		ProjectKey: key,
		Note:       note,
		CreatedAt:  now,
		ExpiresAt:  expires,
	}); err != nil {
		return nil, err
	}

	appTok := store.AppToken{
		ID:        id,
		Note:      note,
		CreatedAt: now,
		ExpiresAt: expires,
		TokenHash: hash,
	}
	if err := tx.PutAppToken(key, appTok); err != nil {
		return nil, err
	}

	return &AppTokenResponse{
		AppTokenRecord: appTokenToRecord(appTok),
		Token:          raw,
	}, nil
}

func appTokenToRecord(t store.AppToken) AppTokenRecord {
	return AppTokenRecord{
		ID:        t.ID,
		Note:      t.Note,
		CreatedAt: t.CreatedAt,
		ExpiresAt: t.ExpiresAt,
		Revoked:   t.Revoked,
	}
}

// sailorURI builds the credential-less connection URI that identifies the
// Sailor server host, namespace, and app. Authentication uses SAILOR_TOKEN
// exclusively; no encryption or instance keys ever appear in the URI.
func (c *Core) sailorURI(ns, app string) string {
	return fmt.Sprintf("sailor://%s/%s/%s", c.settings.HostURL, ns, app)
}

const idCharset = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"

// generateID builds a prefixed random identifier using crypto/rand.
func generateID(prefix string, n int) (string, error) {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	for i := range buf {
		buf[i] = idCharset[int(buf[i])%len(idCharset)]
	}
	return prefix + "-" + string(buf), nil
}
