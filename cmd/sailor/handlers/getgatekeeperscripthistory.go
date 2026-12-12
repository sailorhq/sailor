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

	"github.com/sailorhq/sailor/internal/types"
	"github.com/valyala/fasthttp"
	bolt "go.etcd.io/bbolt"
)

// GetResourceGatekeeperScriptHistoryHandler lists a resource's past
// Gatekeeper scripts, newest first. A resource with no history (never had a
// script overwritten) returns an empty list, not an error.
func (sc *SailorCore) GetResourceGatekeeperScriptHistoryHandler(ctx *fasthttp.RequestCtx) {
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

	history := make([]types.GatekeeperScriptHistory, 0)
	err := sc.dbconns[params.ProjectKey].View(func(tx *bolt.Tx) error {
		resourceKey := params.ResourceName

		bucket := tx.Bucket(fmt.Appendf(nil, FMT_BUCKET_GATEKEEPER_HISTORY, resourceKey))
		if bucket == nil {
			return nil
		}

		return bucket.ForEach(func(_, v []byte) error {
			var entry types.GatekeeperScriptHistory
			if err := json.Unmarshal(v, &entry); err != nil {
				return err
			}
			history = append(history, entry)
			return nil
		})
	})

	if err != nil {
		ctx.SetStatusCode(http.StatusInternalServerError)
		enc.Encode(ResponseMessage{Message: err.Error()})
		return
	}

	// bucket keys are a monotonic per-bucket sequence, so ForEach visits
	// oldest first - reverse to return newest first.
	for i, j := 0, len(history)-1; i < j; i, j = i+1, j-1 {
		history[i], history[j] = history[j], history[i]
	}

	enc.Encode(history)
}
