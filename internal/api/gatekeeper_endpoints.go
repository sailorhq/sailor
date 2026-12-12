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
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/dop251/goja"
	"github.com/sailorhq/sailor/internal/store"
	"github.com/valyala/fasthttp"
)

// GetGatekeeperScriptHandler returns a resource's script as raw text.
//
// A resource with no script answers 404 with NO BODY. That is not an
// oversight: pkg/core/v1.GetGatekeeperScript maps the 404 to ("", nil) and
// the console falls back to a default script, so both treat it as "not
// configured yet" rather than as a failure. Adding a helpful body here would
// keep the status code and still break them.
func (c *Core) GetGatekeeperScriptHandler(ctx *fasthttp.RequestCtx) {
	p := extractParams(ctx)
	if !c.requireResourceParams(ctx, p) {
		return
	}

	sctx, cancel := c.storeCtx()
	defer cancel()

	var script string
	err := c.store.Begin(sctx, func(tx store.Tx) error {
		r, err := tx.GetResource(p.ProjectKey, p.ResourceName)
		if err != nil {
			return err
		}
		script = r.GatekeeperScript
		return nil
	})
	if err != nil || script == "" {
		ctx.SetStatusCode(http.StatusNotFound)
		return
	}

	// Raw text, byte-identical to what was stored. The CLI writes this
	// straight to a file.
	ctx.SetStatusCode(http.StatusOK)
	ctx.SetBodyString(script)
}

// UpdateGatekeeperScriptHandler saves a script, pushing the previous one into
// history.
//
// The script arrives as the ENTIRE request body, not wrapped in JSON.
func (c *Core) UpdateGatekeeperScriptHandler(ctx *fasthttp.RequestCtx) {
	p := extractParams(ctx)
	if !c.requireResourceParams(ctx, p) {
		return
	}

	script := string(p.Body)

	// Refuse a script that cannot compile, at save time rather than at deploy
	// time. Storing one would turn every later deployment of this resource
	// into a confusing failure far from the change that caused it.
	if strings.TrimSpace(script) != "" {
		if _, err := goja.Compile("gatekeeper.js", script, false); err != nil {
			c.fail(ctx, http.StatusBadRequest,
				fmt.Sprintf("gatekeeper script has a syntax error: %s", err.Error()))
			return
		}
	}

	sctx, cancel := c.storeCtx()
	defer cancel()

	err := c.store.Begin(sctx, func(tx store.Tx) error {
		r, err := tx.GetResource(p.ProjectKey, p.ResourceName)
		if err != nil {
			return err
		}

		// History holds SUPERSEDED scripts, so the first save records
		// nothing — there was none to preserve — and the live script is never
		// duplicated into its own history.
		if prev := strings.TrimSpace(r.GatekeeperScript); prev != "" {
			if err := tx.AppendGatekeeperHistory(p.ProjectKey, p.ResourceName,
				store.GatekeeperHistoryEntry{
					Script:    r.GatekeeperScript,
					UpdatedBy: actorFrom(ctx),
				}); err != nil {
				return err
			}
		}

		r.GatekeeperScript = script
		if err := tx.PutResource(p.ProjectKey, r); err != nil {
			return err
		}

		return tx.AppendAudit(store.AuditEvent{
			Timestamp: time.Now(), Username: actorFrom(ctx), Namespace: p.Ns, App: p.App,
			Action:  "update_gatekeeper_script",
			Details: map[string]any{"resource": p.ResourceName},
		})
	})
	if err != nil {
		c.fail(ctx, http.StatusInternalServerError, err.Error())
		return
	}

	c.ok(ctx)
}

// GatekeeperScriptHistoryEntry is one superseded script on the wire.
type GatekeeperScriptHistoryEntry struct {
	Script    string `json:"script"`
	UpdatedBy string `json:"updated_by"`
	UpdatedAt string `json:"updated_at"`
}

// GetGatekeeperScriptHistoryHandler lists superseded scripts, newest first.
func (c *Core) GetGatekeeperScriptHistoryHandler(ctx *fasthttp.RequestCtx) {
	p := extractParams(ctx)
	if !c.requireResourceParams(ctx, p) {
		return
	}

	sctx, cancel := c.storeCtx()
	defer cancel()

	var entries []store.GatekeeperHistoryEntry
	err := c.store.Begin(sctx, func(tx store.Tx) error {
		var err error
		entries, err = tx.ListGatekeeperHistory(p.ProjectKey, p.ResourceName)
		return err
	})
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		c.fail(ctx, http.StatusInternalServerError, err.Error())
		return
	}

	// Built with make rather than var, so an empty history marshals as [] and
	// not null. The CLI ranges over this value directly.
	out := make([]GatekeeperScriptHistoryEntry, 0, len(entries))
	for _, e := range entries {
		out = append(out, GatekeeperScriptHistoryEntry{
			Script:    e.Script,
			UpdatedBy: e.UpdatedBy,
			UpdatedAt: formatTime(e.UpdatedAt),
		})
	}

	writeJSON(ctx, http.StatusOK, out)
}

// TestGatekeeperScriptRequest is the dry-run body.
type TestGatekeeperScriptRequest struct {
	Script     string         `json:"script"`
	SampleData map[string]any `json:"sample_data"`
}

// TestGatekeeperScriptResult is the dry-run result.
//
// Passed and Messages describe the DATA's outcome; Error describes the
// SCRIPT's. They are separate fields because they send the author to
// different places: a failed assertion means fix the config, a thrown
// exception means fix the script.
type TestGatekeeperScriptResult struct {
	Passed   bool                `json:"passed"`
	Messages []GatekeeperMessage `json:"messages,omitempty"`
	Error    string              `json:"error,omitempty"`
}

// TestGatekeeperScriptHandler dry-runs a script against sample data.
//
// Always answers 200. A non-200 is reserved for a malformed REQUEST: the
// dry-run's own pass/fail travels in the body, so a v1 that returned 400 on a
// failed assertion would make the CLI report a transport error instead of
// showing the user their result.
//
// Side-effect free by construction — nothing here touches the store.
func (c *Core) TestGatekeeperScriptHandler(ctx *fasthttp.RequestCtx) {
	p := extractParams(ctx)
	if !c.requireResourceParams(ctx, p) {
		return
	}

	var req TestGatekeeperScriptRequest
	if err := json.Unmarshal(p.Body, &req); err != nil {
		c.fail(ctx, http.StatusBadRequest, err.Error())
		return
	}

	sample := req.SampleData
	if sample == nil {
		sample = map[string]any{}
	}

	messages, err := runGatekeeper(req.Script, sample)
	if err != nil {
		writeJSON(ctx, http.StatusOK, TestGatekeeperScriptResult{
			Passed: false,
			Error:  err.Error(),
		})
		return
	}

	blocking, _ := splitGatekeeperMessages(messages)
	writeJSON(ctx, http.StatusOK, TestGatekeeperScriptResult{
		Passed:   len(blocking) == 0,
		Messages: messages,
	})
}
