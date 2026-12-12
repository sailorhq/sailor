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
	"strconv"
	"strings"
	"time"

	"github.com/sailorhq/sailor/internal/contract"
	"github.com/sailorhq/sailor/internal/deploy"
	"github.com/sailorhq/sailor/internal/publish"
	"github.com/sailorhq/sailor/internal/publishstatus"
	"github.com/sailorhq/sailor/internal/store"
	"github.com/sailorhq/sailor/pkg/vault"
	"github.com/valyala/fasthttp"
	"go.uber.org/zap"
)

// CreateResourceRequest is the create-resource body.
//
// The CLI and the console send DIFFERENT shapes to this endpoint — the CLI
// sends {encrypted, setting:{lang, signals}} and the console sends
// {gatekeeper_script, encrypted} — so every field is optional and absent ones
// take their defaults. Tightening this would break one client or the other.
type CreateResourceRequest struct {
	GatekeeperScript string           `json:"gatekeeper_script"`
	Encrypted        bool             `json:"encrypted"`
	Setting          *ResourceSetting `json:"setting"`
}

// ResourceSetting is the per-resource settings block.
type ResourceSetting struct {
	Lang    string         `json:"lang"`
	Signals map[string]any `json:"signals"`
}

// CreateResourceHandler creates a resource.
func (c *Core) CreateResourceHandler(ctx *fasthttp.RequestCtx) {
	p := extractParams(ctx)
	if !c.requireResourceParams(ctx, p) {
		return
	}

	var req CreateResourceRequest
	if err := json.Unmarshal(p.Body, &req); err != nil {
		c.fail(ctx, http.StatusInternalServerError, err.Error())
		return
	}

	if req.Encrypted && !hasPermission(ctx, PermCreateEncrypted, PermSuperAdmin) {
		c.fail(ctx, http.StatusForbidden, contract.MsgInsufficientPerms)
		return
	}

	// v0 defaults the WHOLE setting block to {lang:"json", signals:nil} only
	// when the caller omits "setting" entirely -- not whenever Lang happens
	// to be empty. A caller that sends an explicit but empty lang gets that
	// empty string back later, exactly as v0 would; only a fully absent
	// block is defaulted.
	lang := "json"
	settingToStore := req.Setting
	if settingToStore == nil {
		settingToStore = &ResourceSetting{Lang: "json"}
	} else if settingToStore.Lang != "" {
		lang = settingToStore.Lang
	}

	// Re-marshalled from the typed struct rather than sliced out of the raw
	// body: CreateResourceRequest already decodes exactly the two fields
	// v0's ResourceSetting has, so nothing is lost by going through it, and
	// this stays correct if the console or CLI someday sends additional
	// top-level fields alongside "setting" that this struct is not asked to
	// carry.
	settingRaw := "{}"
	if b, err := json.Marshal(settingToStore); err == nil {
		settingRaw = string(b)
	}

	sctx, cancel := c.storeCtx()
	defer cancel()

	err := c.store.Begin(sctx, func(tx store.Tx) error {
		if err := tx.CreateResource(p.ProjectKey, store.Resource{
			Name:             p.ResourceName,
			Encrypted:        req.Encrypted,
			Lang:             lang,
			GatekeeperScript: req.GatekeeperScript,
			SettingRaw:       settingRaw,
		}); err != nil {
			return err
		}

		return tx.AppendAudit(store.AuditEvent{
			Timestamp: time.Now(), Username: actorFrom(ctx), Namespace: p.Ns, App: p.App,
			Action:  "create_resource",
			Details: map[string]any{"resource": p.ResourceName, "encrypted": req.Encrypted},
		})
	})
	if err != nil {
		c.fail(ctx, http.StatusInternalServerError, err.Error())
		return
	}

	c.ok(ctx)
}

// CreateDeploymentRequest is the create-deployment body.
type CreateDeploymentRequest struct {
	Description string `json:"desc"`
	// Data carries content for an unencrypted resource.
	Data string `json:"data"`
	// SecretData carries a flat map for an encrypted resource. Which of the
	// two is read is decided by the RESOURCE's Encrypted flag, not by which
	// key the client happened to send.
	SecretData   map[string]string `json:"secret_data"`
	LocalVersion int               `json:"local_version"`
	PinVersion   string            `json:"pin_version"`
}

// CreateDeploymentResponse is the success body.
//
// Version is a uint32 and therefore serialises as a JSON NUMBER. The
// deployment LIST endpoint reports versions as strings. That inconsistency is
// v0's and is preserved: the vectors record both shapes and normalising them
// would break whichever client parses the one that changed.
type CreateDeploymentResponse struct {
	Version  uint32   `json:"version"`
	Warnings []string `json:"warnings,omitempty"`
}

// CreateDeploymentHandler appends a new version without publishing it.
func (c *Core) CreateDeploymentHandler(ctx *fasthttp.RequestCtx) {
	p := extractParams(ctx)
	if !c.requireResourceParams(ctx, p) {
		return
	}

	var req CreateDeploymentRequest
	if err := json.Unmarshal(p.Body, &req); err != nil {
		c.fail(ctx, http.StatusInternalServerError, err.Error())
		return
	}

	// Pre-flight rejections, before any storage work. Order matters: v0
	// checks description before data, and the vectors record both messages.
	if req.Description == "" {
		c.fail(ctx, http.StatusBadRequest, contract.MsgDescriptionRequired)
		return
	}
	if req.Data == "" && len(req.SecretData) == 0 {
		c.fail(ctx, http.StatusBadRequest, contract.MsgEmptyData)
		return
	}

	sctx, cancel := c.storeCtx()
	defer cancel()

	var (
		version  uint32
		warnings []string
	)

	err := c.store.Begin(sctx, func(tx store.Tx) error {
		resource, err := tx.GetResource(p.ProjectKey, p.ResourceName)
		if err != nil {
			return err
		}

		if resource.Encrypted {
			if !hasPermission(ctx, PermCreateEncrypted, PermSuperAdmin) {
				return errForbidden
			}
			if len(req.SecretData) == 0 {
				return &validationError{msg: "cannot create deployment with empty secret_data for an encrypted resource"}
			}
		} else if req.Data == "" {
			return &validationError{msg: contract.MsgEmptyData}
		}

		content := []byte(req.Data)

		// Enforced independently of Gatekeeper: a resource that declares a
		// structured lang must actually contain that format.
		if !resource.Encrypted {
			if err := validateStructuredContent(resource.Lang, content); err != nil {
				return &validationError{msg: fmt.Sprintf("content is not valid %s: %s",
					normalizeLang(resource.Lang), err.Error())}
			}
		} else {
			plainJSON, err := json.Marshal(req.SecretData)
			if err != nil {
				return fmt.Errorf("marshalling secret data: %w", err)
			}
			sealed, err := vault.SealScoped(c.settings.MasterKey, SecretScope(p.ProjectKey, p.ResourceName), plainJSON)
			if err != nil {
				return fmt.Errorf("encrypting secret data: %w", err)
			}
			content = sealed
		}

		if blocking, warn, gkErr := c.runResourceGatekeeper(resource, content, req.SecretData); gkErr != nil {
			return gkErr
		} else if len(blocking) > 0 {
			return &validationError{msg: strings.Join(blocking, "; ")}
		} else {
			warnings = warn
		}

		release, err := tx.CreateRelease(p.ProjectKey, p.ResourceName,
			uint32(req.LocalVersion), store.Release{
				Description: req.Description,
				Content:     content,
				CreatedBy:   actorFrom(ctx),
			})
		if err != nil {
			return err
		}
		version = release.Version

		return tx.AppendAudit(store.AuditEvent{
			Timestamp: time.Now(), Username: actorFrom(ctx), Namespace: p.Ns, App: p.App,
			Action: "create_deployment",
			Details: map[string]any{
				"resource": p.ResourceName, "version": version, "description": req.Description,
			},
		})
	})

	if err != nil {
		if errors.Is(err, errForbidden) {
			c.fail(ctx, http.StatusForbidden, contract.MsgInsufficientPerms)
			return
		}
		var verr *validationError
		if errors.As(err, &verr) {
			c.fail(ctx, http.StatusBadRequest, verr.msg)
			return
		}

		// Everything else — including a stale local_version — lands here as a
		// 500 with a generic body. That is v0's behaviour and is preserved by
		// explicit decision: the check returns a plain error rather than a
		// validation error, so it misses the 400 branch and the genuinely
		// useful "current version is N" is discarded. See
		// contract.MsgCreateDeploymentFailed.
		c.log.Error("creating deployment",
			zap.String("project", string(p.ProjectKey)),
			zap.String("resource", p.ResourceName),
			zap.Error(err))
		c.fail(ctx, http.StatusInternalServerError, contract.MsgCreateDeploymentFailed)
		return
	}

	writeJSON(ctx, http.StatusOK, CreateDeploymentResponse{Version: version, Warnings: warnings})
}

// DeployResourceRequest is the activate body.
type DeployResourceRequest struct {
	Version string `json:"version"`
}

// DeployResourceResponse is the activate success body.
type DeployResourceResponse struct {
	Message  string   `json:"message"`
	Warnings []string `json:"warnings,omitempty"`
}

// DeployResourceHandler publishes a version.
//
// Note the status asymmetries, all of them v0's and all recorded in the
// vectors: an ABSENT version is 500 while a NON-NUMERIC one is 400, and the
// generic failure here is 400 carrying the real error text — where
// CreateDeployment's generic failure is 500 carrying a canned message.
func (c *Core) DeployResourceHandler(ctx *fasthttp.RequestCtx) {
	p := extractParams(ctx)
	if !c.requireResourceParams(ctx, p) {
		return
	}

	var req DeployResourceRequest
	if err := json.Unmarshal(p.Body, &req); err != nil {
		c.fail(ctx, http.StatusInternalServerError, err.Error())
		return
	}

	if req.Version == "" {
		c.fail(ctx, http.StatusInternalServerError, contract.MsgVersionRequired)
		return
	}
	target, err := strconv.ParseUint(req.Version, 10, 32)
	if err != nil {
		c.fail(ctx, http.StatusBadRequest, contract.MsgVersionNotANumber)
		return
	}

	sctx, cancel := c.storeCtx()
	defer cancel()

	// READ, pre-write: the content that will become live is always the
	// target version's own content, regardless of whether Activate below
	// resolves to a forward promotion or a rollback (see internal/deploy's
	// package doc) -- so the publish plan can run on it before any write
	// transaction opens, and a required plug's rejection costs nothing to
	// abort.
	var resource store.Resource
	var planContent []byte
	err = c.store.Begin(sctx, func(tx store.Tx) error {
		var err error
		resource, err = tx.GetResource(p.ProjectKey, p.ResourceName)
		if err != nil {
			return err
		}
		release, err := tx.GetRelease(p.ProjectKey, p.ResourceName, uint32(target))
		if err != nil {
			return err
		}
		planContent = release.Content
		return nil
	})
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			// v0 surfaces the underlying text here rather than a canned one.
			c.fail(ctx, http.StatusBadRequest,
				fmt.Sprintf(contract.MsgNoDeploymentWithVersionFmt, req.Version))
			return
		}
		c.fail(ctx, http.StatusBadRequest, err.Error())
		return
	}

	// DECRYPT: plugs receive plaintext, never ciphertext -- "Sailor decrypts,
	// not the plug" (see internal/publish.Decrypt). Encrypted deploys also
	// require explicit deploy_encrypted (or super:*) permission.
	plainContent := planContent
	var secretData map[string]string
	if resource.Encrypted {
		if !hasPermission(ctx, PermDeployEncrypted, PermSuperAdmin) {
			c.fail(ctx, http.StatusForbidden, contract.MsgInsufficientPerms)
			return
		}
		plainContent, err = publish.Decrypt(planContent, c.settings.MasterKey, SecretScope(p.ProjectKey, p.ResourceName))
		if err != nil {
			c.log.Error("decrypting resource for publish",
				zap.String("resource", p.ResourceName), zap.Error(err))
			c.fail(ctx, http.StatusInternalServerError, err.Error())
			return
		}
		if err := json.Unmarshal(plainContent, &secretData); err != nil {
			c.log.Error("decoding decrypted secret data for publish",
				zap.String("resource", p.ResourceName), zap.Error(err))
			c.fail(ctx, http.StatusInternalServerError, err.Error())
			return
		}
	}

	publishInput := publish.Input{
		Ns: p.Ns, App: p.App, Resource: p.ResourceName,
		Encrypted: resource.Encrypted, Version: uint32(target), Content: plainContent,
	}

	// PLAN: nothing written anywhere yet. A required plug's blocking
	// violation aborts here, for free.
	plan, err := publish.Plan(sctx, c.plugs, publishInput)
	if err != nil {
		var rejected *publish.PlanRejectedError
		if errors.As(err, &rejected) {
			// Refinement 2: a required plug's plan rejection keeps the HTTP
			// 500 v0's own deploy-time plug failures already produced,
			// rather than the 400 a dry-run rejection would naturally
			// suggest -- decision 14 (absolute backwards compatibility)
			// outranks that tidiness.
			c.log.Error("publish plan rejected",
				zap.String("plug", rejected.Plug), zap.String("message", rejected.Message))
			c.fail(ctx, http.StatusInternalServerError, rejected.Error())
			return
		}
		c.log.Error("running publish plan", zap.Error(err))
		c.fail(ctx, http.StatusInternalServerError, err.Error())
		return
	}

	var warnings []string
	var intentID string

	err = c.store.Begin(sctx, func(tx store.Tx) error {
		result, err := deploy.Activate(tx, p.ProjectKey, p.ResourceName, uint32(target), actorFrom(ctx))
		if err != nil {
			return err
		}

		// Gatekeeper guards whatever ends up LIVE, not merely what was just
		// authored. Without this, a rule tightened after a version was
		// created could be bypassed simply by activating — or rolling back
		// to — that older version.
		//
		// Running it AFTER Activate is what makes the check apply to the
		// rollback's appended content as well as to a forward promotion. The
		// surrounding transaction is what makes a rejection atomic: the
		// appended version, the moved pointer and the history row all vanish
		// together.
		live, err := tx.GetRelease(p.ProjectKey, p.ResourceName, result.ActiveVersion)
		if err != nil {
			return err
		}

		liveSecretData := secretData
		if resource.Encrypted && liveSecretData == nil {
			livePlain, decErr := publish.Decrypt(live.Content, c.settings.MasterKey, SecretScope(p.ProjectKey, p.ResourceName))
			if decErr != nil {
				return decErr
			}
			if uErr := json.Unmarshal(livePlain, &liveSecretData); uErr != nil {
				return uErr
			}
		}

		blocking, warn, gkErr := c.runResourceGatekeeper(resource, live.Content, liveSecretData)
		if gkErr != nil {
			return gkErr
		}
		if len(blocking) > 0 {
			return &validationError{msg: strings.Join(blocking, "; ")}
		}
		warnings = warn

		// WRITE: intent, one dispatch row per planned plug, and desired-only
		// target rows -- in the SAME transaction as Activate and Gatekeeper,
		// so the whole publish commits or rolls back as one unit.
		intentID, err = publish.RecordIntent(tx, p.ProjectKey, p.ResourceName, result.ActiveVersion,
			actorFrom(ctx), time.Now(), newIntentID, c.plugs, plan)
		if err != nil {
			return err
		}

		return tx.AppendAudit(store.AuditEvent{
			Timestamp: time.Now(), Username: actorFrom(ctx), Namespace: p.Ns, App: p.App,
			Action:  "deploy",
			Details: map[string]any{"resource": p.ResourceName, "version": result.ActiveVersion},
		})
	})

	if err != nil {
		var noop *deploy.NoOpRollbackError
		if errors.As(err, &noop) {
			c.fail(ctx, http.StatusConflict, noop.Error())
			return
		}
		var verr *validationError
		if errors.As(err, &verr) {
			c.fail(ctx, http.StatusBadRequest, verr.msg)
			return
		}
		if errors.Is(err, store.ErrNotFound) {
			// v0 surfaces the underlying text here rather than a canned one.
			c.fail(ctx, http.StatusBadRequest,
				fmt.Sprintf(contract.MsgNoDeploymentWithVersionFmt, req.Version))
			return
		}
		c.fail(ctx, http.StatusBadRequest, err.Error())
		return
	}

	// DISPATCH: the real apply, after the write transaction above has
	// committed -- synchronous for this phase (see internal/publish's
	// package doc for why). A failure here is surfaced as a warning, never
	// as an error response: the version is already live and the activation
	// already succeeded, so this is reporting a partial publish, not failing
	// the request.
	if intentID != "" {
		reports, dispatchErr := publish.Dispatch(sctx, c.plugs, c.store, p.ProjectKey, intentID, publishInput, time.Now())
		if dispatchErr != nil {
			c.log.Error("dispatching publish", zap.String("intent", intentID), zap.Error(dispatchErr))
			warnings = append(warnings, "publish dispatch did not complete; check target status")
		}
		for _, r := range reports {
			if r.Outcome == publishstatus.OutcomeFailed || r.Outcome == publishstatus.OutcomeRejected {
				warnings = append(warnings, fmt.Sprintf("plug %q: %s", r.Plug, r.Message))
			}
		}
	}

	writeJSON(ctx, http.StatusOK, DeployResourceResponse{Message: "ok", Warnings: warnings})
}

// newIntentID generates a publish intent id.
func newIntentID() string {
	id, err := generateID("pub", 12)
	if err != nil {
		// crypto/rand failure is effectively unrecoverable for this process;
		// a timestamp-based fallback still yields a unique-enough id rather
		// than blocking a publish on it.
		return fmt.Sprintf("pub-fallback-%d", time.Now().UnixNano())
	}
	return id
}

// validationError marks a failure that should surface as 400 with its own
// message, as opposed to the generic handler.
type validationError struct{ msg string }

func (e *validationError) Error() string { return e.msg }

var errForbidden = errors.New("forbidden")

// actorFrom returns the authenticated user's identity for attribution.
//
// Set by the Authenticated middleware from the token's email claim. App
// tokens carry no email at all, so the empty string is a legitimate value
// here rather than an error — "unknown" is the fallback for a handler invoked
// outside the middleware, which happens only in tests that address a handler
// directly.
func actorFrom(ctx *fasthttp.RequestCtx) string {
	if v, ok := ctx.UserValue(emailKey).(string); ok && v != "" {
		return v
	}
	return "unknown"
}
