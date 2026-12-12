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
	"net/http"
	"time"

	"github.com/sailorhq/sailor/internal/store"
	"github.com/valyala/fasthttp"
)

// GetResourceSettingHandler returns a resource's setting block.
//
// Signals (per-plug signal suppression) is served here but is not yet
// INTERPRETED anywhere in v1 — wiring it into the publish fan-out is later
// work. This handler's job is wire fidelity: return exactly what was last
// written, the way GET /setting reproduces instance-setting blocks v1 does
// not model either.
func (c *Core) GetResourceSettingHandler(ctx *fasthttp.RequestCtx) {
	p := extractParams(ctx)
	if !c.requireResourceParams(ctx, p) {
		return
	}

	sctx, cancel := c.storeCtx()
	defer cancel()

	var r store.Resource
	err := c.store.Begin(sctx, func(tx store.Tx) error {
		var err error
		r, err = tx.GetResource(p.ProjectKey, p.ResourceName)
		return err
	})
	if err != nil {
		c.fail(ctx, http.StatusInternalServerError, err.Error())
		return
	}

	// SettingRaw is an object (`{"lang":...,"signals":...}`) by construction —
	// the store defaults it to "{}" and never serves anything else — so
	// splicing "encrypted" in as a sibling key reproduces v0's
	// GetResourceSettingResponse (the embedded ResourceSetting plus
	// Encrypted) without this package decoding and re-typing a block it does
	// not otherwise interpret.
	var out map[string]json.RawMessage
	if err := json.Unmarshal([]byte(r.SettingRaw), &out); err != nil {
		// Only reachable if something wrote a non-object into the column
		// directly; every writer in this package goes through
		// json.Marshal first.
		c.fail(ctx, http.StatusInternalServerError, "stored setting is not valid JSON")
		return
	}
	encrypted, _ := json.Marshal(r.Encrypted)
	out["encrypted"] = encrypted

	ctx.Response.Header.Set("Content-Type", "application/json")
	writeJSON(ctx, http.StatusOK, out)
}

// UpdateResourceSettingHandler replaces a resource's setting block.
//
// The body is stored VERBATIM rather than decoded into a typed struct and
// re-marshalled: a future Signals shape this package does not yet know about
// must round-trip unchanged, the same reasoning GET /setting's Raw field
// follows for instance settings.
func (c *Core) UpdateResourceSettingHandler(ctx *fasthttp.RequestCtx) {
	p := extractParams(ctx)
	if !c.requireResourceParams(ctx, p) {
		return
	}

	var probe map[string]any
	if err := json.Unmarshal(p.Body, &probe); err != nil {
		c.fail(ctx, http.StatusInternalServerError, err.Error())
		return
	}

	sctx, cancel := c.storeCtx()
	defer cancel()

	err := c.store.Begin(sctx, func(tx store.Tx) error {
		r, err := tx.GetResource(p.ProjectKey, p.ResourceName)
		if err != nil {
			return err
		}
		r.SettingRaw = string(p.Body)
		if err := tx.PutResource(p.ProjectKey, r); err != nil {
			return err
		}

		return tx.AppendAudit(store.AuditEvent{
			Timestamp: time.Now(), Username: actorFrom(ctx), Namespace: p.Ns, App: p.App,
			Action:  "update_resource_setting",
			Details: map[string]any{"resource": p.ResourceName},
		})
	})
	if err != nil {
		c.fail(ctx, http.StatusInternalServerError, err.Error())
		return
	}

	c.ok(ctx)
}
