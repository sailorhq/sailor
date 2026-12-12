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
	"time"

	"github.com/sailorhq/sailor/internal/store"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// --- deployment history ---

type deploymentHistoryDoc struct {
	ProjectKey   string    `bson:"project_key"`
	Resource     string    `bson:"resource"`
	Version      uint32    `bson:"version"`
	DeployedBy   string    `bson:"deployed_by"`
	DeployedAt   time.Time `bson:"deployed_at"`
	IsRollback   bool      `bson:"is_rollback"`
	RollbackFrom uint32    `bson:"rollback_from"`
	RollbackTo   uint32    `bson:"rollback_to"`
	Seq          int64     `bson:"seq"`
}

// AppendDeploymentHistory is keyed by (resource, version), NOT version
// alone -- v0 keyed history buckets by version number alone, so two
// different resources reaching the same version collided (BREAK-002).
func (t *mongoTx) AppendDeploymentHistory(key store.ProjectKey, resource string, e store.DeploymentHistoryEntry) error {
	seq, err := nextSeq(t.ctx, t.db, collDeploymentHistory)
	if err != nil {
		return err
	}
	deployedAt := e.DeployedAt
	if deployedAt.IsZero() {
		deployedAt = time.Now().UTC()
	}
	doc := deploymentHistoryDoc{
		ProjectKey: string(key), Resource: resource, Version: e.Version, DeployedBy: e.DeployedBy,
		DeployedAt: deployedAt, IsRollback: e.IsRollback, RollbackFrom: e.RollbackFrom, RollbackTo: e.RollbackTo,
		Seq: seq,
	}
	_, err = t.coll(collDeploymentHistory).InsertOne(t.ctx, doc)
	return err
}

// ListDeploymentHistory: oldest first. Sorted on seq (the ordering
// authority), never on DeployedAt -- two activations can share an instant.
func (t *mongoTx) ListDeploymentHistory(key store.ProjectKey, resource string, version uint32) ([]store.DeploymentHistoryEntry, error) {
	cur, err := t.coll(collDeploymentHistory).Find(t.ctx, bson.D{
		{Key: "project_key", Value: string(key)}, {Key: "resource", Value: resource}, {Key: "version", Value: version},
	}, options.Find().SetSort(bson.D{{Key: "seq", Value: 1}}))
	if err != nil {
		return nil, err
	}
	defer cur.Close(t.ctx)

	out := []store.DeploymentHistoryEntry{}
	for cur.Next(t.ctx) {
		var doc deploymentHistoryDoc
		if err := cur.Decode(&doc); err != nil {
			return nil, err
		}
		out = append(out, store.DeploymentHistoryEntry{
			Version: doc.Version, DeployedBy: doc.DeployedBy, DeployedAt: doc.DeployedAt,
			IsRollback: doc.IsRollback, RollbackFrom: doc.RollbackFrom, RollbackTo: doc.RollbackTo,
		})
	}
	return out, cur.Err()
}

// --- gatekeeper script history ---

type gatekeeperHistoryDoc struct {
	ProjectKey string    `bson:"project_key"`
	Resource   string    `bson:"resource"`
	Script     string    `bson:"script"`
	UpdatedBy  string    `bson:"updated_by"`
	UpdatedAt  time.Time `bson:"updated_at"`
	Seq        int64     `bson:"seq"`
}

func (t *mongoTx) AppendGatekeeperHistory(key store.ProjectKey, resource string, e store.GatekeeperHistoryEntry) error {
	seq, err := nextSeq(t.ctx, t.db, collGatekeeperHistory)
	if err != nil {
		return err
	}
	updatedAt := e.UpdatedAt
	if updatedAt.IsZero() {
		updatedAt = time.Now().UTC()
	}
	doc := gatekeeperHistoryDoc{
		ProjectKey: string(key), Resource: resource, Script: e.Script, UpdatedBy: e.UpdatedBy,
		UpdatedAt: updatedAt, Seq: seq,
	}
	_, err = t.coll(collGatekeeperHistory).InsertOne(t.ctx, doc)
	return err
}

// ListGatekeeperHistory: newest first -- the OPPOSITE order convention from
// deployment history. Both orderings are wire contracts, neither arbitrary.
func (t *mongoTx) ListGatekeeperHistory(key store.ProjectKey, resource string) ([]store.GatekeeperHistoryEntry, error) {
	cur, err := t.coll(collGatekeeperHistory).Find(t.ctx, bson.D{
		{Key: "project_key", Value: string(key)}, {Key: "resource", Value: resource},
	}, options.Find().SetSort(bson.D{{Key: "seq", Value: -1}}))
	if err != nil {
		return nil, err
	}
	defer cur.Close(t.ctx)

	out := []store.GatekeeperHistoryEntry{}
	for cur.Next(t.ctx) {
		var doc gatekeeperHistoryDoc
		if err := cur.Decode(&doc); err != nil {
			return nil, err
		}
		out = append(out, store.GatekeeperHistoryEntry{Script: doc.Script, UpdatedBy: doc.UpdatedBy, UpdatedAt: doc.UpdatedAt})
	}
	return out, cur.Err()
}
