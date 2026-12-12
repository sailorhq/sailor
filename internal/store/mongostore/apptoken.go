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

type appTokenDoc struct {
	ID         string    `bson:"_id"` // the JWT jti, the revocation key
	ProjectKey string    `bson:"project_key"`
	Note       string    `bson:"note"`
	CreatedAt  time.Time `bson:"created_at"`
	ExpiresAt  time.Time `bson:"expires_at"`
	Revoked    bool      `bson:"revoked"`
	Signed     string    `bson:"signed"`
}

// PutAppToken upserts by ID. project_key and created_at are only ever set on
// insert ($setOnInsert) -- immutable after first write, mirroring pgstore's
// ON CONFLICT (id) DO UPDATE SET note=,expires_at=,revoked=,signed= (which
// deliberately leaves project_id/created_at out of the update branch).
// Revocation is PutAppToken called again with Revoked=true -- an in-place
// update, never a delete, so the record survives for audit and a presented
// token stays distinguishable from one that never existed.
func (t *mongoTx) PutAppToken(key store.ProjectKey, tok store.AppToken) error {
	createdAt := tok.CreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}
	_, err := t.coll(collAppTokens).UpdateOne(t.ctx,
		bson.D{{Key: "_id", Value: tok.ID}},
		bson.D{
			{Key: "$set", Value: bson.D{
				{Key: "note", Value: tok.Note},
				{Key: "expires_at", Value: tok.ExpiresAt},
				{Key: "revoked", Value: tok.Revoked},
				{Key: "signed", Value: tok.Signed},
			}},
			{Key: "$setOnInsert", Value: bson.D{
				{Key: "project_key", Value: string(key)},
				{Key: "created_at", Value: createdAt},
			}},
		},
		options.UpdateOne().SetUpsert(true),
	)
	return err
}

// GetAppToken is SCOPED to the project -- a token id that exists but belongs
// to a different project 404s rather than leaking cross-project, exactly
// like pgstore's WHERE project_id=$1 AND id=$2.
func (t *mongoTx) GetAppToken(key store.ProjectKey, id string) (store.AppToken, error) {
	var doc appTokenDoc
	err := t.coll(collAppTokens).FindOne(t.ctx,
		bson.D{{Key: "_id", Value: id}, {Key: "project_key", Value: string(key)}}).Decode(&doc)
	if err != nil {
		return store.AppToken{}, notFound(err, "app token %q in %q", id, key)
	}
	return store.AppToken{
		ID: doc.ID, Note: doc.Note, CreatedAt: doc.CreatedAt, ExpiresAt: doc.ExpiresAt,
		Revoked: doc.Revoked, Signed: doc.Signed,
	}, nil
}

// ListAppTokens: newest first by CreatedAt, tiebroken on _id (the jti
// string) lexicographically -- pgstore itself tiebreaks on the string id,
// not a sequence, so this needs no seq counter.
func (t *mongoTx) ListAppTokens(key store.ProjectKey) ([]store.AppToken, error) {
	cur, err := t.coll(collAppTokens).Find(t.ctx,
		bson.D{{Key: "project_key", Value: string(key)}},
		options.Find().SetSort(bson.D{{Key: "created_at", Value: -1}, {Key: "_id", Value: -1}}))
	if err != nil {
		return nil, err
	}
	defer cur.Close(t.ctx)

	out := []store.AppToken{}
	for cur.Next(t.ctx) {
		var doc appTokenDoc
		if err := cur.Decode(&doc); err != nil {
			return nil, err
		}
		out = append(out, store.AppToken{
			ID: doc.ID, Note: doc.Note, CreatedAt: doc.CreatedAt, ExpiresAt: doc.ExpiresAt,
			Revoked: doc.Revoked, Signed: doc.Signed,
		})
	}
	return out, cur.Err()
}
