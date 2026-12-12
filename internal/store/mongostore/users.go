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
	"github.com/sailorhq/sailor/internal/store"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// userDoc's PasswordHash is a plain []byte, not the store.User's fixed-size
// [32]byte -- the driver's default codec would otherwise try to marshal a Go
// array as a BSON array of 32 integers (the exact behavior the store.User
// doc comment calls out Go's own JSON marshaling as doing); converting to a
// slice explicitly here sidesteps that and stores real BSON binary.
type userDoc struct {
	ID           string   `bson:"_id"` // email
	Username     string   `bson:"username"`
	PasswordHash []byte   `bson:"password_hash"`
	Permissions  []string `bson:"permissions"`
	Roles        []string `bson:"roles"`
	AllowedApps  []string `bson:"allowed_apps"`
	Token        string   `bson:"token"`
	Fingerprint  string   `bson:"fingerprint"`
}

// PutUser is a full upsert by email -- every field is replaced on conflict
// except the id (email) itself, mirroring pgstore's
// ON CONFLICT (email) DO UPDATE SET <every other column>.
func (t *mongoTx) PutUser(u store.User) error {
	doc := userDoc{
		ID: u.Email, Username: u.Username, PasswordHash: append([]byte(nil), u.PasswordHash[:]...),
		Permissions: nonNil(u.Permissions), Roles: nonNil(u.Roles), AllowedApps: nonNil(u.AllowedApps),
		Token: u.Token, Fingerprint: u.Fingerprint,
	}
	_, err := t.coll(collUsers).ReplaceOne(t.ctx,
		bson.D{{Key: "_id", Value: u.Email}}, doc, options.Replace().SetUpsert(true))
	return err
}

func (t *mongoTx) GetUser(email string) (store.User, error) {
	var doc userDoc
	err := t.coll(collUsers).FindOne(t.ctx, bson.D{{Key: "_id", Value: email}}).Decode(&doc)
	if err != nil {
		return store.User{}, notFound(err, "user %q", email)
	}
	u := store.User{
		Email: doc.ID, Username: doc.Username, Permissions: doc.Permissions,
		Roles: doc.Roles, AllowedApps: doc.AllowedApps, Token: doc.Token, Fingerprint: doc.Fingerprint,
	}
	copy(u.PasswordHash[:], doc.PasswordHash)
	return u, nil
}

// nonNil turns a nil slice into an empty one before writing -- not strictly
// required by the Mongo driver the way pgstore's nonNil() works around a
// Postgres NOT NULL text[] rejecting a bound nil, but kept for behavioral
// parity: a caller reading this field back should see [] both backends, not
// [] from one and null from the other.
func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
