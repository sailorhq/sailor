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

// cmd/sailor-migrate performs a one-shot transactional MongoDB replica-set
// cutover from legacy Sailor v1 (shared instance access/secret keys + JWTs)
// to Ideal v1 (server-only SAILOR_MASTER_KEY + HKDF-scoped AES-256-GCM
// envelopes + opaque SHA-256 bearer tokens).
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/sailorhq/sailor/internal/store/mongostore"
	"github.com/sailorhq/sailor/pkg/vault"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

func main() {
	var (
		mongoURI        = flag.String("mongo-uri", os.Getenv("SAILOR_MONGO_URI"), "MongoDB replica-set URI (or SAILOR_MONGO_URI)")
		mongoDB         = flag.String("mongo-db", getenv("SAILOR_MONGO_DB", "sailor"), "MongoDB database name")
		masterKeyRaw    = flag.String("master-key", os.Getenv("SAILOR_MASTER_KEY"), "32-byte base64 or 64-hex SAILOR_MASTER_KEY")
		legacyAccessKey = flag.String("legacy-access-key", "", "optional override for legacy instance access_key")
		legacySecretKey = flag.String("legacy-secret-key", "", "optional override for legacy instance secret_key")
		hostURL         = flag.String("host-url", "", "optional override for instance host_url in generated sailor:// URIs")
		dryRun          = flag.Bool("dry-run", false, "validate all decrypt/re-encrypt round-trips and roll back the MongoDB transaction")
		tokensOut       = flag.String("tokens-out", "./migrated-app-tokens.json", "path to write newly minted per-project opaque app tokens (mode 0600)")
	)
	flag.Parse()

	if *mongoURI == "" {
		fatalf("missing -mongo-uri (or SAILOR_MONGO_URI)")
	}
	if *masterKeyRaw == "" {
		fatalf("missing -master-key (or SAILOR_MASTER_KEY)")
	}

	masterKey, err := vault.ParseMasterKey(*masterKeyRaw)
	if err != nil {
		fatalf("invalid master key: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	client, err := mongo.Connect(mongostore.ClientOptions(*mongoURI))
	if err != nil {
		fatalf("connecting to mongodb: %v", err)
	}
	defer func() { _ = client.Disconnect(context.Background()) }()

	pingCtx, pingCancel := context.WithTimeout(ctx, 10*time.Second)
	err = client.Ping(pingCtx, nil)
	pingCancel()
	if err != nil {
		fatalf("mongodb ping failed: %v", err)
	}

	report, err := Run(ctx, client.Database(*mongoDB), Options{
		MasterKey:       masterKey,
		LegacyAccessKey: *legacyAccessKey,
		LegacySecretKey: *legacySecretKey,
		HostURLOverride: *hostURL,
		DryRun:          *dryRun,
		TokensOut:       *tokensOut,
	})
	if err != nil {
		fatalf("migration failed: %v", err)
	}

	// Do not print raw minted tokens to stdout; only print counts and file path.
	summary := struct {
		DryRun                  bool   `json:"dry_run"`
		InstanceID              string `json:"instance_id"`
		EncryptedResources      int    `json:"encrypted_resources"`
		ReleasesMigrated        int    `json:"releases_migrated"`
		ReleasesAlreadyMigrated int    `json:"releases_already_migrated"`
		SettingsSecretsSealed   int    `json:"settings_secrets_sealed"`
		UsersCleaned            int64  `json:"users_cleaned"`
		LegacyAppTokensRevoked  int64  `json:"legacy_app_tokens_revoked"`
		MintedAppTokens         int    `json:"minted_app_tokens"`
		TokensOut               string `json:"tokens_out,omitempty"`
	}{
		DryRun:                  report.DryRun,
		InstanceID:              report.InstanceID,
		EncryptedResources:      report.EncryptedResources,
		ReleasesMigrated:        report.ReleasesMigrated,
		ReleasesAlreadyMigrated: report.ReleasesAlreadyMigrated,
		SettingsSecretsSealed:   report.SettingsSecretsSealed,
		UsersCleaned:            report.UsersCleaned,
		LegacyAppTokensRevoked:  report.LegacyAppTokensRevoked,
		MintedAppTokens:         len(report.MintedTokens),
	}
	if !report.DryRun && len(report.MintedTokens) > 0 {
		summary.TokensOut = *tokensOut
	}

	b, _ := json.MarshalIndent(summary, "", "  ")
	fmt.Println(string(b))
}

func getenv(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "sailor-migrate: "+format+"\n", args...)
	os.Exit(1)
}
