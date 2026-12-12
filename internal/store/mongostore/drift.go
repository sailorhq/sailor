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

type driftEventDoc struct {
	ProjectKey string    `bson:"project_key"`
	Resource   string    `bson:"resource"`
	TargetURI  string    `bson:"target_uri"`
	Kind       string    `bson:"kind"`
	Detail     string    `bson:"detail"`
	DetectedAt time.Time `bson:"detected_at"`
	Seq        int64     `bson:"seq"`
}

// AppendDriftEvent is append-only: nothing ever updates or removes a row.
func (t *mongoTx) AppendDriftEvent(key store.ProjectKey, e store.DriftEvent) error {
	seq, err := nextSeq(t.ctx, t.db, collDriftEvents)
	if err != nil {
		return err
	}
	detectedAt := e.DetectedAt
	if detectedAt.IsZero() {
		detectedAt = time.Now().UTC()
	}
	doc := driftEventDoc{
		ProjectKey: string(key), Resource: e.Resource, TargetURI: e.TargetURI,
		Kind: string(e.Kind), Detail: e.Detail, DetectedAt: detectedAt, Seq: seq,
	}
	_, err = t.coll(collDriftEvents).InsertOne(t.ctx, doc)
	return err
}

// ListDriftEvents: newest first (DetectedAt desc), tiebroken on seq (the
// same ordering-authority field every append-only collection uses) -- not a
// second, separate tiebreak mechanism.
func (t *mongoTx) ListDriftEvents(key store.ProjectKey, resource string, n int) ([]store.DriftEvent, error) {
	if n <= 0 {
		return []store.DriftEvent{}, nil
	}

	cur, err := t.coll(collDriftEvents).Find(t.ctx,
		bson.D{{Key: "project_key", Value: string(key)}, {Key: "resource", Value: resource}},
		options.Find().
			SetSort(bson.D{{Key: "detected_at", Value: -1}, {Key: "seq", Value: -1}}).
			SetLimit(int64(n)))
	if err != nil {
		return nil, err
	}
	defer cur.Close(t.ctx)

	out := []store.DriftEvent{}
	for cur.Next(t.ctx) {
		var doc driftEventDoc
		if err := cur.Decode(&doc); err != nil {
			return nil, err
		}
		out = append(out, store.DriftEvent{
			Resource: doc.Resource, TargetURI: doc.TargetURI, Kind: store.DriftKind(doc.Kind),
			Detail: doc.Detail, DetectedAt: doc.DetectedAt,
		})
	}
	return out, cur.Err()
}
