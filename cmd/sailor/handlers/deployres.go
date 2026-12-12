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
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	plugrpc "github.com/sailorhq/plug/sdk/proto"
	"github.com/sailorhq/sailor/internal/bige"
	"github.com/sailorhq/sailor/internal/types"
	v1 "github.com/sailorhq/sailor/pkg/core/v1"
	"github.com/sailorhq/sailor/pkg/vault"
	"github.com/valyala/fasthttp"
	bolt "go.etcd.io/bbolt"

	diffmod "github.com/sergi/go-diff/diffmatchpatch"
)

type DeployResourceRequest struct {
	Version string `json:"version"`
}

func (sc *SailorCore) DeployResourceHandler(ctx *fasthttp.RequestCtx) {
	enc := json.NewEncoder(ctx)

	params := extractSailorParams(ctx)

	if params.Ns == "" || params.App == "" || params.ResourceName == "" {
		ctx.SetStatusCode(http.StatusBadRequest)
		enc.Encode(ResponseMessage{Message: "namespace, app, or resource name should not be empty"})
		return
	}

	var deployment DeployResourceRequest
	err := json.Unmarshal(ctx.Request.Body(), &deployment)
	if err != nil {
		ctx.SetStatusCode(http.StatusInternalServerError)
		enc.Encode(ResponseMessage{Message: err.Error()})
		return
	}

	if deployment.Version == "" {
		ctx.SetStatusCode(http.StatusInternalServerError)
		enc.Encode(ResponseMessage{Message: "version is required"})
		return
	}

	intver, err := strconv.ParseUint(deployment.Version, 10, 32)
	if err != nil {
		ctx.SetStatusCode(http.StatusBadRequest)
		enc.Encode(ResponseMessage{Message: "version is not a number"})
		return
	}

	if _, ok := sc.dbconns[params.ProjectKey]; !ok {
		ctx.SetStatusCode(http.StatusInternalServerError)
		enc.Encode(ResponseMessage{Message: "sailor project was not created"})
		return
	}

	claims := ctx.UserValue("__sailor_claims").(jwt.MapClaims)

	var isRollback bool
	var activeVersionNum uint32
	var rollbackFromVersion string
	var isNoOp bool
	var noOpMessage string
	var warnings []string

	targetVersionStr := fmt.Sprint(uint32(intver))

	err = sc.dbconns[params.ProjectKey].Update(func(tx *bolt.Tx) error {
		resourceKey := params.ResourceName
		versionKey := fmt.Sprintf("%s_version", resourceKey)
		bigeVer := bige.ByteFromUInt32(uint32(intver))

		deploymentBucket := tx.Bucket([]byte(BUCKET_DEPLOYMENT)).Bucket([]byte(resourceKey))
		depBytes := deploymentBucket.Get(bigeVer)
		if depBytes == nil {
			return fmt.Errorf("no deployment with version: %s", deployment.Version)
		}

		metaBucket := tx.Bucket([]byte(BUCKET_META))
		currentBigeVer := metaBucket.Get([]byte(versionKey))
		// a rollback is deploying a version older than what's currently active;
		// activating a newer, not-yet-active version is a normal forward deploy
		isRollback = currentBigeVer != nil && bige.UInt32FromByte(currentBigeVer) > uint32(intver)

		if isRollback {
			// if the currently active version is itself a rollback record that
			// already points at this exact target, rolling back to it again
			// would just append an identical-content version for no reason
			var currentDep types.Deployment
			if currentDepBytes := deploymentBucket.Get(currentBigeVer); currentDepBytes != nil {
				json.Unmarshal(currentDepBytes, &currentDep)
			}
			if currentDep.IsRollback && currentDep.RollbackTo == targetVersionStr {
				isNoOp = true
				noOpMessage = fmt.Sprintf("current version is already a rollback to version %s, nothing deployed", targetVersionStr)
				return nil
			}
		}

		activeBigeVer := bigeVer
		activeVersionNum = uint32(intver)
		var contentToDeploy string
		var rollbackToVersion string

		if isRollback {
			rollbackFromVersion = fmt.Sprint(bige.UInt32FromByte(currentBigeVer))
			rollbackToVersion = targetVersionStr

			// diffs must chain off the highest existing version, not the active
			// one, since buildResource replays every patch from version 0 upward
			lastBigeVer, _ := deploymentBucket.Cursor().Last()
			builtLast := buildResource(sc.dbconns[params.ProjectKey], resourceKey, versionKey, true, nil)
			builtTarget := buildResource(sc.dbconns[params.ProjectKey], resourceKey, versionKey, false, bigeVer)

			differ := diffmod.New()
			diff := differ.DiffMain(builtLast.Content, builtTarget.Content, true)
			patchList := differ.PatchMake(builtLast.Content, builtTarget.Content, diff)
			patch := differ.PatchToText(patchList)

			next := bige.UInt32FromByte(lastBigeVer) + 1
			activeBigeVer = bige.ByteFromUInt32(next)
			activeVersionNum = next
			contentToDeploy = builtTarget.Content

			newDepBytes, err := json.Marshal(types.Deployment{
				Description:  fmt.Sprintf("Rollback from ver. %s to ver. %s", rollbackFromVersion, rollbackToVersion),
				Version:      fmt.Sprint(next),
				Deployed:     true,
				Diff:         patch,
				CreatedAt:    time.Now().Format(time.RFC3339),
				CreatedBy:    claims["email"].(string),
				IsRollback:   true,
				RollbackFrom: rollbackFromVersion,
				RollbackTo:   rollbackToVersion,
			})
			if err != nil {
				return err
			}
			if err = deploymentBucket.Put(activeBigeVer, newDepBytes); err != nil {
				return err
			}
		} else {
			builtRes := buildResource(sc.dbconns[params.ProjectKey], resourceKey, versionKey, false, bigeVer)
			contentToDeploy = builtRes.Content
		}

		if err := metaBucket.Put([]byte(versionKey), activeBigeVer); err != nil {
			return err
		}

		resourceBucket := tx.Bucket([]byte(BUCKET_RESOURCE))
		var resource v1.SailorResource
		resBytes := resourceBucket.Get([]byte(resourceKey))
		if err := json.Unmarshal(resBytes, &resource); err != nil {
			return err
		}

		if resource.Encrypted && !validateRBAC(claims, "permissions", []string{"deploy_encrypted"}) {
			return &PermissionError{Msg: "insufficient permissions to deploy an encrypted resource"}
		}

		// gatekeeper guards whatever ends up active, not just what's freshly
		// created - a rollback (or forward-activate) must be re-validated
		// against the current script too, otherwise a script tightened after
		// this version was created could be silently bypassed by rolling
		// back to it. Must run before FireDeploy below: that's an external
		// side effect a bbolt transaction rollback can't undo.
		if script := strings.TrimSpace(resource.GatekeeperScript); script != "" {
			var rs map[string]any
			if resource.Encrypted {
				// contentToDeploy is the stored ciphertext (map[string]vault.SecretRecord)
				// - decrypt it back to plaintext before validating. KEK
				// derivation only needs server-side settings, no client-
				// provided key, so this is safe to do unconditionally here.
				var encSecrets map[string]vault.SecretRecord
				if err := json.Unmarshal([]byte(contentToDeploy), &encSecrets); err != nil {
					return err
				}

				kek, err := vault.DeriveKEK(sc.setting.SecretKey, []byte(sc.setting.AccessKey))
				if err != nil {
					return err
				}

				rs = make(map[string]any, len(encSecrets))
				for k, rec := range encSecrets {
					dek, err := vault.DecryptDEK(rec.EncryptedDEK, kek)
					if err != nil {
						return err
					}
					plain, err := vault.DecryptWithDEK(rec.EncryptedSecret, dek)
					if err != nil {
						return err
					}
					rs[k] = plain
				}
			} else {
				lang := ""
				if resource.Setting != nil {
					lang = resource.Setting.Lang
				}
				rs = decodeForGatekeeper(lang, []byte(contentToDeploy))
			}

			messages, err := runGatekeeper(script, rs)
			if err != nil {
				return &ValidationError{Msg: err.Error()}
			}

			var errMessages []string
			for _, m := range messages {
				if m.Severity == "warning" {
					warnings = append(warnings, m.Message)
					continue
				}
				errMessages = append(errMessages, m.Message)
			}
			if len(errMessages) > 0 {
				return &ValidationError{Msg: strings.Join(errMessages, "; ")}
			}
		}

		// Kind is a deprecated rollout-window shim for plugs that haven't
		// switched to reading Encrypted yet (a proto bool has no "unset"
		// state distinct from false, so plugs need this dual-write until
		// every plug consumer is confirmed upgraded) - see
		// docs/RESOURCE_MODEL_MIGRATION.md. Remove Kind once that's done.
		plugKind := "config"
		if resource.Encrypted {
			plugKind = "secret"
		}

		// start by deploying to plugs first
		// TODO: check if we need this
		// resourceName := fmt.Sprintf("%s-%s", params.App, resourceKey)
		sigerr := sc.plugman.FireDeploy(&plugrpc.DeployRequest{
			Ns:          params.Ns,
			App:         params.App,
			Kind:        plugKind,
			Encrypted:   resource.Encrypted,
			ResourceKey: resourceKey,
			Version:     activeVersionNum,
			Content:     []byte(contentToDeploy),
		})
		// sigerr is not nil only when the FailurePolicy is "Fail"
		if sigerr != nil {
			return sigerr
		}

		// add to deployment history bucket
		historyVersion := fmt.Sprint(activeVersionNum)
		depHistory, err := tx.CreateBucketIfNotExists(fmt.Appendf(nil, FMT_BUCKET_DEPLOYMENT_HISTORY, historyVersion))
		if err != nil {
			return err
		}
		histbytes, err := json.Marshal(types.DeploymentHistory{
			Version:      historyVersion,
			DeployedBy:   claims["email"].(string),
			DeployedAt:   time.Now().Format(time.RFC3339),
			IsRollback:   isRollback,
			RollbackFrom: rollbackFromVersion,
			RollbackTo:   rollbackToVersion,
		})
		if err != nil {
			return err
		}

		return depHistory.Put(bige.ByteFromInt64(time.Now().Unix()), histbytes)
	})

	if err != nil {
		var perr *PermissionError
		if errors.As(err, &perr) {
			ctx.SetStatusCode(http.StatusForbidden)
			enc.Encode(ResponseMessage{Message: perr.Error()})
			return
		}
		ctx.SetStatusCode(http.StatusBadRequest)
		enc.Encode(ResponseMessage{Message: err.Error()})
		return
	}

	if isNoOp {
		ctx.SetStatusCode(http.StatusConflict)
		enc.Encode(ResponseMessage{Message: noOpMessage})
		return
	}

	auditAction := "deploy"
	auditDetails := map[string]any{
		"deployed_version": fmt.Sprint(activeVersionNum),
	}
	if isRollback {
		auditAction = "rollback"
		auditDetails["rollback_from"] = rollbackFromVersion
		auditDetails["rollback_to"] = targetVersionStr
	}

	go sc.addAuditEvent(&v1.AuditEvent{
		Namespace: params.Ns,
		App:       params.App,
		Username:  claims["email"].(string),
		Action:    auditAction,
		Timestamp: time.Now(),
		Details:   auditDetails,
	})

	enc.Encode(DeployResourceResponse{Message: "ok", Warnings: warnings})
}

type DeployResourceResponse struct {
	Message  string   `json:"message"`
	Warnings []string `json:"warnings,omitempty"`
}
