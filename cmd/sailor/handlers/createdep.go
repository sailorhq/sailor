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
	"strings"
	"time"

	bolt "go.etcd.io/bbolt"
	"go.uber.org/zap"

	"github.com/golang-jwt/jwt/v5"
	"github.com/sailorhq/sailor/internal/bige"
	"github.com/sailorhq/sailor/internal/types"
	v1 "github.com/sailorhq/sailor/pkg/core/v1"
	"github.com/sailorhq/sailor/pkg/vault"
	"github.com/valyala/fasthttp"

	diffmod "github.com/sergi/go-diff/diffmatchpatch"
)

type CreateDeploymentRequest struct {
	Description string `json:"desc"`
	// Data is used when the target resource is not Encrypted - whatever
	// string the resource's Lang expects (JSON, YAML, TOML, or opaque text).
	Data string `json:"data"`
	// SecretData is used when the target resource is Encrypted - a flat
	// map of values, each individually envelope-encrypted before storage.
	SecretData   map[string]string `json:"secret_data"`
	LocalVersion int               `json:"local_version"`
	PinVersion   string            `json:"pin_version"`
}

func (sc *SailorCore) CreateDeploymentHandler(ctx *fasthttp.RequestCtx) {
	enc := json.NewEncoder(ctx)

	params := extractSailorParams(ctx)

	if params.Ns == "" || params.App == "" || params.ResourceName == "" {
		ctx.SetStatusCode(http.StatusBadRequest)
		enc.Encode(ResponseMessage{Message: "namespace, app, or resource name should not be empty"})
		return
	}

	var deployment CreateDeploymentRequest
	err := json.Unmarshal(params.Body, &deployment)
	if err != nil {
		ctx.SetStatusCode(http.StatusInternalServerError)
		enc.Encode(ResponseMessage{Message: err.Error()})
		return
	}

	if deployment.Description == "" {
		ctx.SetStatusCode(http.StatusBadRequest)
		enc.Encode(ResponseMessage{Message: "description is required to create a deployment"})
		return
	}

	if deployment.Data == "" && len(deployment.SecretData) == 0 {
		ctx.SetStatusCode(http.StatusBadRequest)
		enc.Encode(ResponseMessage{Message: "cannot create deployment with empty data"})
		return
	}

	if _, ok := sc.dbconns[params.ProjectKey]; !ok {
		ctx.SetStatusCode(http.StatusInternalServerError)
		enc.Encode(ResponseMessage{Message: "sailor project was not created"})
		return
	}

	resourceKey := params.ResourceName
	differ := diffmod.New()

	var version uint32 = 1
	var warnings []string
	claims := ctx.UserValue("__sailor_claims").(jwt.MapClaims)
	err = sc.dbconns[params.ProjectKey].Update(func(tx *bolt.Tx) error {
		resourceBucket := tx.Bucket([]byte(BUCKET_RESOURCE))
		resBytes := resourceBucket.Get([]byte(resourceKey))
		if resBytes == nil {
			return fmt.Errorf("%s resource not created", resourceKey)
		}

		var resource v1.SailorResource
		if err := json.Unmarshal(resBytes, &resource); err != nil {
			return err
		}

		if resource.Encrypted && len(deployment.SecretData) == 0 {
			return &ValidationError{Msg: "cannot create deployment with empty secret_data for an encrypted resource"}
		}
		if !resource.Encrypted && deployment.Data == "" {
			return &ValidationError{Msg: "cannot create deployment with empty data"}
		}

		if resource.Encrypted && !validateRBAC(claims, "permissions", []string{"create_encrypted"}) {
			return &PermissionError{Msg: "insufficient permissions to create a deployment for an encrypted resource"}
		}

		lang := ""
		if resource.Setting != nil {
			lang = resource.Setting.Lang
		}

		// Enforced independent of whether a Gatekeeper script is attached -
		// a resource that declares a structured Lang (json/yaml/toml) must
		// actually contain content that parses as that format. A lang with
		// no registered decoder (free text, or anything else opaque) has
		// nothing to enforce and always passes.
		if !resource.Encrypted {
			if err := validateStructuredContent(lang, []byte(deployment.Data)); err != nil {
				return &ValidationError{Msg: fmt.Sprintf("content is not valid %s: %s", normalizeLang(lang), err.Error())}
			}
		}

		if script := strings.TrimSpace(resource.GatekeeperScript); script != "" {
			var rs map[string]any
			if resource.Encrypted {
				rs = make(map[string]any, len(deployment.SecretData))
				for k, v := range deployment.SecretData {
					rs[k] = v
				}
			} else {
				rs = decodeForGatekeeper(lang, []byte(deployment.Data))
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

		deploymentBucket := tx.Bucket([]byte(BUCKET_DEPLOYMENT)).Bucket([]byte(resourceKey))
		if deploymentBucket == nil {
			return errors.New("deployment not available, was the resource created?")
		}

		resourceData := deployment.Data
		if resource.Encrypted {
			kek, err := vault.DeriveKEK(sc.setting.SecretKey, []byte(sc.setting.AccessKey))
			if err != nil {
				return err
			}

			secrets := make(map[string]vault.SecretRecord, len(deployment.SecretData))
			for sk, sv := range deployment.SecretData {
				dek, err := vault.GenerateDEK()
				if err != nil {
					return err
				}

				encryptedSv, _, err := vault.EncryptWithDEK(sv, dek)
				if err != nil {
					return err
				}
				encDEK, err := vault.EncryptDEK(dek, kek)
				if err != nil {
					return err
				}

				secrets[sk] = vault.SecretRecord{
					EncryptedSecret: encryptedSv,
					EncryptedDEK:    encDEK,
				}
			}

			b, err := json.Marshal(&secrets)
			if err != nil {
				return err
			}
			resourceData = string(b)
		}

		ver, _ := deploymentBucket.Cursor().Last()
		if ver == nil {
			ver = bige.ByteFromUInt32(1)

			diff := differ.DiffMain("", resourceData, true)
			patchList := differ.PatchMake("", resourceData, diff)
			patch := differ.PatchToText(patchList)

			depBytes, err := json.Marshal(types.Deployment{
				Description: deployment.Description,
				Version:     "1",
				Deployed:    false,
				CreatedAt:   time.Now().Format(time.RFC3339),
				CreatedBy:   claims["email"].(string),
				Diff:        patch,
			})

			if err != nil {
				return err
			}
			if err = deploymentBucket.Put(ver, depBytes); err != nil {
				return err
			}
		} else {
			last := bige.UInt32FromByte(ver)
			if last != uint32(deployment.LocalVersion) {
				return fmt.Errorf("local version is not up to date, current version is %d", last)
			}

			next := last + 1
			version = next

			versionKey := fmt.Sprintf("%s_version", resourceKey)
			builtRes := buildResource(sc.dbconns[params.ProjectKey], resourceKey, versionKey, true, nil)

			diff := differ.DiffMain(builtRes.Content, resourceData, true)
			patchList := differ.PatchMake(builtRes.Content, resourceData, diff)
			patch := differ.PatchToText(patchList)

			depBytes, err := json.Marshal(types.Deployment{
				Description: deployment.Description,
				Version:     fmt.Sprint(next),
				Deployed:    false,
				CreatedAt:   time.Now().Format(time.RFC3339),
				CreatedBy:   claims["email"].(string),
				Diff:        patch,
			})

			if err != nil {
				return err
			}
			if err = deploymentBucket.Put(bige.ByteFromUInt32(next), depBytes); err != nil {
				return err
			}
		}

		// if pin version is present with this deployment we will add it to pin -> version mapping bucket
		if deployment.PinVersion != "" {
			var (
				releaseBucket *bolt.Bucket
				kindBucket    *bolt.Bucket
			)

			if releaseBucket, err = tx.CreateBucketIfNotExists([]byte(BUCKET_RELEASE)); err != nil {
				return err
			}

			// keyed by resourceKey, not kind: two different resources must
			// never share a pin bucket.
			if kindBucket, err = releaseBucket.CreateBucketIfNotExists([]byte(resourceKey)); err != nil {
				return err
			}

			return kindBucket.Put([]byte(deployment.PinVersion), bige.ByteFromUInt32(version))
		}

		return nil
	})

	if err != nil {
		var perr *PermissionError
		if errors.As(err, &perr) {
			ctx.SetStatusCode(http.StatusForbidden)
			enc.Encode(ResponseMessage{Message: perr.Error()})
			return
		}
		var verr *ValidationError
		if errors.As(err, &verr) {
			ctx.SetStatusCode(http.StatusBadRequest)
			enc.Encode(ResponseMessage{Message: verr.Error()})
			return
		}
		sc.Log.Error("error while creating a deployment",
			zap.String("project", params.ProjectKey),
			zap.Error(err))
		ctx.SetStatusCode(http.StatusInternalServerError)
		enc.Encode(ResponseMessage{Message: "unable to create a deployment at the moment, contact your sailor admin."})
		return
	}

	go sc.addAuditEvent(&v1.AuditEvent{
		Namespace: params.Ns,
		App:       params.App,
		Username:  claims["email"].(string),
		Action:    "create_deployment",
		Timestamp: time.Now(),
		Details: map[string]any{
			"resource": resourceKey,
			"version":  version,
		},
	})

	// TODO :: maybe we give proper deployment creation response afterwards..
	enc.Encode(CreateDeploymentResponse{
		Version:  version,
		Warnings: warnings,
	})
}

type CreateDeploymentResponse struct {
	Version  uint32   `json:"version"`
	Warnings []string `json:"warnings,omitempty"`
}
