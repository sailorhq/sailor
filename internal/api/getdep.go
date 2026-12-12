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
	"net/http"
	"strconv"
	"time"

	"github.com/sailorhq/sailor/internal/contract"
	"github.com/sailorhq/sailor/internal/publish"
	"github.com/sailorhq/sailor/internal/store"
	"github.com/valyala/fasthttp"
)

// Deployment is one version on the wire.
//
// Every version field is a STRING here, while CreateDeploymentResponse
// answers with a NUMBER. That inconsistency is v0's, both shapes are recorded
// in the conformance vectors, and normalising either one breaks whichever
// client parses it.
//
// The rollback trio is omitempty: a plain version carries none of the three
// rather than carrying false and two empty strings.
type Deployment struct {
	Version      string `json:"version"`
	Description  string `json:"description"`
	CreatedAt    string `json:"created_at"`
	CreatedBy    string `json:"created_by"`
	IsRollback   bool   `json:"is_rollback,omitempty"`
	RollbackFrom string `json:"rollback_from,omitempty"`
	RollbackTo   string `json:"rollback_to,omitempty"`
}

// DeploymentResponse is the deployment-list body.
type DeploymentResponse struct {
	Deployments   []Deployment `json:"deployments"`
	ActiveVersion string       `json:"active_version"`
}

// GetDeploymentHandler lists a resource's versions, highest first.
//
// The ordering is a wire contract rather than a convenience: the console
// renders this array positionally, so a reordering is user-visible even when
// every element is unchanged.
func (c *Core) GetDeploymentHandler(ctx *fasthttp.RequestCtx) {
	p := extractParams(ctx)
	if !c.requireResourceParams(ctx, p) {
		return
	}

	sctx, cancel := c.storeCtx()
	defer cancel()

	var (
		releases []store.Release
		active   uint32
	)

	err := c.store.Begin(sctx, func(tx store.Tx) error {
		if _, err := tx.GetResource(p.ProjectKey, p.ResourceName); err != nil {
			return err
		}
		var err error
		releases, err = tx.ListReleases(p.ProjectKey, p.ResourceName)
		if err != nil {
			return err
		}
		active, err = tx.ActiveVersion(p.ProjectKey, p.ResourceName)
		return err
	})
	if err != nil {
		c.fail(ctx, http.StatusBadRequest, err.Error())
		return
	}

	// make rather than var: an empty list must marshal as [] and not null.
	out := make([]Deployment, 0, len(releases))
	for _, r := range releases {
		d := Deployment{
			Version:     verString(r.Version),
			Description: r.Description,
			CreatedAt:   formatTime(r.CreatedAt),
			CreatedBy:   r.CreatedBy,
		}
		if r.IsRollback {
			d.IsRollback = true
			d.RollbackFrom = verString(r.RollbackFrom)
			d.RollbackTo = verString(r.RollbackTo)
		}
		out = append(out, d)
	}

	writeJSON(ctx, http.StatusOK, DeploymentResponse{
		Deployments:   out,
		ActiveVersion: verString(active),
	})
}

// DeploymentContentResponse is one version's raw content, on the wire.
type DeploymentContentResponse struct {
	Version   string `json:"version"`
	Content   string `json:"content"`
	Lang      string `json:"lang"`
	Encrypted bool   `json:"encrypted"`
}

// GetDeploymentContentHandler returns one version's content, decrypted if the
// resource is encrypted -- the same decrypt DeployResourceHandler performs
// before handing content to a plug ("Sailor decrypts, not the plug"), reused
// here so this console-facing read never serves ciphertext.
func (c *Core) GetDeploymentContentHandler(ctx *fasthttp.RequestCtx) {
	p := extractParams(ctx)
	if !c.requireResourceParams(ctx, p) {
		return
	}

	versionStr, _ := ctx.UserValue("version").(string)
	version, err := strconv.ParseUint(versionStr, 10, 32)
	if err != nil {
		c.fail(ctx, http.StatusBadRequest, "version must be a number")
		return
	}

	sctx, cancel := c.storeCtx()
	defer cancel()

	var (
		resource store.Resource
		release  store.Release
	)
	err = c.store.Begin(sctx, func(tx store.Tx) error {
		var err error
		resource, err = tx.GetResource(p.ProjectKey, p.ResourceName)
		if err != nil {
			return err
		}
		release, err = tx.GetRelease(p.ProjectKey, p.ResourceName, uint32(version))
		return err
	})
	if err != nil {
		c.fail(ctx, http.StatusBadRequest, err.Error())
		return
	}

	content := release.Content
	if resource.Encrypted {
		if !hasPermission(ctx, PermViewEncrypted, PermDeployEncrypted, PermSuperAdmin) {
			c.fail(ctx, http.StatusForbidden, contract.MsgInsufficientPerms)
			return
		}
		content, err = publish.Decrypt(content, c.settings.MasterKey, SecretScope(p.ProjectKey, p.ResourceName))
		if err != nil {
			c.fail(ctx, http.StatusInternalServerError, err.Error())
			return
		}
	}

	writeJSON(ctx, http.StatusOK, DeploymentContentResponse{
		Version:   verString(release.Version),
		Content:   string(content),
		Lang:      resource.Lang,
		Encrypted: resource.Encrypted,
	})
}

func verString(v uint32) string {
	return strconv.FormatUint(uint64(v), 10)
}

// formatTime renders a timestamp the way v0 did: RFC3339 in LOCAL time.
//
// The captured vectors carry a "+05:30" offset for exactly this reason. The
// conformance comparison masks these fields, so the offset is not itself
// under test — but matching v0 keeps a human diffing two responses from
// seeing a spurious difference.
func formatTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.Local().Format(time.RFC3339)
}
