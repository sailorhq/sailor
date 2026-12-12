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
	"time"

	"github.com/golang-jwt/jwt/v5"
	v1 "github.com/sailorhq/sailor/pkg/core/v1"
	"github.com/valyala/fasthttp"
	bolt "go.etcd.io/bbolt"
)

func (sc *SailorCore) CreateResourceHandler(ctx *fasthttp.RequestCtx) {
	enc := json.NewEncoder(ctx)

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

	var resource v1.SailorResource
	err := json.Unmarshal(ctx.Request.Body(), &resource)
	if err != nil {
		ctx.SetStatusCode(http.StatusInternalServerError)
		enc.Encode(ResponseMessage{Message: err.Error()})
		return
	}

	// if setting is not present add default setting - json, not text: every
	// resource was implicitly JSON-shaped before Lang existed, so this
	// keeps Gatekeeper (which needs a decoder to see anything beyond raw
	// content) working the same way for a resource that doesn't explicitly
	// set a language.
	if resource.Setting == nil {
		resource.Setting = &v1.ResourceSetting{
			Lang: "json",
		}
	}

	claims := ctx.UserValue("__sailor_claims").(jwt.MapClaims)
	if resource.Encrypted && !validateRBAC(claims, "permissions", []string{"create_encrypted"}) {
		ctx.SetStatusCode(http.StatusForbidden)
		enc.Encode(ResponseMessage{Message: "insufficient permissions to create an encrypted resource"})
		return
	}

	err = sc.dbconns[params.ProjectKey].Update(func(tx *bolt.Tx) error {
		resourceKey := params.ResourceName

		resourceBucket := tx.Bucket([]byte(BUCKET_RESOURCE))
		resBytes := resourceBucket.Get([]byte(resourceKey))
		if resBytes != nil {
			return fmt.Errorf("%s is already created", resourceKey)
		}

		deploymentBucket := tx.Bucket([]byte(BUCKET_DEPLOYMENT))
		if _, err := deploymentBucket.CreateBucket([]byte(resourceKey)); err != nil {
			return err
		}

		res, err := json.Marshal(&resource)
		if err != nil {
			return err
		}

		return resourceBucket.Put([]byte(resourceKey), res)
	})

	if err != nil {
		ctx.SetStatusCode(http.StatusInternalServerError)
		enc.Encode(ResponseMessage{Message: err.Error()})
		return
	}

	go sc.addAuditEvent(&v1.AuditEvent{
		Namespace: params.Ns,
		App:       params.App,
		Username:  claims["email"].(string),
		Action:    "create_resource",
		Timestamp: time.Now(),
		Details: map[string]any{
			"resource":  params.ResourceName,
			"encrypted": resource.Encrypted,
		},
	})

	enc.Encode(ResponseMessage{Message: "ok"})

}
