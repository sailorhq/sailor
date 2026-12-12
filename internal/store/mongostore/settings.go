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

// instance_settings is a singleton, mirroring Postgres's
// `only_row boolean PRIMARY KEY DEFAULT true CHECK (only_row)` -- here, a
// fixed, well-known _id that every read/write agrees on, so "the settings"
// is never ambiguous.
type settingsDoc struct {
	ID        string         `bson:"_id"`
	AccessKey string         `bson:"access_key"`
	SecretKey string         `bson:"secret_key"`
	TokenKey  string         `bson:"token_key"`
	HostURL   string         `bson:"host_url"`
	Raw       map[string]any `bson:"raw"`
}

func (t *mongoTx) GetSettings() (store.InstanceSettings, error) {
	var doc settingsDoc
	err := t.coll(collSettings).FindOne(t.ctx, bson.D{{Key: "_id", Value: settingsSingletonID}}).Decode(&doc)
	if err != nil {
		return store.InstanceSettings{}, notFound(err, "instance settings")
	}
	return store.InstanceSettings{
		AccessKey: doc.AccessKey, SecretKey: doc.SecretKey, TokenKey: doc.TokenKey,
		HostURL: doc.HostURL, Raw: nonNilMap(doc.Raw),
	}, nil
}

func (t *mongoTx) PutSettings(s store.InstanceSettings) error {
	doc := settingsDoc{
		ID: settingsSingletonID, AccessKey: s.AccessKey, SecretKey: s.SecretKey,
		TokenKey: s.TokenKey, HostURL: s.HostURL, Raw: nonNilMap(s.Raw),
	}
	_, err := t.coll(collSettings).ReplaceOne(t.ctx,
		bson.D{{Key: "_id", Value: settingsSingletonID}}, doc, options.Replace().SetUpsert(true))
	return err
}

func nonNilMap(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	return m
}
