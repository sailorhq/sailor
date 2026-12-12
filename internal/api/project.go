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
	"fmt"
	"net/http"
	"regexp"
	"time"

	"github.com/golang-jwt/jwt/v5"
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

// AppTokenResponse is the record plus the signed token.
//
// Token is NOT omitempty and is populated by the list endpoint as well as at
// creation — so a token remains retrievable forever, contradicting the
// "shown once" wording in both the CLI and the console. Reproduced because
// it is the contract.
type AppTokenResponse struct {
	AppTokenRecord
	Token string `json:"token"`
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

		tok, err := c.mintAppToken(p.ProjectKey, p.Ns, p.App, DefaultAppTokenNote)
		if err != nil {
			return err
		}
		if err := tx.PutAppToken(p.ProjectKey, tok); err != nil {
			return err
		}

		minted = appTokenToResponse(tok)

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

	out := make([]ProjectListItem, 0, len(projects))
	for _, pr := range projects {
		out = append(out, ProjectListItem{
			Ns:  pr.Ns,
			App: pr.App,
			// Every entry carries the instance credentials, so this endpoint
			// hands them to anyone who can call it.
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

	var minted store.AppToken
	err := c.store.Begin(sctx, func(tx store.Tx) error {
		if _, err := tx.GetProject(p.ProjectKey); err != nil {
			return err
		}
		tok, err := c.mintAppToken(p.ProjectKey, p.Ns, p.App, req.Note)
		if err != nil {
			return err
		}
		minted = tok
		if err := tx.PutAppToken(p.ProjectKey, tok); err != nil {
			return err
		}

		return tx.AppendAudit(store.AuditEvent{
			Timestamp: time.Now(), Username: actorFrom(ctx), Namespace: p.Ns, App: p.App,
			Action:  "create_app_token",
			Details: map[string]any{"token_id": tok.ID, "note": tok.Note},
		})
	})
	if err != nil {
		c.fail(ctx, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(ctx, http.StatusOK, appTokenToResponse(minted))
}

// ListAppTokensHandler lists a project's tokens, newest first, INCLUDING the
// signed token string.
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

	out := make([]AppTokenResponse, 0, len(tokens))
	for _, tok := range tokens {
		out = append(out, *appTokenToResponse(tok))
	}

	writeJSON(ctx, http.StatusOK, out)
}

// RevokeAppTokenHandler marks a token revoked.
//
// An update in place rather than a delete: the record survives for audit, and
// a presented token can be recognised as one deliberately withdrawn rather
// than one that never existed.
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

// mintAppToken builds and signs a project-scoped token.
//
// It deliberately embeds NO access_key or secret_key claim, unlike a human
// token. A JWT payload is plainly base64-decodable by anyone holding it, so
// carrying the instance master key there would hand it out permanently and
// un-revocably. Holders fetch key material separately instead.
func (c *Core) mintAppToken(key store.ProjectKey, ns, app, note string) (store.AppToken, error) {
	id, err := generateID("apptok", 24)
	if err != nil {
		return store.AppToken{}, err
	}

	now := time.Now()
	expires := now.Add(AppTokenValidity)

	claims := jwt.MapClaims{
		"iss":          issuerSailor,
		"sub":          subjectAppToken,
		"aud":          issuerSailor,
		"jti":          id,
		"ns":           ns,
		"app":          app,
		"exp":          expires.Unix(),
		"iat":          now.Unix(),
		"roles":        []string{RoleUser},
		"permissions":  []string{},
		"allowed_apps": []string{string(key)},
	}

	signed, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).
		SignedString([]byte(c.settings.TokenKey))
	if err != nil {
		return store.AppToken{}, err
	}

	return store.AppToken{
		ID:        id,
		Note:      note,
		CreatedAt: now,
		ExpiresAt: expires,
		Signed:    signed,
	}, nil
}

func appTokenToResponse(t store.AppToken) *AppTokenResponse {
	return &AppTokenResponse{
		AppTokenRecord: AppTokenRecord{
			ID:        t.ID,
			Note:      t.Note,
			CreatedAt: t.CreatedAt,
			ExpiresAt: t.ExpiresAt,
			Revoked:   t.Revoked,
		},
		Token: t.Signed,
	}
}

// sailorURI builds the connection string the SDK parses.
//
// The shape is load-bearing: sailor-go's parseURI requires both a username
// and a password component and errors without them, so the credentials
// cannot simply be dropped without breaking every deployed consumer. Narrowing
// what they grant is the work decision 6 covers.
func (c *Core) sailorURI(ns, app string) string {
	return fmt.Sprintf("sailor://%s:%s@%s/%s/%s",
		c.settings.AccessKey, c.settings.SecretKey, c.settings.HostURL, ns, app)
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
