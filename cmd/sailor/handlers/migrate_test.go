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
	"path/filepath"
	"testing"

	v1 "github.com/sailorhq/sailor/pkg/core/v1"
	bolt "go.etcd.io/bbolt"
)

func TestMigrateSchemaPermissions_RewritesPersistedPermissions(t *testing.T) {
	db, err := bolt.Open(filepath.Join(t.TempDir(), "admin.sail"), 0600, nil)
	if err != nil {
		t.Fatalf("failed to open admin db: %v", err)
	}
	t.Cleanup(func() { db.Close() })

	err = db.Update(func(tx *bolt.Tx) error {
		usersBucket, err := tx.CreateBucket([]byte(BUCKET_USERS))
		if err != nil {
			return err
		}

		alreadyMigrated := DBUser{
			Email:       "already@sailor.dev",
			Permissions: []string{"edit_gatekeeper", "create_dep"},
		}
		unrelated := DBUser{
			Email:       "unrelated@sailor.dev",
			Permissions: []string{"deploy"},
		}
		needsMigration := DBUser{
			Email:       "needs-migration@sailor.dev",
			Permissions: []string{"edit_schema", "view_schema", "create_dep"},
		}

		for _, u := range []DBUser{alreadyMigrated, unrelated, needsMigration} {
			b, err := json.Marshal(u)
			if err != nil {
				return err
			}
			if err := usersBucket.Put([]byte(u.Email), b); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("failed to seed users: %v", err)
	}

	if err := migrateSchemaPermissions(db); err != nil {
		t.Fatalf("migration failed: %v", err)
	}

	var loaded DBUser
	err = db.View(func(tx *bolt.Tx) error {
		v := tx.Bucket([]byte(BUCKET_USERS)).Get([]byte("needs-migration@sailor.dev"))
		return json.Unmarshal(v, &loaded)
	})
	if err != nil {
		t.Fatalf("failed to read back migrated user: %v", err)
	}
	if len(loaded.Permissions) != 3 || loaded.Permissions[0] != "edit_gatekeeper" || loaded.Permissions[1] != "view_gatekeeper" || loaded.Permissions[2] != "create_dep" {
		t.Errorf("expected permissions to be rewritten in place, got %v", loaded.Permissions)
	}

	// running it again must be a no-op - nothing left to rewrite.
	if err := migrateSchemaPermissions(db); err != nil {
		t.Fatalf("second migration run failed: %v", err)
	}
	err = db.View(func(tx *bolt.Tx) error {
		v := tx.Bucket([]byte(BUCKET_USERS)).Get([]byte("needs-migration@sailor.dev"))
		return json.Unmarshal(v, &loaded)
	})
	if err != nil {
		t.Fatalf("failed to read back after second run: %v", err)
	}
	if len(loaded.Permissions) != 3 || loaded.Permissions[0] != "edit_gatekeeper" || loaded.Permissions[1] != "view_gatekeeper" {
		t.Errorf("expected permissions to remain stable on a second run, got %v", loaded.Permissions)
	}
}

func TestMigrateSchemaPermissions_NilDBIsNoOp(t *testing.T) {
	if err := migrateSchemaPermissions(nil); err != nil {
		t.Errorf("expected a nil db to be a no-op, got error: %v", err)
	}
}

func TestMigrateSecretResourceEncryption_BackfillsEncryptedFlag(t *testing.T) {
	db, err := bolt.Open(filepath.Join(t.TempDir(), "project.sail"), 0600, nil)
	if err != nil {
		t.Fatalf("failed to open project db: %v", err)
	}
	t.Cleanup(func() { db.Close() })

	err = db.Update(func(tx *bolt.Tx) error {
		resourceBucket, err := tx.CreateBucket([]byte(BUCKET_RESOURCE))
		if err != nil {
			return err
		}

		// pre-Encrypted-field record: literally absent from the JSON, not
		// just false, to match what old, persisted resources actually look
		// like on disk.
		legacySecret := []byte(`{"gatekeeper_script":"","setting":{"lang":"json"}}`)
		if err := resourceBucket.Put([]byte(KindSecret), legacySecret); err != nil {
			return err
		}

		config := v1.SailorResource{Encrypted: false, Setting: &v1.ResourceSetting{Lang: "json"}}
		b, err := json.Marshal(&config)
		if err != nil {
			return err
		}
		return resourceBucket.Put([]byte(KindConfig), b)
	})
	if err != nil {
		t.Fatalf("failed to seed resources: %v", err)
	}

	if err := migrateSecretResourceEncryption(db); err != nil {
		t.Fatalf("migration failed: %v", err)
	}

	var secret, config v1.SailorResource
	err = db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket([]byte(BUCKET_RESOURCE))
		if err := json.Unmarshal(b.Get([]byte(KindSecret)), &secret); err != nil {
			return err
		}
		return json.Unmarshal(b.Get([]byte(KindConfig)), &config)
	})
	if err != nil {
		t.Fatalf("failed to read back resources: %v", err)
	}

	if !secret.Encrypted {
		t.Error("expected the legacy secret resource to be backfilled with Encrypted: true")
	}
	if config.Encrypted {
		t.Error("expected the config resource to be untouched by the secret-only migration")
	}

	// running it again must be a no-op.
	if err := migrateSecretResourceEncryption(db); err != nil {
		t.Fatalf("second migration run failed: %v", err)
	}
	err = db.View(func(tx *bolt.Tx) error {
		return json.Unmarshal(tx.Bucket([]byte(BUCKET_RESOURCE)).Get([]byte(KindSecret)), &secret)
	})
	if err != nil {
		t.Fatalf("failed to read back after second run: %v", err)
	}
	if !secret.Encrypted {
		t.Error("expected Encrypted to remain true on a second run")
	}
}

func TestMigrateSecretResourceEncryption_NoSecretResourceIsNoOp(t *testing.T) {
	db, err := bolt.Open(filepath.Join(t.TempDir(), "project.sail"), 0600, nil)
	if err != nil {
		t.Fatalf("failed to open project db: %v", err)
	}
	t.Cleanup(func() { db.Close() })

	err = db.Update(func(tx *bolt.Tx) error {
		_, err := tx.CreateBucket([]byte(BUCKET_RESOURCE))
		return err
	})
	if err != nil {
		t.Fatalf("failed to seed empty resource bucket: %v", err)
	}

	if err := migrateSecretResourceEncryption(db); err != nil {
		t.Errorf("expected a project with no secret resource to be a no-op, got error: %v", err)
	}
}

func TestMigrateSecretResourceEncryption_NilDBIsNoOp(t *testing.T) {
	if err := migrateSecretResourceEncryption(nil); err != nil {
		t.Errorf("expected a nil db to be a no-op, got error: %v", err)
	}
}

func TestMigrateSecretResourceEncryption_NoResourceBucketIsNoOp(t *testing.T) {
	db, err := bolt.Open(filepath.Join(t.TempDir(), "project.sail"), 0600, nil)
	if err != nil {
		t.Fatalf("failed to open project db: %v", err)
	}
	t.Cleanup(func() { db.Close() })

	if err := migrateSecretResourceEncryption(db); err != nil {
		t.Errorf("expected a project with no resource bucket at all to be a no-op, got error: %v", err)
	}
}
