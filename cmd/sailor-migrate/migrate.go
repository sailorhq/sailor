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

package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/sailorhq/sailor/internal/api"
	"github.com/sailorhq/sailor/internal/store"
	"github.com/sailorhq/sailor/internal/store/mongostore"
	"github.com/sailorhq/sailor/pkg/vault"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

const (
	collProjects   = "project"
	collResources  = "resource"
	collReleases   = "resource_version"
	collUsers      = "sailor_user"
	collSettings   = "instance_settings"
	collAppTokens  = "app_token"
	collAuthTokens = "auth_token"

	settingsSingletonID = "singleton"
	settingsOIDCScope   = "settings:oidc"
	settingsS3Scope     = "settings:s3"
)

// Options controls a MongoDB cutover migration run.
type Options struct {
	MasterKey       []byte
	LegacyAccessKey string
	LegacySecretKey string
	HostURLOverride string
	DryRun          bool
	TokensOut       string
}

// MintedProjectToken is written to the operator output file (mode 0600) so
// services can be reconfigured with their new credential-less SAILOR_URI and
// opaque project-scoped SAILOR_TOKEN.
type MintedProjectToken struct {
	SailorURI   string `json:"sailor_uri"`
	SailorToken string `json:"sailor_token"`
	TokenID     string `json:"token_id"`
	ExpiresAt   string `json:"expires_at"`
}

// Report summarizes everything migrated (or simulated on -dry-run).
type Report struct {
	DryRun                  bool                          `json:"dry_run"`
	InstanceID              string                        `json:"instance_id"`
	EncryptedResources      int                           `json:"encrypted_resources"`
	ReleasesMigrated        int                           `json:"releases_migrated"`
	ReleasesAlreadyMigrated int                           `json:"releases_already_migrated"`
	SettingsSecretsSealed   int                           `json:"settings_secrets_sealed"`
	UsersCleaned            int64                         `json:"users_cleaned"`
	LegacyAppTokensRevoked  int64                         `json:"legacy_app_tokens_revoked"`
	MintedTokens            map[string]MintedProjectToken `json:"minted_tokens"`
}

var errDryRunRollback = errors.New("dry-run rollback")

type legacySettingsDoc struct {
	ID         string         `bson:"_id"`
	InstanceID string         `bson:"instance_id"`
	KeyCanary  string         `bson:"key_canary"`
	AccessKey  string         `bson:"access_key"`
	SecretKey  string         `bson:"secret_key"`
	TokenKey   string         `bson:"token_key"`
	HostURL    string         `bson:"host_url"`
	Raw        map[string]any `bson:"raw"`
}

type migrateResourceDoc struct {
	ProjectKey string `bson:"project_key"`
	Name       string `bson:"name"`
	Encrypted  bool   `bson:"encrypted"`
}

type migrateReleaseDoc struct {
	ProjectKey string `bson:"project_key"`
	Resource   string `bson:"resource"`
	Version    uint32 `bson:"version"`
	Content    []byte `bson:"content"`
}

type migrateProjectDoc struct {
	ID  string `bson:"_id"`
	Ns  string `bson:"ns"`
	App string `bson:"app"`
}

// Run executes the Ideal v1 cutover migration against a MongoDB replica set
// inside a single multi-document ACID transaction. It is idempotent and, when
// opts.DryRun is true, validates every decrypt/re-encrypt round-trip and rolls
// back the transaction without persisting any changes.
func Run(ctx context.Context, db *mongo.Database, opts Options) (Report, error) {
	if len(opts.MasterKey) < vault.MinMasterKeyBytes {
		return Report{}, fmt.Errorf("master key must be at least %d bytes, got %d", vault.MinMasterKeyBytes, len(opts.MasterKey))
	}

	if !opts.DryRun {
		if err := mongostore.Migrate(ctx, db); err != nil {
			return Report{}, fmt.Errorf("ensuring mongodb indexes: %w", err)
		}
	}

	canary := vault.MasterKeyCanary(opts.MasterKey)
	report := Report{
		DryRun:       opts.DryRun,
		MintedTokens: map[string]MintedProjectToken{},
	}

	sess, err := db.Client().StartSession()
	if err != nil {
		return Report{}, fmt.Errorf("starting mongodb session: %w", err)
	}
	defer sess.EndSession(ctx)

	_, err = sess.WithTransaction(ctx, func(txCtx context.Context) (any, error) {
		// Reset report on retry (MongoDB WriteConflict retries the callback).
		report = Report{
			DryRun:       opts.DryRun,
			MintedTokens: map[string]MintedProjectToken{},
		}

		// 1. Read instance_settings singleton.
		var sdoc legacySettingsDoc
		settingsFound := true
		if err := db.Collection(collSettings).FindOne(txCtx, bson.D{{Key: "_id", Value: settingsSingletonID}}).Decode(&sdoc); err != nil {
			if errors.Is(err, mongo.ErrNoDocuments) {
				settingsFound = false
			} else {
				return nil, fmt.Errorf("reading instance_settings: %w", err)
			}
		}

		if sdoc.KeyCanary != "" && subtle.ConstantTimeCompare([]byte(sdoc.KeyCanary), []byte(canary)) != 1 {
			return nil, errors.New("database is already migrated with a different SAILOR_MASTER_KEY")
		}

		legacyAK := opts.LegacyAccessKey
		if legacyAK == "" {
			legacyAK = sdoc.AccessKey
		}
		legacySK := opts.LegacySecretKey
		if legacySK == "" {
			legacySK = sdoc.SecretKey
		}
		hostURL := opts.HostURLOverride
		if hostURL == "" {
			hostURL = sdoc.HostURL
		}

		// 2. Re-encrypt all encrypted resources' releases.
		resCur, err := db.Collection(collResources).Find(
			txCtx,
			bson.D{{Key: "encrypted", Value: true}},
			options.Find().SetSort(bson.D{{Key: "project_key", Value: 1}, {Key: "name", Value: 1}}),
		)
		if err != nil {
			return nil, fmt.Errorf("listing encrypted resources: %w", err)
		}
		var encResources []migrateResourceDoc
		if err := resCur.All(txCtx, &encResources); err != nil {
			return nil, fmt.Errorf("decoding encrypted resources: %w", err)
		}
		report.EncryptedResources = len(encResources)

		for _, r := range encResources {
			scope := api.SecretScope(store.ProjectKey(r.ProjectKey), r.Name)
			relCur, err := db.Collection(collReleases).Find(
				txCtx,
				bson.D{{Key: "project_key", Value: r.ProjectKey}, {Key: "resource", Value: r.Name}},
				options.Find().SetSort(bson.D{{Key: "version", Value: 1}}),
			)
			if err != nil {
				return nil, fmt.Errorf("listing releases for %s/%s: %w", r.ProjectKey, r.Name, err)
			}
			var releases []migrateReleaseDoc
			if err := relCur.All(txCtx, &releases); err != nil {
				return nil, fmt.Errorf("decoding releases for %s/%s: %w", r.ProjectKey, r.Name, err)
			}

			var prevContent []byte
			for _, rel := range releases {
				newContent, migrated, err := reencryptReleaseContent(rel.Content, legacySK, legacyAK, opts.MasterKey, scope)
				if err != nil {
					return nil, fmt.Errorf("migrating %s/%s v%d: %w", r.ProjectKey, r.Name, rel.Version, err)
				}
				if migrated {
					report.ReleasesMigrated++
				} else {
					report.ReleasesAlreadyMigrated++
				}

				diff := store.MakeDiff(prevContent, newContent)
				if err := store.VerifyDiff(prevContent, newContent, diff); err != nil {
					return nil, fmt.Errorf("verifying diff for %s/%s v%d: %w", r.ProjectKey, r.Name, rel.Version, err)
				}

				if migrated {
					if _, err := db.Collection(collReleases).UpdateOne(
						txCtx,
						bson.D{
							{Key: "project_key", Value: r.ProjectKey},
							{Key: "resource", Value: r.Name},
							{Key: "version", Value: rel.Version},
						},
						bson.D{{Key: "$set", Value: bson.D{
							{Key: "content", Value: newContent},
							{Key: "content_digest", Value: store.Digest(newContent)},
							{Key: "diff", Value: diff},
						}}},
					); err != nil {
						return nil, fmt.Errorf("updating release %s/%s v%d: %w", r.ProjectKey, r.Name, rel.Version, err)
					}
				}
				prevContent = newContent
			}
		}

		// 3. Seal OIDC client_secret and S3 secretKey in instance_settings.raw
		// and replace legacy instance keys with instance_id + key_canary.
		if sdoc.Raw == nil {
			sdoc.Raw = map[string]any{}
		}
		sealedCount, err := sealSettingsSecrets(sdoc.Raw, opts.MasterKey)
		if err != nil {
			return nil, fmt.Errorf("sealing settings secrets: %w", err)
		}
		report.SettingsSecretsSealed = sealedCount

		instanceID := sdoc.InstanceID
		if instanceID == "" {
			instanceID, err = randomHex("inst", 12)
			if err != nil {
				return nil, err
			}
		}
		report.InstanceID = instanceID

		if settingsFound {
			if _, err := db.Collection(collSettings).UpdateOne(
				txCtx,
				bson.D{{Key: "_id", Value: settingsSingletonID}},
				bson.D{
					{Key: "$set", Value: bson.D{
						{Key: "instance_id", Value: instanceID},
						{Key: "key_canary", Value: canary},
						{Key: "host_url", Value: hostURL},
						{Key: "raw", Value: sdoc.Raw},
					}},
					{Key: "$unset", Value: bson.D{
						{Key: "access_key", Value: ""},
						{Key: "secret_key", Value: ""},
						{Key: "token_key", Value: ""},
					}},
				},
			); err != nil {
				return nil, fmt.Errorf("updating instance_settings: %w", err)
			}
		} else {
			if _, err := db.Collection(collSettings).InsertOne(txCtx, bson.D{
				{Key: "_id", Value: settingsSingletonID},
				{Key: "instance_id", Value: instanceID},
				{Key: "key_canary", Value: canary},
				{Key: "host_url", Value: hostURL},
				{Key: "raw", Value: sdoc.Raw},
			}); err != nil {
				return nil, fmt.Errorf("inserting instance_settings: %w", err)
			}
		}

		// 4. Remove legacy OIDC token & fingerprint fields from sailor_user
		// (preserving password_hash for transparent Argon2id upgrade on login).
		userRes, err := db.Collection(collUsers).UpdateMany(
			txCtx,
			bson.D{},
			bson.D{{Key: "$unset", Value: bson.D{
				{Key: "token", Value: ""},
				{Key: "fingerprint", Value: ""},
			}}},
		)
		if err != nil {
			return nil, fmt.Errorf("cleaning sailor_user docs: %w", err)
		}
		report.UsersCleaned = userRes.ModifiedCount

		// 5. Revoke legacy JWT app tokens and strip signed field.
		tokRes, err := db.Collection(collAppTokens).UpdateMany(
			txCtx,
			bson.D{{Key: "$or", Value: bson.A{
				bson.D{{Key: "signed", Value: bson.D{{Key: "$exists", Value: true}}}},
				bson.D{{Key: "token_hash", Value: bson.D{{Key: "$exists", Value: false}}}},
				bson.D{{Key: "token_hash", Value: ""}},
			}}},
			bson.D{
				{Key: "$set", Value: bson.D{{Key: "revoked", Value: true}}},
				{Key: "$unset", Value: bson.D{{Key: "signed", Value: ""}}},
			},
		)
		if err != nil {
			return nil, fmt.Errorf("revoking legacy app tokens: %w", err)
		}
		report.LegacyAppTokensRevoked = tokRes.ModifiedCount

		// 6. Mint one fresh opaque slr_app_ token per project that does not
		// already have an active opaque app token (idempotent on re-run).
		projCur, err := db.Collection(collProjects).Find(
			txCtx,
			bson.D{},
			options.Find().SetSort(bson.D{{Key: "ns", Value: 1}, {Key: "app", Value: 1}}),
		)
		if err != nil {
			return nil, fmt.Errorf("listing projects: %w", err)
		}
		var projects []migrateProjectDoc
		if err := projCur.All(txCtx, &projects); err != nil {
			return nil, fmt.Errorf("decoding projects: %w", err)
		}

		now := time.Now().UTC()
		expires := now.Add(api.AppTokenValidity)

		for _, pr := range projects {
			existingActive, err := db.Collection(collAuthTokens).CountDocuments(txCtx, bson.D{
				{Key: "kind", Value: string(store.AuthTokenApp)},
				{Key: "project_key", Value: pr.ID},
				{Key: "revoked", Value: false},
			})
			if err != nil {
				return nil, fmt.Errorf("checking active app tokens for %s: %w", pr.ID, err)
			}
			if existingActive > 0 {
				continue
			}

			tokID, err := randomHex("apptok", 12)
			if err != nil {
				return nil, err
			}
			rawTok, hash, err := api.GenerateOpaqueToken(api.TokenPrefixApp)
			if err != nil {
				return nil, err
			}

			if _, err := db.Collection(collAuthTokens).InsertOne(txCtx, bson.D{
				{Key: "_id", Value: tokID},
				{Key: "token_hash", Value: hash},
				{Key: "kind", Value: string(store.AuthTokenApp)},
				{Key: "user_email", Value: ""},
				{Key: "project_key", Value: pr.ID},
				{Key: "note", Value: "migrated to ideal v1"},
				{Key: "created_at", Value: now},
				{Key: "expires_at", Value: expires},
				{Key: "revoked", Value: false},
			}); err != nil {
				return nil, fmt.Errorf("inserting auth_token for %s: %w", pr.ID, err)
			}

			if _, err := db.Collection(collAppTokens).InsertOne(txCtx, bson.D{
				{Key: "_id", Value: tokID},
				{Key: "project_key", Value: pr.ID},
				{Key: "token_hash", Value: hash},
				{Key: "note", Value: "migrated to ideal v1"},
				{Key: "created_at", Value: now},
				{Key: "expires_at", Value: expires},
				{Key: "revoked", Value: false},
			}); err != nil {
				return nil, fmt.Errorf("inserting app_token for %s: %w", pr.ID, err)
			}

			report.MintedTokens[pr.ID] = MintedProjectToken{
				SailorURI:   fmt.Sprintf("sailor://%s/%s/%s", hostURL, pr.Ns, pr.App),
				SailorToken: rawTok,
				TokenID:     tokID,
				ExpiresAt:   expires.Format(time.RFC3339),
			}
		}

		if opts.DryRun {
			return nil, errDryRunRollback
		}
		return nil, nil
	})
	if err != nil {
		if errors.Is(err, errDryRunRollback) {
			return report, nil
		}
		return Report{}, err
	}

	if opts.TokensOut != "" && len(report.MintedTokens) > 0 {
		if err := writeTokensFile(opts.TokensOut, report.MintedTokens); err != nil {
			return report, fmt.Errorf("writing minted tokens output file: %w", err)
		}
	}

	return report, nil
}

// reencryptReleaseContent converts a single encrypted release from legacy
// map[string]vault.SecretRecord format to a versioned vault.ScopedEnvelope,
// verifying the round-trip decrypt before returning. If content is already a
// valid ScopedEnvelope for scope under masterKey, it returns migrated=false.
func reencryptReleaseContent(content []byte, legacySecretKey, legacyAccessKey string, masterKey []byte, scope string) (out []byte, migrated bool, err error) {
	if vault.IsScopedEnvelope(content) {
		if _, err := vault.OpenScoped(masterKey, scope, content); err != nil {
			return nil, false, fmt.Errorf("existing scoped envelope failed verification: %w", err)
		}
		return content, false, nil
	}

	if legacyAccessKey == "" || legacySecretKey == "" {
		return nil, false, errors.New("legacy access_key and secret_key are required to decrypt pre-cutover release")
	}

	secrets, err := vault.DecryptSecretData(content, legacySecretKey, legacyAccessKey)
	if err != nil {
		return nil, false, fmt.Errorf("decrypting legacy secret data: %w", err)
	}
	plainJSON, err := json.Marshal(secrets)
	if err != nil {
		return nil, false, fmt.Errorf("marshalling canonical secret JSON: %w", err)
	}

	sealed, err := vault.SealScoped(masterKey, scope, plainJSON)
	if err != nil {
		return nil, false, fmt.Errorf("sealing scoped envelope: %w", err)
	}

	opened, err := vault.OpenScoped(masterKey, scope, sealed)
	if err != nil {
		return nil, false, fmt.Errorf("round-trip verification failed: %w", err)
	}
	if !bytes.Equal(opened, plainJSON) {
		return nil, false, errors.New("round-trip verification plaintext mismatch")
	}

	return sealed, true, nil
}

// sealSettingsSecrets seals plaintext oidc.client_secret and s3.secretKey in
// place within raw and verifies each round-trip. Already-sealed envelopes are
// verified and skipped.
func sealSettingsSecrets(raw map[string]any, masterKey []byte) (int, error) {
	sealedCount := 0
	targets := []struct {
		block string
		field string
		scope string
	}{
		{"oidc", "client_secret", settingsOIDCScope},
		{"s3", "secretKey", settingsS3Scope},
	}

	for _, t := range targets {
		blockMap, ok := asStringMap(raw[t.block])
		if !ok {
			continue
		}
		val, _ := blockMap[t.field].(string)
		if val == "" {
			continue
		}
		if vault.IsScopedEnvelope([]byte(val)) {
			if _, err := vault.OpenScoped(masterKey, t.scope, []byte(val)); err != nil {
				return 0, fmt.Errorf("verifying existing sealed %s.%s: %w", t.block, t.field, err)
			}
			continue
		}
		sealed, err := vault.SealScoped(masterKey, t.scope, []byte(val))
		if err != nil {
			return 0, fmt.Errorf("sealing %s.%s: %w", t.block, t.field, err)
		}
		opened, err := vault.OpenScoped(masterKey, t.scope, sealed)
		if err != nil || string(opened) != val {
			return 0, fmt.Errorf("round-trip verification failed for %s.%s", t.block, t.field)
		}
		blockMap[t.field] = string(sealed)
		raw[t.block] = blockMap
		sealedCount++
	}
	return sealedCount, nil
}

// asStringMap handles both map[string]any and bson.D decoded from MongoDB.
func asStringMap(v any) (map[string]any, bool) {
	switch m := v.(type) {
	case map[string]any:
		return m, true
	case bson.M:
		return map[string]any(m), true
	case bson.D:
		out := make(map[string]any, len(m))
		for _, elem := range m {
			out[elem.Key] = elem.Value
		}
		return out, true
	default:
		return nil, false
	}
}

func writeTokensFile(path string, tokens map[string]MintedProjectToken) error {
	dir := filepath.Dir(path)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0700); err != nil {
			return err
		}
	}

	b, err := json.MarshalIndent(tokens, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')

	tmp, err := os.CreateTemp(dir, ".migrated-tokens-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(0600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(b); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return os.Chmod(path, 0600)
}

func randomHex(prefix string, nBytes int) (string, error) {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return prefix + "-" + hex.EncodeToString(b), nil
}
