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
	"strconv"

	"github.com/sailorhq/sailor/internal/bige"
	v1 "github.com/sailorhq/sailor/pkg/core/v1"
	"github.com/valyala/fasthttp"
	"go.etcd.io/bbolt"
)

func (sc *SailorCore) GetDeploymentHandler(ctx *fasthttp.RequestCtx) {
	enc := json.NewEncoder(ctx)

	params := extractSailorParams(ctx)

	if params.Ns == "" || params.App == "" || params.ResourceName == "" {
		ctx.SetStatusCode(fasthttp.StatusBadRequest)
		enc.Encode(ResponseMessage{Message: "namespace, app, or resource name should not be empty"})
		return
	}

	var version string
	switch params.RequestedVersion {
	case "":
		version = "all"
	case "latest":
		version = "latest"
	default:
		// try parsing into a version number
		if _, err := strconv.Atoi(params.RequestedVersion); err != nil {
			ctx.SetStatusCode(fasthttp.StatusBadRequest)
			enc.Encode(ResponseMessage{Message: "requested version is neither latest nor a number"})
			return
		}
	}

	var depResp = v1.DeploymentResponse{
		Deployments: []v1.Deployment{},
	}
	err := sc.dbconns[params.ProjectKey].View(func(tx *bbolt.Tx) error {
		resourceKey := params.ResourceName
		deploymentBucket := tx.Bucket([]byte(BUCKET_DEPLOYMENT)).Bucket([]byte(resourceKey))
		metaBucket := tx.Bucket([]byte(BUCKET_META))

		versionKey := fmt.Sprintf("%s_version", resourceKey)
		activeBigeVer := metaBucket.Get([]byte(versionKey))
		if activeBigeVer != nil {
			depResp.ActiveVersion = fmt.Sprint(bige.UInt32FromByte(activeBigeVer))
		}

		switch version {
		case "all":
			cur := deploymentBucket.Cursor()
			for k, depBytes := cur.Last(); k != nil; k, depBytes = cur.Prev() {
				var dep v1.Deployment
				if err := json.Unmarshal(depBytes, &dep); err != nil {
					return err
				}

				depResp.Deployments = append(depResp.Deployments, dep)
			}
		case "latest":
			depBytes := deploymentBucket.Get(activeBigeVer)
			if depBytes == nil {
				return fmt.Errorf("%s not found", version)
			}

			var dep v1.Deployment
			if err := json.Unmarshal(depBytes, &dep); err != nil {
				return err
			}
			depResp.Deployments = append(depResp.Deployments, dep)
		default:
			depBytes := deploymentBucket.Get([]byte(version))
			if depBytes == nil {
				return fmt.Errorf("%s not found", version)
			}

			var dep v1.Deployment
			if err := json.Unmarshal(depBytes, &dep); err != nil {
				return err
			}
			depResp.Deployments = append(depResp.Deployments, dep)
		}
		return nil
	})

	if err != nil {
		ctx.SetStatusCode(fasthttp.StatusInternalServerError)
		enc.Encode(ResponseMessage{Message: err.Error()})
		return
	}

	enc.Encode(depResp)
}
