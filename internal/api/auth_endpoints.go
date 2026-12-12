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
	"strconv"
	"strings"
	"time"

	"github.com/sailorhq/sailor/internal/contract"
	"github.com/sailorhq/sailor/internal/store"
	"github.com/sailorhq/sailor/pkg/vault"
	"github.com/valyala/fasthttp"
)

// SuperAdminEmail is the bootstrap account.
//
// It is guarded from both read and RBAC edit, which is precisely why it
// cannot be repaired once its grants prove insufficient: it holds super:*
// and the admin role, which satisfies no resource route, and nothing can
// change that. Every real deployment has to provision a second user.
const SuperAdminEmail = "admin@super.sailor"

// CreateUserNote is returned with a newly generated password. Recorded in the
// vectors, so the wording is contractual.
const CreateUserNote = "sailor user password are only generated once, make sure pass is not misplaced."

// WithVersion sets the build version the manifest reports.
func (c *Core) WithVersion(v string) *Core {
	c.version = v
	return c
}

// --- manifest ---

// ManifestEnv is one environment entry.
type ManifestEnv struct {
	Name string `json:"name"`
	Host string `json:"host"`
}

// ManifestResponse is the manifest body.
//
// Envs is a plain nil-able slice on purpose. Everywhere else in this API an
// empty collection is built with make so it marshals as [], because clients
// range over it — here v0 serialises a nil slice as null and the vector
// records that, so returning [] would be the wire change.
type ManifestResponse struct {
	Envs    []ManifestEnv `json:"envs"`
	Version string        `json:"version"`
}

// GetManifestHandler returns the environment manifest and the server version.
//
// UNAUTHENTICATED by design. The CLI calls it before every non-exempt command
// to compare its own build against the server's, and exits 1 on a breaking
// mismatch — including before `sailor login` has produced a token. Requiring
// auth here would break the CLI outright.
func (c *Core) GetManifestHandler(ctx *fasthttp.RequestCtx) {
	sctx, cancel := c.storeCtx()
	defer cancel()

	var envs []ManifestEnv
	_ = c.store.Begin(sctx, func(tx store.Tx) error {
		s, err := tx.GetSettings()
		if err != nil {
			// Not an error: an uninitialised instance still answers, so the
			// CLI's version gate works on a fresh server.
			return nil
		}
		envs = manifestEnvsFrom(s.Raw)
		return nil
	})

	writeJSON(ctx, http.StatusOK, ManifestResponse{Envs: envs, Version: c.version})
}

func manifestEnvsFrom(raw map[string]any) []ManifestEnv {
	manifest, ok := raw["manifest"].(map[string]any)
	if !ok {
		return nil
	}
	list, ok := manifest["envs"].([]any)
	if !ok {
		return nil
	}

	out := make([]ManifestEnv, 0, len(list))
	for _, item := range list {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		name, _ := m["name"].(string)
		host, _ := m["host"].(string)
		out = append(out, ManifestEnv{Name: name, Host: host})
	}
	return out
}

// --- self RBAC ---

// RBACResponse is the caller's own grants.
type RBACResponse struct {
	Permissions []string `json:"permissions"`
	Roles       []string `json:"roles"`
	AllowedApps []string `json:"allowed_apps"`
}

// GetRBACHandler returns the CALLER's live grants loaded from the store by
// the Authenticated middleware.
func (c *Core) GetRBACHandler(ctx *fasthttp.RequestCtx) {
	p, ok := principalFrom(ctx)
	if !ok {
		c.fail(ctx, http.StatusUnauthorized, contract.MsgInvalidToken)
		return
	}

	writeJSON(ctx, http.StatusOK, RBACResponse{
		Permissions: p.Permissions,
		Roles:       p.Roles,
		AllowedApps: p.AllowedApps,
	})
}

// --- users ---

// CreateUserRequest is the create-user body.
type CreateUserRequest struct {
	Email       string   `json:"email"`
	Permissions []string `json:"permissions"`
	Roles       []string `json:"roles"`
	AllowedApps []string `json:"allowed_apps"`
}

// CreateUserResponse carries the one-time generated password.
type CreateUserResponse struct {
	Note string `json:"note"`
	Pass string `json:"pass"`
}

// CreateUserHandler creates a user and returns its generated password.
//
// The password is shown exactly once and cannot be recovered afterwards —
// only reset — which is what the note says.
func (c *Core) CreateUserHandler(ctx *fasthttp.RequestCtx) {
	var req CreateUserRequest
	if err := json.Unmarshal(ctx.Request.Body(), &req); err != nil {
		c.fail(ctx, http.StatusInternalServerError, err.Error())
		return
	}
	if strings.TrimSpace(req.Email) == "" {
		c.fail(ctx, http.StatusBadRequest, "email is required to create a user")
		return
	}

	pwd, err := generateID("su", 20)
	if err != nil {
		c.fail(ctx, http.StatusInternalServerError, err.Error())
		return
	}

	argonHash, err := vault.HashPassword(pwd)
	if err != nil {
		c.fail(ctx, http.StatusInternalServerError, err.Error())
		return
	}

	sctx, cancel := c.storeCtx()
	defer cancel()

	err = c.store.Begin(sctx, func(tx store.Tx) error {
		if _, err := tx.GetUser(req.Email); err == nil {
			return errors.New("user already exists")
		} else if !errors.Is(err, store.ErrNotFound) {
			return err
		}

		if err := tx.PutUser(store.User{
			Email:          req.Email,
			Username:       req.Email,
			PasswordArgon2: argonHash,
			Roles:          req.Roles,
			Permissions:    req.Permissions,
			AllowedApps:    req.AllowedApps,
		}); err != nil {
			return err
		}

		return tx.AppendAudit(store.AuditEvent{
			Timestamp: time.Now(), Username: actorFrom(ctx),
			Action:  "create_user",
			Details: map[string]any{"email": req.Email, "roles": req.Roles},
		})
	})
	if err != nil {
		c.fail(ctx, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(ctx, http.StatusOK, CreateUserResponse{Note: CreateUserNote, Pass: pwd})
}

// UserResponse is the stored user record on the wire. Password hashes and
// session tokens are never exposed.
type UserResponse struct {
	Email       string   `json:"email"`
	Username    string   `json:"username"`
	Permissions []string `json:"permissions"`
	Roles       []string `json:"roles"`
	AllowedApps []string `json:"allowed_apps"`
}

// GetUserHandler returns a stored user record.
func (c *Core) GetUserHandler(ctx *fasthttp.RequestCtx) {
	email, _ := ctx.UserValue("user").(string)

	// The bootstrap account is guarded from read as well as from RBAC edit.
	if strings.EqualFold(email, SuperAdminEmail) {
		c.fail(ctx, http.StatusBadRequest, "cannot get super sailor details")
		return
	}

	sctx, cancel := c.storeCtx()
	defer cancel()

	var u store.User
	err := c.store.Begin(sctx, func(tx store.Tx) error {
		var err error
		u, err = tx.GetUser(email)
		return err
	})
	if err != nil {
		c.fail(ctx, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(ctx, http.StatusOK, UserResponse{
		Email:       u.Email,
		Username:    u.Username,
		Permissions: u.Permissions,
		Roles:       u.Roles,
		AllowedApps: u.AllowedApps,
	})
}

// --- RBAC patch ---

// RBACConstraintSet is one half of an RBAC patch.
type RBACConstraintSet struct {
	Permissions []string `json:"permissions"`
	Roles       []string `json:"roles"`
	AllowedApps []string `json:"allowed_apps"`
}

// RBACRequest is an add/delete patch.
//
// A patch rather than a whole replacement, so two concurrent edits to
// different grants do not clobber each other.
type RBACRequest struct {
	Addition RBACConstraintSet `json:"add"`
	Deletion RBACConstraintSet `json:"del"`
}

// UpdateRBACHandler applies an add/delete patch to a user's grants.
func (c *Core) UpdateRBACHandler(ctx *fasthttp.RequestCtx) {
	email := string(ctx.QueryArgs().Peek("user"))

	// The bootstrap account's grants are immutable. This is why it cannot be
	// repaired once they prove insufficient, and why every deployment has to
	// provision a second user to do real work.
	if strings.EqualFold(email, SuperAdminEmail) {
		c.fail(ctx, http.StatusBadRequest, "cannot update RBAC for super admin")
		return
	}

	var req RBACRequest
	if err := json.Unmarshal(ctx.Request.Body(), &req); err != nil {
		c.fail(ctx, http.StatusBadRequest, "cannot parse constraints")
		return
	}

	sctx, cancel := c.storeCtx()
	defer cancel()

	err := c.store.Begin(sctx, func(tx store.Tx) error {
		u, err := tx.GetUser(email)
		if err != nil {
			return err
		}

		u.Permissions = applyRBACPatch(u.Permissions, req.Addition.Permissions, req.Deletion.Permissions)
		u.Roles = applyRBACPatch(u.Roles, req.Addition.Roles, req.Deletion.Roles)
		u.AllowedApps = applyRBACPatch(u.AllowedApps, req.Addition.AllowedApps, req.Deletion.AllowedApps)

		if err := tx.PutUser(u); err != nil {
			return err
		}

		return tx.AppendAudit(store.AuditEvent{
			Timestamp: time.Now(), Username: actorFrom(ctx),
			Action: "update_rbac",
			Details: map[string]any{
				"target_user": email,
				"add": map[string]any{
					"permissions":  req.Addition.Permissions,
					"roles":        req.Addition.Roles,
					"allowed_apps": req.Addition.AllowedApps,
				},
				"del": map[string]any{
					"permissions":  req.Deletion.Permissions,
					"roles":        req.Deletion.Roles,
					"allowed_apps": req.Deletion.AllowedApps,
				},
			},
		})
	})
	if err != nil {
		c.fail(ctx, http.StatusInternalServerError, err.Error())
		return
	}

	c.ok(ctx)
}

// applyRBACPatch adds and removes entries.
//
// Adding is idempotent, and removal is case-insensitive to match v0. Built by
// filtering into a NEW slice rather than deleting in place: v0 mutated the
// slice while index-iterating it, which skips an element whenever two
// adjacent entries both match.
func applyRBACPatch(current, add, del []string) []string {
	out := make([]string, 0, len(current)+len(add))

	for _, existing := range current {
		drop := slices.ContainsFunc(del, func(d string) bool {
			return strings.EqualFold(d, existing)
		})
		if !drop {
			out = append(out, existing)
		}
	}

	for _, a := range add {
		if !slices.Contains(out, a) {
			out = append(out, a)
		}
	}
	return out
}

// --- settings ---

// GetSettingsHandler returns the instance settings with embedded secrets
// (oidc.client_secret, s3.secretKey) redacted to "********".
func (c *Core) GetSettingsHandler(ctx *fasthttp.RequestCtx) {
	sctx, cancel := c.storeCtx()
	defer cancel()

	var raw map[string]any
	var storedHostURL string
	_ = c.store.Begin(sctx, func(tx store.Tx) error {
		s, err := tx.GetSettings()
		if err != nil {
			return nil
		}
		raw = s.Raw
		storedHostURL = s.HostURL
		return nil
	})

	out := map[string]any{}
	for k, v := range raw {
		out[k] = redactSettingsBlock(k, v)
	}
	for _, k := range []string{"oidc", "s3", "rxs", "console"} {
		if _, ok := out[k]; !ok {
			out[k] = nil
		}
	}
	if _, ok := out["manifest"]; !ok {
		out["manifest"] = map[string]any{"envs": nil}
	}

	out["hostURL"] = c.settings.HostURL
	if storedHostURL != "" {
		out["hostURL"] = storedHostURL
	}

	writeJSON(ctx, http.StatusOK, out)
}

// redactSettingsBlock clones a settings block map and replaces known secret
// fields with redactedSecretPlaceholder without mutating stored state.
func redactSettingsBlock(block string, v any) any {
	m, ok := v.(map[string]any)
	if !ok {
		return v
	}
	cloned := make(map[string]any, len(m))
	for k, val := range m {
		cloned[k] = val
	}
	switch block {
	case "oidc":
		if cs, ok := cloned["client_secret"].(string); ok && cs != "" {
			cloned["client_secret"] = redactedSecretPlaceholder
		}
	case "s3":
		if sk, ok := cloned["secretKey"].(string); ok && sk != "" {
			cloned["secretKey"] = redactedSecretPlaceholder
		}
	}
	return cloned
}

// --- plugs ---

// PlugSignal is one signal a plug may receive.
type PlugSignal struct {
	Name string `json:"name"`
	Key  string `json:"key"`
}

// PlugsResponse is the plug-list body.
type PlugsResponse struct {
	Plugs   []string     `json:"plugs"`
	Signals []PlugSignal `json:"available_signals"`
}

// availableSignals is a hardcoded list, as in v0.
//
// Note what is missing: the boot and admission signals the plug protocol
// actually defines do not appear. Reproduced as recorded; extending it is a
// wire change.
var availableSignals = []PlugSignal{
	{Name: "Create Project Signal", Key: "project_create"},
	{Name: "Create Resource Signal", Key: "resource_create"},
	{Name: "Create Deployment Signal", Key: "deploy_create"},
	{Name: "Deploy Signal", Key: "deploy"},
}

// GetPlugsHandler lists configured plugs and the signals they may receive.
func (c *Core) GetPlugsHandler(ctx *fasthttp.RequestCtx) {
	sctx, cancel := c.storeCtx()
	defer cancel()

	// make, not var: an instance with no plugs answers [] rather than null.
	plugs := []string{}
	_ = c.store.Begin(sctx, func(tx store.Tx) error {
		s, err := tx.GetSettings()
		if err != nil {
			return nil
		}
		rxs, ok := s.Raw["rxs"].([]any)
		if !ok {
			return nil
		}
		for _, item := range rxs {
			if m, ok := item.(map[string]any); ok {
				if name, ok := m["name"].(string); ok {
					plugs = append(plugs, name)
				}
			}
		}
		return nil
	})

	writeJSON(ctx, http.StatusOK, PlugsResponse{Plugs: plugs, Signals: availableSignals})
}

// --- audit ---

// AuditEventResponse is one audit entry on the wire.
type AuditEventResponse struct {
	Timestamp time.Time      `json:"timestamp"`
	Username  string         `json:"username"`
	Namespace string         `json:"namespace,omitempty"`
	App       string         `json:"app,omitempty"`
	Action    string         `json:"action"`
	Details   map[string]any `json:"details,omitempty"`
}

// DefaultAuditLimit is how many events are returned without an explicit n.
const DefaultAuditLimit = 10

// GetAuditHandler returns the audit trail, newest first.
//
// Deliberately NOT covered by a conformance vector: the trail accumulates
// across every run against an instance, so a recording carries entries from
// captures that came before it and no fresh replay can reproduce them.
func (c *Core) GetAuditHandler(ctx *fasthttp.RequestCtx) {
	n := DefaultAuditLimit
	if raw := string(ctx.QueryArgs().Peek("n")); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil && parsed > 0 {
			n = parsed
		}
	}

	sctx, cancel := c.storeCtx()
	defer cancel()

	var events []store.AuditEvent
	err := c.store.Begin(sctx, func(tx store.Tx) error {
		var err error
		events, err = tx.ListAudit(n)
		return err
	})
	if err != nil {
		c.fail(ctx, http.StatusInternalServerError, err.Error())
		return
	}

	out := make([]AuditEventResponse, 0, len(events))
	for _, e := range events {
		out = append(out, AuditEventResponse{
			Timestamp: e.Timestamp,
			Username:  e.Username,
			Namespace: e.Namespace,
			App:       e.App,
			Action:    e.Action,
			Details:   e.Details,
		})
	}

	writeJSON(ctx, http.StatusOK, out)
}
