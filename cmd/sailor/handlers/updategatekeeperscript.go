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
	"strings"
	"time"

	"github.com/dop251/goja"
	"github.com/golang-jwt/jwt/v5"
	"github.com/sailorhq/sailor/internal/bige"
	"github.com/sailorhq/sailor/internal/types"
	v1 "github.com/sailorhq/sailor/pkg/core/v1"
	"github.com/valyala/fasthttp"
	bolt "go.etcd.io/bbolt"
)

func (sc *SailorCore) UpdateResourceGatekeeperScriptHandler(ctx *fasthttp.RequestCtx) {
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

	script := string(ctx.Request.Body())
	if strings.TrimSpace(script) != "" {
		if _, err := goja.Compile("gatekeeper.js", script, false); err != nil {
			ctx.SetStatusCode(http.StatusBadRequest)
			enc.Encode(ResponseMessage{Message: fmt.Sprintf("gatekeeper script has a syntax error: %s", err.Error())})
			return
		}
	}

	claims := ctx.UserValue("__sailor_claims").(jwt.MapClaims)

	err := sc.dbconns[params.ProjectKey].Update(func(tx *bolt.Tx) error {
		resourceKey := params.ResourceName

		resourceBucket := tx.Bucket([]byte(BUCKET_RESOURCE))
		resBytes := resourceBucket.Get([]byte(resourceKey))
		if resBytes == nil {
			return fmt.Errorf("%s is not created", resourceKey)
		}

		var sailorRes v1.SailorResource
		if err := json.Unmarshal(resBytes, &sailorRes); err != nil {
			return err
		}

		// preserve the outgoing script in history before overwriting it -
		// nothing to preserve if it was already empty (no prior script).
		if strings.TrimSpace(sailorRes.GatekeeperScript) != "" {
			history, err := tx.CreateBucketIfNotExists(fmt.Appendf(nil, FMT_BUCKET_GATEKEEPER_HISTORY, resourceKey))
			if err != nil {
				return err
			}
			histBytes, err := json.Marshal(types.GatekeeperScriptHistory{
				Script:    sailorRes.GatekeeperScript,
				UpdatedBy: claims["email"].(string),
				UpdatedAt: time.Now().Format(time.RFC3339),
			})
			if err != nil {
				return err
			}
			// a monotonic per-bucket sequence, not a timestamp, so two
			// saves within the same second never collide and overwrite
			// each other's history entry.
			seq, err := history.NextSequence()
			if err != nil {
				return err
			}
			if err := history.Put(bige.ByteFromInt64(int64(seq)), histBytes); err != nil {
				return err
			}
		}

		sailorRes.GatekeeperScript = script

		updatedBytes, err := json.Marshal(&sailorRes)
		if err != nil {
			return err
		}

		return resourceBucket.Put([]byte(resourceKey), updatedBytes)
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
		Action:    "update_gatekeeper_script",
		Timestamp: time.Now(),
		Details:   script,
	})

	enc.Encode(ResponseMessage{Message: "ok"})
}
