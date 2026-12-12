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
package mongostore

import (
	"context"
	"errors"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// nsExistsErrorCode is the MongoDB server error code for "collection already
// exists", returned by CreateCollection on every Migrate call after the
// first.
const nsExistsErrorCode = 48

// unauthorizedErrorCode is the MongoDB server error code for "Unauthorized".
// collMod (unlike plain reads/writes) typically needs a dbAdmin-class
// privilege a least-privilege application user may not have -- confirmed in
// practice against a real cluster where the app's own readWrite-scoped user
// could run every other Migrate step but was refused collMod specifically.
const unauthorizedErrorCode = 13

// ensurePublishTargetValidator applies a defense-in-depth $expr validator on
// publish_target mirroring pgstore's two CHECK constraints --
// in_sync_requires_match and unknown_has_reason -- exactly.
//
// This is NOT the primary enforcement point: store.ValidateSyncStateInvariant,
// called by UpsertPublishTarget before this validator is ever reached, is
// what storetest.Run actually exercises, and is what pgstore's own CHECKs are
// themselves redundant with, not a substitute for. A validator written here
// is a second, independently-authored encoding of the same two predicates
// with no test coverage of its own -- keep it a direct, line-by-line mirror
// of the SQL, and treat any mismatch between the two as a bug in THIS
// function, never a reason to touch ValidateSyncStateInvariant.
//
// One encoding difference, noted rather than hidden: Postgres can ask
// "observed_at IS NOT NULL" directly, because pgstore stores a genuinely
// nullable timestamp (nullableTime() converts a zero time.Time to SQL NULL).
// This package stores every time.Time as a plain BSON int64 of nanoseconds
// since the epoch (see timecodec.go) with no null, so "was ObservedAt ever
// set" is instead approximated as "is it after the Unix epoch" -- Sailor has
// no legitimate observation from before 1970, so this is an exact proxy for
// IsZero() in practice, not a loosened check.
func ensurePublishTargetValidator(ctx context.Context, db *mongo.Database) error {
	epoch := int64(0) // 1970-01-01T00:00:00Z, per timecodec.go's zero-time encoding

	inSyncRequiresMatch := bson.D{{Key: "$or", Value: bson.A{
		bson.D{{Key: "$ne", Value: bson.A{"$sync_state", "in_sync"}}},
		bson.D{{Key: "$and", Value: bson.A{
			bson.D{{Key: "$eq", Value: bson.A{"$observed_presence", "present"}}},
			bson.D{{Key: "$eq", Value: bson.A{"$observed_payload_digest", "$desired_payload_digest"}}},
			bson.D{{Key: "$eq", Value: bson.A{"$observed_version", "$desired_version"}}},
			bson.D{{Key: "$gt", Value: bson.A{"$observed_at", epoch}}},
		}}},
	}}}

	unknownHasReason := bson.D{{Key: "$eq", Value: bson.A{
		bson.D{{Key: "$eq", Value: bson.A{"$sync_state", "unknown"}}},
		bson.D{{Key: "$ne", Value: bson.A{"$unknown_reason", "none"}}},
	}}}

	validator := bson.D{{Key: "$expr", Value: bson.D{{Key: "$and", Value: bson.A{
		inSyncRequiresMatch, unknownHasReason,
	}}}}}

	err := db.CreateCollection(ctx, collPublishTargets, options.CreateCollection().SetValidator(validator))
	if err == nil {
		return nil
	}

	var cmdErr mongo.CommandError
	if errors.As(err, &cmdErr) && cmdErr.Code == nsExistsErrorCode {
		// Already exists from a previous Migrate call -- collMod sets the
		// validator on an existing collection, which CreateCollection cannot.
		err = db.RunCommand(ctx, bson.D{
			{Key: "collMod", Value: collPublishTargets},
			{Key: "validator", Value: validator},
		}).Err()
		if err == nil {
			return nil
		}
		cmdErr = mongo.CommandError{}
	}

	// Unauthorized on either command is tolerated, never fatal: as the
	// package comment above explains, this validator is a second,
	// independently-authored encoding of invariants store.
	// ValidateSyncStateInvariant already enforces in application code before
	// a write ever reaches here -- genuine defense-in-depth, not the thing
	// standing between a bad write and a corrupt publish_target row. A
	// least-privilege application DB user (readWrite, no dbAdmin) can run
	// every other step Migrate needs but is refused collMod/createCollection
	// specifically -- that must not take the whole server down on startup.
	if errors.As(err, &cmdErr) && cmdErr.Code == unauthorizedErrorCode {
		return nil
	}
	return err
}
