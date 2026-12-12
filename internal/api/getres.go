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
	"errors"
	"net/http"
	"strconv"

	"github.com/sailorhq/sailor/internal/contract"
	"github.com/sailorhq/sailor/internal/store"
	"github.com/sailorhq/sailor/pkg/vault"
	"github.com/valyala/fasthttp"
	"go.uber.org/zap"
)

// GetResourceHandler serves a resource's live content.
//
// This is the hottest path in the system — every consumer hits it — and the
// one with the least forgiving contract:
//
//   - For an unencrypted resource the body IS the content. No JSON envelope,
//     no Content-Type, no re-encode. Content may be JSON, YAML, TOML or plain
//     text depending on the resource's Lang, and this endpoint does not
//     interpret any of it.
//   - x-resource-version is mandatory on a 200. pkg/core/v1.GetResource treats
//     its absence as an error regardless of the body, so dropping it breaks
//     every SDK consumer at startup.
//   - x-resource-encrypted is set as soon as it is known, INCLUDING on error
//     responses. The console reads it before checking response.ok, so setting
//     it only on the success path leaves the client's encrypted state wrong.
//
// Where v0 rebuilt content by replaying every diff from version 0 forward,
// this is a single lookup of the active version's materialised bytes.
func (c *Core) GetResourceHandler(ctx *fasthttp.RequestCtx) {
	p := extractParams(ctx)
	if !c.requireResourceParams(ctx, p) {
		return
	}

	var (
		resource store.Resource
		release  store.Release
		active   uint32
	)

	sctx, cancel := c.storeCtx()
	defer cancel()

	err := c.store.Begin(sctx, func(tx store.Tx) error {
		var err error
		resource, err = tx.GetResource(p.ProjectKey, p.ResourceName)
		if err != nil {
			return err
		}

		// Set as soon as it is known, before any early return below, so a
		// client that reads the header on a non-200 still gets the truth.
		ctx.Response.Header.Set("x-resource-encrypted", strconv.FormatBool(resource.Encrypted))

		if resource.Encrypted {
			principal, ok := principalFrom(ctx)
			if !ok {
				return errForbidden
			}
			// App tokens are already scoped to this single project by the
			// Authenticated middleware; human callers must additionally hold
			// an explicit encrypted-read permission.
			if principal.Kind != store.AuthTokenApp &&
				!hasPermission(ctx, PermViewEncrypted, PermDeployEncrypted, PermSuperAdmin) {
				return errForbidden
			}
		}

		active, err = tx.ActiveVersion(p.ProjectKey, p.ResourceName)
		if err != nil {
			return err
		}
		if active == 0 {
			// Created but never activated. Distinct from "no such resource",
			// though v0 answers both with 404.
			return errNeverDeployed
		}

		release, err = tx.GetRelease(p.ProjectKey, p.ResourceName, active)
		return err
	})

	switch {
	case errors.Is(err, errForbidden):
		c.fail(ctx, http.StatusForbidden, contract.MsgInsufficientPerms)
		return
	case errors.Is(err, errNeverDeployed):
		c.fail(ctx, http.StatusNotFound, contract.MsgResourceNeverDeployed)
		return
	case errors.Is(err, store.ErrNotFound):
		// An unknown resource or project. v0 reaches the same 404 by finding
		// no content to build.
		c.fail(ctx, http.StatusNotFound, contract.MsgResourceNeverDeployed)
		return
	case err != nil:
		c.log.Error("reading resource",
			zap.String("project", string(p.ProjectKey)),
			zap.String("resource", p.ResourceName),
			zap.Error(err))
		c.fail(ctx, http.StatusInternalServerError, err.Error())
		return
	}

	ctx.Response.Header.Set("x-resource-version", strconv.FormatUint(uint64(release.Version), 10))

	if !resource.Encrypted {
		// Raw bytes, verbatim. SetBody rather than an encoder: an encoder
		// would add the trailing newline that every JSON envelope in this API
		// carries and this response must not.
		ctx.SetStatusCode(http.StatusOK)
		ctx.SetBody(release.Content)
		return
	}

	// Server-side decryption: unseal the per-project/resource scoped envelope
	// and return plaintext JSON over TLS. Clients never receive master key
	// material.
	plain, err := vault.OpenScoped(c.settings.MasterKey, SecretScope(p.ProjectKey, p.ResourceName), release.Content)
	if err != nil {
		c.log.Error("decrypting resource",
			zap.String("project", string(p.ProjectKey)),
			zap.String("resource", p.ResourceName),
			zap.Error(err))
		c.fail(ctx, http.StatusInternalServerError, "unable to decrypt resource")
		return
	}

	ctx.Response.Header.Set("x-resource-decrypted", "true")
	ctx.SetStatusCode(http.StatusOK)
	ctx.SetBody(plain)
}

// errNeverDeployed distinguishes "exists but unpublished" from a storage
// miss, so the handler can answer each deliberately even though v0 gives them
// the same status.
var errNeverDeployed = errors.New("resource was never deployed")
