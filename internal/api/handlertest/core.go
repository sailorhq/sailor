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

// Package handlertest is the fixture for v1 handler tests.
//
// It replaces v0's newLifecycleTestCore, which opened real temp-file bbolt
// databases with a comment explaining why storage was NOT mocked: "the
// correctness being tested is precisely how these handlers read/write that
// storage." That instinct is right and is preserved here — the handlers run
// against a real store.Store, not a stub. What changed is which store: an
// in-memory one that has passed, assertion for assertion, the same
// storetest.Run contract the Postgres store must pass.
//
// The seeding helpers deliberately bypass the handlers. A test about reading
// should not be able to fail because writing is broken.
package handlertest

import (
	"context"
	"crypto/sha256"
	"strconv"
	"testing"
	"time"

	"github.com/sailorhq/sailor/internal/api"
	"github.com/sailorhq/sailor/internal/deploy"
	"github.com/sailorhq/sailor/internal/signal"
	"github.com/sailorhq/sailor/internal/store"
	"github.com/sailorhq/sailor/internal/store/memstore"
	"github.com/sailorhq/sailor/pkg/vault"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
	"go.uber.org/zap/zaptest"
)

// TestCore is a Core plus the fixtures a handler test needs.
type TestCore struct {
	*api.Core

	Store store.Store
	Ns    string
	App   string

	auditSeq int
}

// Option configures NewCore.
type Option func(*config)

type config struct {
	ns, app  string
	projects [][2]string
	version  string
	plugs    *signal.PlugManager
}

// WithPlugManager wires a loaded PlugManager into the Core under test.
// Omitted, DeployResourceHandler's publish pipeline runs with zero plugs.
func WithPlugManager(m *signal.PlugManager) Option {
	return func(c *config) { c.plugs = m }
}

// WithProject pre-creates a project. The FIRST one becomes the default that
// Key() and the resource helpers address; later ones accumulate, so a test
// can set up several.
func WithProject(ns, app string) Option {
	return func(c *config) {
		if len(c.projects) == 0 {
			c.ns, c.app = ns, app
		}
		c.projects = append(c.projects, [2]string{ns, app})
	}
}

// NewCore builds a Core backed by a fresh in-memory store.
func NewCore(t *testing.T, opts ...Option) *TestCore {
	t.Helper()

	cfg := config{}
	for _, o := range opts {
		o(&cfg)
	}

	s := memstore.New()
	t.Cleanup(func() { _ = s.Close() })

	tc := &TestCore{
		Core: api.New(s, zaptest.NewLogger(t)).WithSettings(api.Settings{
			MasterKey:  TestMasterKey(),
			InstanceID: TestInstanceID,
			HostURL:    TestHostURL,
		}).WithVersion(cfg.version).WithPlugManager(cfg.plugs),
		Store: s,
		Ns:    cfg.ns,
		App:   cfg.app,
	}

	for _, p := range cfg.projects {
		ns, app := p[0], p[1]
		require.NoError(t, s.Begin(context.Background(), func(tx store.Tx) error {
			return tx.CreateProject(store.Project{Ns: ns, App: app})
		}))
	}

	return tc
}

// CreateResourceHandler and friends are promoted from the embedded Core, so
// a test calls c.CreateResourceHandler(ctx) exactly as v0's tests called
// sc.CreateResourceHandler(ctx). Keeping that shape is what lets v0's
// behaviour spec port with no edits to test bodies.

// Key is the fixture project's key.
func (c *TestCore) Key() store.ProjectKey { return store.NewProjectKey(c.Ns, c.App) }

// DefaultTestPrincipal returns a full-privilege human principal attached to
// direct handler test contexts by default so handler tests focus on handler
// logic unless they explicitly override the principal to test RBAC denials.
func DefaultTestPrincipal() *api.AuthPrincipal {
	return &api.AuthPrincipal{
		TokenID: "test-tok",
		Kind:    store.AuthTokenUser,
		Email:   "tester@sailor.local",
		Roles:   []string{api.RoleAdmin, api.RoleUser},
		Permissions: []string{
			api.PermSuperAdmin,
			api.PermCreateProject,
			api.PermCreateResource,
			api.PermCreateDeployment,
			api.PermViewDeploy,
			api.PermDeploy,
			api.PermViewSetting,
			api.PermEditSetting,
			api.PermViewGatekeeper,
			api.PermEditGatekeeper,
			api.PermEditSignal,
			api.PermCreateEncrypted,
			api.PermDeployEncrypted,
			api.PermViewEncrypted,
		},
		AllowedApps: []string{"*"},
	}
}

// Ctx builds a fasthttp request context with the path values the router would
// have set and a default authenticated principal.
func (c *TestCore) Ctx(t *testing.T, method, ns, app, name string, body []byte) *fasthttp.RequestCtx {
	t.Helper()

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod(method)
	if body != nil {
		ctx.Request.SetBody(body)
	}
	ctx.SetUserValue("namespace", ns)
	ctx.SetUserValue("app", app)
	ctx.SetUserValue("name", name)
	ctx.SetUserValue(api.PrincipalUserValue, DefaultTestPrincipal())
	return ctx
}

// CtxWithPrincipal builds a resource request context with a specific principal.
func (c *TestCore) CtxWithPrincipal(t *testing.T, method, ns, app, name string, body []byte, p *api.AuthPrincipal) *fasthttp.RequestCtx {
	t.Helper()
	ctx := c.Ctx(t, method, ns, app, name, body)
	ctx.SetUserValue(api.PrincipalUserValue, p)
	return ctx
}

// --- seeding ---

// SeedResource creates a resource with the default json lang.
func (c *TestCore) SeedResource(t *testing.T, name string, encrypted bool) {
	t.Helper()
	c.seedResource(t, store.Resource{Name: name, Encrypted: encrypted, Lang: "json"})
}

// SeedResourceWithLang creates a resource with an explicit lang.
func (c *TestCore) SeedResourceWithLang(t *testing.T, name, lang string) {
	t.Helper()
	c.seedResource(t, store.Resource{Name: name, Lang: lang})
}

func (c *TestCore) seedResource(t *testing.T, r store.Resource) {
	t.Helper()
	require.NoError(t, c.Store.Begin(context.Background(), func(tx store.Tx) error {
		return tx.CreateResource(c.Key(), r)
	}))
}

// SeedRelease appends a version. expectedLatest is the optimistic-concurrency
// value, 0 for the first release.
func (c *TestCore) SeedRelease(t *testing.T, name string, expectedLatest uint32, content string) store.Release {
	t.Helper()
	var out store.Release
	require.NoError(t, c.Store.Begin(context.Background(), func(tx store.Tx) error {
		var err error
		out, err = tx.CreateRelease(c.Key(), name, expectedLatest, store.Release{
			Description: "seeded",
			Content:     []byte(content),
			CreatedBy:   "fixture@sailor.local",
		})
		return err
	}))
	return out
}

// Activate publishes a version through the real domain logic, so a fixture
// cannot set up state the production path could never produce.
func (c *TestCore) Activate(t *testing.T, name string, version uint32) deploy.Result {
	t.Helper()
	var out deploy.Result
	require.NoError(t, c.Store.Begin(context.Background(), func(tx store.Tx) error {
		var err error
		out, err = deploy.Activate(tx, c.Key(), name, version, "fixture@sailor.local")
		return err
	}))
	return out
}

// SeedDeployedResource is the common case: a resource with one version, live.
func (c *TestCore) SeedDeployedResource(t *testing.T, name, content string) {
	t.Helper()
	c.SeedResource(t, name, false)
	c.SeedRelease(t, name, 0, content)
	c.Activate(t, name, 1)
}

// ActiveVersion reads the live version.
func (c *TestCore) ActiveVersion(t *testing.T, name string) uint32 {
	t.Helper()
	var v uint32
	require.NoError(t, c.Store.Begin(context.Background(), func(tx store.Tx) error {
		var err error
		v, err = tx.ActiveVersion(c.Key(), name)
		return err
	}))
	return v
}

// LatestVersion reads the highest version.
func (c *TestCore) LatestVersion(t *testing.T, name string) uint32 {
	t.Helper()
	var v uint32
	require.NoError(t, c.Store.Begin(context.Background(), func(tx store.Tx) error {
		var err error
		v, err = tx.LatestVersion(c.Key(), name)
		return err
	}))
	return v
}

// SeedGatekeeperScript attaches a script to an existing resource.
//
// Set directly rather than through the update endpoint, so a test about
// validation behaviour cannot fail because script storage is broken.
func (c *TestCore) SeedGatekeeperScript(t *testing.T, name, script string) {
	t.Helper()
	require.NoError(t, c.Store.Begin(context.Background(), func(tx store.Tx) error {
		r, err := tx.GetResource(c.Key(), name)
		if err != nil {
			return err
		}
		r.GatekeeperScript = script
		return tx.PutResource(c.Key(), r)
	}))
}

// Test instance settings. Deterministic 32-byte master key for unit tests.
const (
	TestInstanceID = "inst-test-0001"
	TestHostURL    = "sailor.example.com"
)

// TestMasterKey returns a deterministic 32-byte master key for tests.
func TestMasterKey() []byte {
	k := make([]byte, 32)
	for i := range k {
		k[i] = byte(i + 1)
	}
	return k
}

// CtxProject builds a context for a project-scoped route, which addresses
// {namespace}/{app} with no resource name.
func (c *TestCore) CtxProject(t *testing.T, method, ns, app string, body []byte) *fasthttp.RequestCtx {
	t.Helper()

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod(method)
	if body != nil {
		ctx.Request.SetBody(body)
	}
	ctx.SetUserValue("namespace", ns)
	ctx.SetUserValue("app", app)
	ctx.SetUserValue(api.PrincipalUserValue, DefaultTestPrincipal())
	return ctx
}

// CtxProjectKey builds a context for the one route that takes the COMBINED
// {projectKey} segment rather than {ns}/{app}.
func (c *TestCore) CtxProjectKey(t *testing.T, method, projectKey string) *fasthttp.RequestCtx {
	t.Helper()

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod(method)
	ctx.SetUserValue("projectKey", projectKey)
	ctx.SetUserValue(api.PrincipalUserValue, DefaultTestPrincipal())
	return ctx
}

// CtxAppToken builds a context for the token-revocation route.
func (c *TestCore) CtxAppToken(t *testing.T, ns, app, id string) *fasthttp.RequestCtx {
	t.Helper()

	ctx := c.CtxProject(t, "DELETE", ns, app, nil)
	ctx.SetUserValue("id", id)
	return ctx
}

// WithVersion sets the server build version the manifest reports.
func WithVersion(v string) Option {
	return func(c *config) { c.version = v }
}

// CtxWithAuthPrincipal builds a GET context carrying an explicit *api.AuthPrincipal.
func (c *TestCore) CtxWithAuthPrincipal(t *testing.T, p *api.AuthPrincipal) *fasthttp.RequestCtx {
	t.Helper()

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod("GET")
	ctx.SetUserValue(api.PrincipalUserValue, p)
	return ctx
}

// CtxUser builds a context for a route addressing {user}.
func (c *TestCore) CtxUser(t *testing.T, email string) *fasthttp.RequestCtx {
	t.Helper()

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod("GET")
	ctx.SetUserValue("user", email)
	ctx.SetUserValue(api.PrincipalUserValue, DefaultTestPrincipal())
	return ctx
}

// CtxRBAC builds a context for the RBAC patch route, which names its target
// in a QUERY parameter rather than the path.
func (c *TestCore) CtxRBAC(t *testing.T, email string, body []byte) *fasthttp.RequestCtx {
	t.Helper()

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod("POST")
	ctx.Request.SetBody(body)
	ctx.Request.SetRequestURI("/api/v1/auth/rbac?user=" + email)
	ctx.SetUserValue(api.PrincipalUserValue, DefaultTestPrincipal())
	return ctx
}

// CtxAudit builds a context for the audit route.
func (c *TestCore) CtxAudit(t *testing.T, n int) *fasthttp.RequestCtx {
	t.Helper()

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod("GET")
	ctx.Request.SetRequestURI("/api/v1/audit?n=" + strconv.Itoa(n))
	ctx.SetUserValue(api.PrincipalUserValue, DefaultTestPrincipal())
	return ctx
}

// SeedUser creates a user with an Argon2id-hashed password ("seeded").
func (c *TestCore) SeedUser(t *testing.T, email string, roles, perms, apps []string) {
	t.Helper()
	hash, err := vault.HashPassword("seeded")
	require.NoError(t, err)
	require.NoError(t, c.Store.Begin(context.Background(), func(tx store.Tx) error {
		return tx.PutUser(store.User{
			Email:          email,
			Username:       email,
			PasswordArgon2: hash,
			Roles:          roles,
			Permissions:    perms,
			AllowedApps:    apps,
		})
	}))
}

// SeedLegacySHA256User creates a user with only a legacy unsalted SHA-256
// password hash, for testing transparent first-login Argon2id upgrades.
func (c *TestCore) SeedLegacySHA256User(t *testing.T, email, password string, roles, perms, apps []string) {
	t.Helper()
	require.NoError(t, c.Store.Begin(context.Background(), func(tx store.Tx) error {
		return tx.PutUser(store.User{
			Email:        email,
			Username:     email,
			PasswordHash: sha256.Sum256([]byte(password)),
			Roles:        roles,
			Permissions:  perms,
			AllowedApps:  apps,
		})
	}))
}

// SeedUserToken mints and persists an opaque user token in auth_token.
func (c *TestCore) SeedUserToken(t *testing.T, email string, expiresAt time.Time) (id, raw string) {
	t.Helper()
	raw, hash, err := api.GenerateOpaqueToken(api.TokenPrefixUser)
	require.NoError(t, err)
	id = "usrtok-" + hash[:16]
	require.NoError(t, c.Store.Begin(context.Background(), func(tx store.Tx) error {
		return tx.PutAuthToken(store.AuthToken{
			ID:        id,
			TokenHash: hash,
			Kind:      store.AuthTokenUser,
			UserEmail: email,
			CreatedAt: time.Now().UTC(),
			ExpiresAt: expiresAt,
		})
	}))
	return id, raw
}

// SeedAppToken mints and persists an opaque project-scoped app token.
func (c *TestCore) SeedAppToken(t *testing.T, key store.ProjectKey, expiresAt time.Time) (id, raw string) {
	t.Helper()
	raw, hash, err := api.GenerateOpaqueToken(api.TokenPrefixApp)
	require.NoError(t, err)
	id = "apptok-" + hash[:16]
	now := time.Now().UTC()
	require.NoError(t, c.Store.Begin(context.Background(), func(tx store.Tx) error {
		if err := tx.PutAuthToken(store.AuthToken{
			ID:         id,
			TokenHash:  hash,
			Kind:       store.AuthTokenApp,
			ProjectKey: key,
			CreatedAt:  now,
			ExpiresAt:  expiresAt,
		}); err != nil {
			return err
		}
		return tx.PutAppToken(key, store.AppToken{
			ID:        id,
			TokenHash: hash,
			CreatedAt: now,
			ExpiresAt: expiresAt,
		})
	}))
	return id, raw
}

// ReadUser reads a user back.
func (c *TestCore) ReadUser(t *testing.T, email string) store.User {
	t.Helper()
	var u store.User
	require.NoError(t, c.Store.Begin(context.Background(), func(tx store.Tx) error {
		var err error
		u, err = tx.GetUser(email)
		return err
	}))
	return u
}

// SeedSettings writes the instance settings directly.
func (c *TestCore) SeedSettings(t *testing.T, s store.InstanceSettings) {
	t.Helper()
	require.NoError(t, c.Store.Begin(context.Background(), func(tx store.Tx) error {
		return tx.PutSettings(s)
	}))
}

// ReadSettings reads the instance settings back.
func (c *TestCore) ReadSettings(t *testing.T) store.InstanceSettings {
	t.Helper()
	var s store.InstanceSettings
	require.NoError(t, c.Store.Begin(context.Background(), func(tx store.Tx) error {
		var err error
		s, err = tx.GetSettings()
		return err
	}))
	return s
}

// SeedAudit appends an audit event with an increasing timestamp.
func (c *TestCore) SeedAudit(t *testing.T, action string) {
	t.Helper()
	c.auditSeq++
	c.SeedAuditAt(t, action, time.Duration(c.auditSeq)*time.Minute)
}

// SeedAuditAt appends an audit event at a fixed offset, so two events can be
// placed in the SAME instant deliberately.
func (c *TestCore) SeedAuditAt(t *testing.T, action string, offset time.Duration) {
	t.Helper()
	base := time.Date(2026, 10, 22, 12, 0, 0, 0, time.UTC)
	require.NoError(t, c.Store.Begin(context.Background(), func(tx store.Tx) error {
		return tx.AppendAudit(store.AuditEvent{
			Timestamp: base.Add(offset),
			Username:  "fixture@sailor.local",
			Action:    action,
		})
	}))
}
