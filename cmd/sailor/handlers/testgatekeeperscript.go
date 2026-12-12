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
	"net/http"
	"strings"

	"github.com/valyala/fasthttp"
)

type TestGatekeeperRequest struct {
	Script     string         `json:"script"`
	SampleData map[string]any `json:"sample_data"`
}

type TestGatekeeperResponse struct {
	Passed   bool                `json:"passed"`
	Messages []GatekeeperMessage `json:"messages,omitempty"`
	Error    string              `json:"error,omitempty"`
}

// TestResourceGatekeeperScriptHandler dry-runs a Gatekeeper script against
// sample data without touching any stored resource or creating a deployment
// - useful for trying out a script while editing it. It always responds 200
// (except for a malformed request), since the script "ran successfully"
// whether or not the sample data passed.
func (sc *SailorCore) TestResourceGatekeeperScriptHandler(ctx *fasthttp.RequestCtx) {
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

	var req TestGatekeeperRequest
	if err := json.Unmarshal(ctx.Request.Body(), &req); err != nil {
		ctx.SetStatusCode(http.StatusBadRequest)
		enc.Encode(ResponseMessage{Message: err.Error()})
		return
	}

	if strings.TrimSpace(req.Script) == "" {
		ctx.SetStatusCode(http.StatusBadRequest)
		enc.Encode(ResponseMessage{Message: "script is required"})
		return
	}

	messages, err := runGatekeeper(req.Script, req.SampleData)

	resp := TestGatekeeperResponse{}
	switch {
	case err != nil:
		resp.Error = err.Error()
	case len(messages) > 0:
		resp.Messages = messages
		resp.Passed = true
		for _, m := range messages {
			if m.Severity != "warning" {
				resp.Passed = false
				break
			}
		}
	default:
		resp.Passed = true
	}

	enc.Encode(resp)
}
