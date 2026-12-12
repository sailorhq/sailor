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

// Package api is Sailor's v1 HTTP surface.
//
// It reproduces v0's wire behaviour exactly — the conformance vectors in
// conformance/vectors are the specification — while holding none of v0's
// storage assumptions. Where v0's handlers opened bbolt transactions inline
// and reached into buckets, these take a store.Store and compose domain
// operations from internal/deploy.
//
// It lives alongside cmd/sailor/handlers rather than replacing it, so v0
// stays runnable and its test suite stays green as a reference until cutover.
package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/sailorhq/sailor/internal/contract"
	"github.com/sailorhq/sailor/internal/signal"
	"github.com/sailorhq/sailor/internal/store"
	"github.com/valyala/fasthttp"
	"go.uber.org/zap"
)

// DefaultStoreTimeout bounds every storage call a handler makes.
//
// v0 passed context.TODO() into storage and plug calls alike, so a slow
// dependency could hold a request — and, in FireDeploy's case, a write
// transaction — open indefinitely. Every context in v1 has a deadline.
const DefaultStoreTimeout = 10 * time.Second

// Core holds the dependencies every handler needs.
//
// Note what is absent: there is no map of open database handles. v0's
// SailorCore carried `dbconns map[string]*bolt.DB`, mutated at request time by
// CreateProjectHandler while every other handler read it concurrently — an
// unsynchronised map write that Go's runtime turns into an unrecoverable
// `fatal error: concurrent map writes`. A single Store with its own
// concurrency contract removes that class of failure entirely.
type Core struct {
	store store.Store
	log   *zap.Logger

	// settings are the instance-wide values authentication depends on.
	settings Settings

	// version is the server build, reported by the manifest the CLI's
	// version gate reads.
	version string

	// storeTimeout bounds each storage call. Overridable in tests.
	storeTimeout time.Duration

	// plugs is nil until WithPlugManager is called. A nil PlugManager is a
	// legitimate, fully-supported state -- publish.Plan treats it as "zero
	// plugs configured" and the whole publish pipeline becomes a no-op,
	// which is the state every existing conformance vector and handler test
	// runs in today.
	plugs *signal.PlugManager
}

// WithSettings injects the instance settings.
func (c *Core) WithSettings(s Settings) *Core {
	c.settings = s
	return c
}

// WithPlugManager wires in the plug fan-out. Omitted, DeployResourceHandler's
// publish pipeline runs with zero plugs -- Activate and Gatekeeper still run
// exactly as before.
func (c *Core) WithPlugManager(p *signal.PlugManager) *Core {
	c.plugs = p
	return c
}

// storeCtx returns a bounded context for a storage call.
//
// Deliberately NOT derived from the fasthttp.RequestCtx. RequestCtx satisfies
// context.Context, but its Done() panics outright when the context was not
// created by a running server — which is true of every hand-built context in
// a handler test, and is a trap waiting for any code path that inspects
// cancellation. Handlers get a plain bounded context instead.
func (c *Core) storeCtx() (context.Context, context.CancelFunc) {
	d := c.storeTimeout
	if d <= 0 {
		d = DefaultStoreTimeout
	}
	return context.WithTimeout(context.Background(), d)
}

// New builds a Core.
func New(s store.Store, log *zap.Logger) *Core {
	if log == nil {
		log = zap.NewNop()
	}
	return &Core{store: s, log: log, storeTimeout: DefaultStoreTimeout}
}

// Store exposes the underlying store. Used by the test harness to seed state
// without going through handlers.
func (c *Core) Store() store.Store { return c.store }

// ResponseMessage is the universal envelope.
//
// Every non-200 in this API carries it, and every client parses it
// unconditionally — pkg/core/v1.serverMessageToErr and the console's
// `data.message` both do so with no fallback, so a body that is not this
// shape surfaces a raw JSON-unmarshal error to the user instead of the
// server's intended message.
type ResponseMessage struct {
	Message string `json:"message"`
}

// params carries the pieces of a request path the handlers share.
type params struct {
	Ns           string
	App          string
	ResourceName string
	ProjectKey   store.ProjectKey
	Body         []byte
}

func extractParams(ctx *fasthttp.RequestCtx) params {
	p := params{Body: ctx.Request.Body()}

	if ns, ok := ctx.UserValue("namespace").(string); ok {
		p.Ns = ns
	}
	if app, ok := ctx.UserValue("app").(string); ok {
		p.App = app
	}
	if name, ok := ctx.UserValue("name").(string); ok {
		p.ResourceName = name
	}

	if p.Ns != "" && p.App != "" {
		p.ProjectKey = store.NewProjectKey(p.Ns, p.App)
	} else if pk, ok := ctx.UserValue("projectKey").(string); ok && pk != "" {
		// Routes taking a single combined {projectKey} segment do not populate
		// namespace/app separately, so split it back out: the allowed_apps
		// check needs Ns, and without it a wildcard grant like "payments-*"
		// cannot match a project key that joins ns and app with "_".
		//
		// Namespace and app names are validated as [a-z0-9-]+ — no
		// underscores — so the "_" separator is unambiguous.
		p.ProjectKey = store.ProjectKey(pk)
		if ns, app, found := strings.Cut(pk, "_"); found {
			p.Ns, p.App = ns, app
		}
	}

	return p
}

// ok writes a 200 with the standard ok envelope.
func (c *Core) ok(ctx *fasthttp.RequestCtx) {
	writeJSON(ctx, http.StatusOK, ResponseMessage{Message: "ok"})
}

// fail writes the standard error envelope with a status.
func (c *Core) fail(ctx *fasthttp.RequestCtx, status int, msg string) {
	writeJSON(ctx, status, ResponseMessage{Message: msg})
}

// writeJSON encodes v with json.Encoder, which appends a trailing newline.
//
// That newline is not incidental: every JSON response v0 produced went
// through enc.Encode and therefore carries it, and the conformance vectors
// record those bytes exactly. Switching to json.Marshal here would drop it and
// fail every exact_bytes comparison.
func writeJSON(ctx *fasthttp.RequestCtx, status int, v any) {
	ctx.SetStatusCode(status)
	enc := json.NewEncoder(ctx)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

// requireResourceParams rejects a request missing ns, app or resource name,
// returning false when it has already written the response.
func (c *Core) requireResourceParams(ctx *fasthttp.RequestCtx, p params) bool {
	if p.Ns == "" || p.App == "" || p.ResourceName == "" {
		c.fail(ctx, http.StatusBadRequest, contract.MsgEmptyParams)
		return false
	}
	return true
}
