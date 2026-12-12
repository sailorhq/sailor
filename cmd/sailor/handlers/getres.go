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
package handlers

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"

	"github.com/golang-jwt/jwt/v5"
	v1 "github.com/sailorhq/sailor/pkg/core/v1"
	"github.com/sailorhq/sailor/pkg/vault"
	"github.com/valyala/fasthttp"
	bolt "go.etcd.io/bbolt"
)

func (sc *SailorCore) GetResourceHandler(ctx *fasthttp.RequestCtx) {
	enc := json.NewEncoder(ctx)
	enc.SetEscapeHTML(false)

	params := extractSailorParams(ctx)

	if params.Ns == "" || params.App == "" || params.ResourceName == "" {
		ctx.SetStatusCode(http.StatusBadRequest)
		enc.Encode(ResponseMessage{Message: "namespace, app, or resource name should not be empty"})
		return
	}

	if _, ok := sc.dbconns[params.ProjectKey]; !ok {
		ctx.SetStatusCode(http.StatusInternalServerError)
		enc.Encode(ResponseMessage{Message: "no such project in sailor"})
		return
	}

	resourceKey := params.ResourceName
	versionKey := fmt.Sprintf("%s_version", resourceKey)

	// Loaded before the "never deployed" check below, and its header set
	// unconditionally as soon as we know it, so a client can tell an
	// encrypted resource apart from an unencrypted one even on a 404 (a
	// resource can be created - and Encrypted decided at creation - well
	// before it's ever deployed). A client fetching this endpoint's content
	// needs to know how to interpret it with the same authorization
	// footprint as reading the content itself - this endpoint has no RBAC
	// gate, so encrypted-ness can't be left to a separately-permissioned
	// endpoint like /setting.
	var resource v1.SailorResource
	var resourceExists bool
	err := sc.dbconns[params.ProjectKey].View(func(tx *bolt.Tx) error {
		resBytes := tx.Bucket([]byte(BUCKET_RESOURCE)).Get([]byte(resourceKey))
		if resBytes == nil {
			return nil
		}
		resourceExists = true
		return json.Unmarshal(resBytes, &resource)
	})
	if err != nil {
		ctx.SetStatusCode(http.StatusInternalServerError)
		enc.Encode(ResponseMessage{Message: err.Error()})
		return
	}
	if resourceExists {
		ctx.Response.Header.Set("x-resource-encrypted", strconv.FormatBool(resource.Encrypted))
	}

	builtRes := buildResource(sc.dbconns[params.ProjectKey], resourceKey, versionKey, false, nil)
	if builtRes.Content == "" {
		ctx.SetStatusCode(http.StatusNotFound)
		enc.Encode(ResponseMessage{"this resource was never deployed!"})
		return
	}

	// TODO :: move header key to a common place
	ctx.Response.Header.Set("x-resource-version", fmt.Sprintf("%d", builtRes.Version))

	// The deployment version doubles as the resource's ETag: it's already
	// monotonic per deploy, so a client that echoes it back is asking exactly
	// "is this still the deployment I have?". Answered before the content is
	// built so an unchanged resource costs no marshal/decrypt work at all.
	etag := fmt.Sprintf("%q", strconv.FormatUint(uint64(builtRes.Version), 10))
	ctx.Response.Header.Set("ETag", etag)

	if string(ctx.Request.Header.Peek("If-None-Match")) == etag {
		ctx.SetStatusCode(fasthttp.StatusNotModified)
		return
	}

	if !resource.Encrypted {
		// raw content, not JSON-wrapped: content can be any language (JSON,
		// YAML, TOML, plain text, ...), so there's no one structured shape
		// to encode it as - same convention as the Gatekeeper script GET
		// endpoint. The active version is already on the x-resource-version
		// header set above.
		ctx.SetBodyString(builtRes.Content)
		return
	}

	claims := ctx.UserValue("__sailor_claims").(jwt.MapClaims)
	// app tokens deliberately carry no secret_key claim (see
	// CreateAppTokenHandler) - they fetch key material fresh from
	// GetKeyPairHandler instead, so they're let through on that basis.
	isAppToken := claims["sub"] == "sailor-app"
	if sk, ok := claims["secret_key"].(string); !isAppToken && (!ok || sk == "") {
		ctx.SetStatusCode(http.StatusBadRequest)
		enc.Encode(ResponseMessage{"key pair not provided"})
		return
	}

	var encSecrets map[string]vault.SecretRecord
	if err := json.Unmarshal([]byte(builtRes.Content), &encSecrets); err != nil {
		ctx.SetStatusCode(http.StatusInternalServerError)
		enc.Encode(ResponseMessage{err.Error()})
		return
	}

	enc.Encode(encSecrets)
}
