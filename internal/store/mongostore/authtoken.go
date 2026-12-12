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
	"fmt"
	"time"

	"github.com/sailorhq/sailor/internal/store"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

type authTokenDoc struct {
	ID         string    `bson:"_id"`
	TokenHash  string    `bson:"token_hash"`
	Kind       string    `bson:"kind"`
	UserEmail  string    `bson:"user_email"`
	ProjectKey string    `bson:"project_key"`
	Note       string    `bson:"note"`
	CreatedAt  time.Time `bson:"created_at"`
	ExpiresAt  time.Time `bson:"expires_at"`
	Revoked    bool      `bson:"revoked"`
}

func (t *mongoTx) PutAuthToken(tok store.AuthToken) error {
	createdAt := tok.CreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}
	_, err := t.coll(collAuthTokens).UpdateOne(t.ctx,
		bson.D{{Key: "_id", Value: tok.ID}},
		bson.D{
			{Key: "$set", Value: bson.D{
				{Key: "token_hash", Value: tok.TokenHash},
				{Key: "kind", Value: string(tok.Kind)},
				{Key: "user_email", Value: tok.UserEmail},
				{Key: "project_key", Value: string(tok.ProjectKey)},
				{Key: "note", Value: tok.Note},
				{Key: "expires_at", Value: tok.ExpiresAt},
				{Key: "revoked", Value: tok.Revoked},
			}},
			{Key: "$setOnInsert", Value: bson.D{
				{Key: "created_at", Value: createdAt},
			}},
		},
		options.UpdateOne().SetUpsert(true),
	)
	if mongo.IsDuplicateKeyError(err) {
		return fmt.Errorf("%w: auth token hash already exists", store.ErrAlreadyExists)
	}
	return err
}

func (t *mongoTx) GetAuthTokenByHash(tokenHash string) (store.AuthToken, error) {
	var doc authTokenDoc
	err := t.coll(collAuthTokens).FindOne(t.ctx,
		bson.D{{Key: "token_hash", Value: tokenHash}}).Decode(&doc)
	if err != nil {
		return store.AuthToken{}, notFound(err, "auth token")
	}
	return store.AuthToken{
		ID:         doc.ID,
		TokenHash:  doc.TokenHash,
		Kind:       store.AuthTokenKind(doc.Kind),
		UserEmail:  doc.UserEmail,
		ProjectKey: store.ProjectKey(doc.ProjectKey),
		Note:       doc.Note,
		CreatedAt:  doc.CreatedAt,
		ExpiresAt:  doc.ExpiresAt,
		Revoked:    doc.Revoked,
	}, nil
}

func (t *mongoTx) RevokeAuthToken(id string) error {
	res, err := t.coll(collAuthTokens).UpdateOne(t.ctx,
		bson.D{{Key: "_id", Value: id}},
		bson.D{{Key: "$set", Value: bson.D{{Key: "revoked", Value: true}}}},
	)
	if err != nil {
		return err
	}
	if res.MatchedCount == 0 {
		return fmt.Errorf("%w: auth token %q", store.ErrNotFound, id)
	}
	return nil
}

func (t *mongoTx) RevokeUserTokens(email string) error {
	_, err := t.coll(collAuthTokens).UpdateMany(t.ctx,
		bson.D{{Key: "kind", Value: string(store.AuthTokenUser)}, {Key: "user_email", Value: email}},
		bson.D{{Key: "$set", Value: bson.D{{Key: "revoked", Value: true}}}},
	)
	return err
}
