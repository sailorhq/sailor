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
	"fmt"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// Migrate ensures every index this package depends on exists. Idempotent --
// creating an index that already exists with the same keys/options is a
// no-op, mirroring pgstore.Migrate's embedded schema.sql being built entirely
// from IF NOT EXISTS statements.
//
// This is the Mongo analogue of DDL: there is no schema to apply beyond
// these indexes (and, for publish_target, the schema validator -- see
// validators.go), since Mongo collections themselves are created lazily on
// first write.
func Migrate(ctx context.Context, db *mongo.Database) error {
	type spec struct {
		collection string
		model      mongo.IndexModel
	}

	specs := []spec{
		{collProjects, mongo.IndexModel{
			Keys:    bson.D{{Key: "ns", Value: 1}, {Key: "app", Value: 1}},
			Options: options.Index().SetUnique(true),
		}},
		{collResources, mongo.IndexModel{
			Keys:    bson.D{{Key: "project_key", Value: 1}, {Key: "name", Value: 1}},
			Options: options.Index().SetUnique(true),
		}},
		{collReleases, mongo.IndexModel{
			Keys:    bson.D{{Key: "project_key", Value: 1}, {Key: "resource", Value: 1}, {Key: "version", Value: 1}},
			Options: options.Index().SetUnique(true),
		}},
		{collDeploymentHistory, mongo.IndexModel{
			Keys: bson.D{{Key: "project_key", Value: 1}, {Key: "resource", Value: 1}, {Key: "version", Value: 1}, {Key: "seq", Value: 1}},
		}},
		{collGatekeeperHistory, mongo.IndexModel{
			Keys: bson.D{{Key: "project_key", Value: 1}, {Key: "resource", Value: 1}, {Key: "seq", Value: 1}},
		}},
		{collAudit, mongo.IndexModel{
			Keys: bson.D{{Key: "seq", Value: -1}},
		}},
		{collAppTokens, mongo.IndexModel{
			Keys: bson.D{{Key: "project_key", Value: 1}, {Key: "created_at", Value: -1}, {Key: "_id", Value: -1}},
		}},
		{collAuthTokens, mongo.IndexModel{
			Keys:    bson.D{{Key: "token_hash", Value: 1}},
			Options: options.Index().SetUnique(true),
		}},
		{collAuthTokens, mongo.IndexModel{
			Keys: bson.D{{Key: "user_email", Value: 1}, {Key: "revoked", Value: 1}},
		}},
		{collPublishIntents, mongo.IndexModel{
			Keys: bson.D{{Key: "project_key", Value: 1}},
		}},
		{collPublishDispatches, mongo.IndexModel{
			Keys:    bson.D{{Key: "intent_id", Value: 1}, {Key: "plug", Value: 1}},
			Options: options.Index().SetUnique(true),
		}},
		{collPublishDispatches, mongo.IndexModel{
			Keys: bson.D{{Key: "intent_id", Value: 1}, {Key: "seq", Value: 1}},
		}},
		{collPublishTargets, mongo.IndexModel{
			Keys:    bson.D{{Key: "project_key", Value: 1}, {Key: "resource", Value: 1}, {Key: "target_uri", Value: 1}},
			Options: options.Index().SetUnique(true),
		}},
		{collConsumerSightings, mongo.IndexModel{
			Keys:    bson.D{{Key: "project_key", Value: 1}, {Key: "resource", Value: 1}, {Key: "consumer", Value: 1}},
			Options: options.Index().SetUnique(true),
		}},
		{collDriftEvents, mongo.IndexModel{
			Keys: bson.D{{Key: "project_key", Value: 1}, {Key: "resource", Value: 1}, {Key: "detected_at", Value: -1}, {Key: "seq", Value: -1}},
		}},
	}

	for _, s := range specs {
		if _, err := db.Collection(s.collection).Indexes().CreateOne(ctx, s.model); err != nil {
			return fmt.Errorf("ensuring index on %s: %w", s.collection, err)
		}
	}

	// collUsers, collSettings and collCounters carry no index of their own, so
	// the loop above never creates them -- they would otherwise only spring
	// into existence lazily, on first write. On older MongoDB versions (4.2),
	// implicitly creating a
	// new collection inside a multi-document transaction is refused outright
	// ((OperationNotSupportedInTransaction) "Cannot create namespace ... in
	// multi-document transaction"), and every one of these three is first
	// touched from inside Store.Begin's transaction in normal operation.
	// MongoDB 4.4+ lifts this restriction, so this loop is a no-op there in
	// everything but name.
	for _, name := range []string{collUsers, collSettings, collCounters} {
		if err := db.CreateCollection(ctx, name); err != nil {
			var cmdErr mongo.CommandError
			if errors.As(err, &cmdErr) && cmdErr.Code == nsExistsErrorCode {
				continue
			}
			return fmt.Errorf("ensuring collection %s exists: %w", name, err)
		}
	}

	return ensurePublishTargetValidator(ctx, db)
}
