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

// audit_event is instance-global, not project-scoped -- matching
// store.Tx.AppendAudit/ListAudit's signatures, which carry no ProjectKey.
type auditEventDoc struct {
	Seq       int64          `bson:"seq"`
	Timestamp time.Time      `bson:"timestamp"`
	Username  string         `bson:"username"`
	Namespace string         `bson:"namespace"`
	App       string         `bson:"app"`
	Action    string         `bson:"action"`
	Details   map[string]any `bson:"details,omitempty"`
}

// AppendAudit's ordering guarantee is the entire reason v0 is being rewritten
// here: two events in the same second (or the same instant, caller-supplied)
// must both survive and the list must still sort deterministically. seq,
// not Timestamp, is what ListAudit actually sorts on.
func (t *mongoTx) AppendAudit(e store.AuditEvent) error {
	seq, err := nextSeq(t.ctx, t.db, collAudit)
	if err != nil {
		return err
	}
	ts := e.Timestamp
	if ts.IsZero() {
		ts = time.Now().UTC()
	}
	doc := auditEventDoc{
		Seq: seq, Timestamp: ts, Username: e.Username, Namespace: e.Namespace, App: e.App, Action: e.Action,
	}
	if e.Details != nil {
		doc.Details = e.Details
	}
	_, err = t.coll(collAudit).InsertOne(t.ctx, doc)
	return err
}

func (t *mongoTx) ListAudit(n int) ([]store.AuditEvent, error) {
	if n <= 0 {
		return []store.AuditEvent{}, nil
	}

	cur, err := t.coll(collAudit).Find(t.ctx, bson.D{},
		options.Find().SetSort(bson.D{{Key: "seq", Value: -1}}).SetLimit(int64(n)))
	if err != nil {
		return nil, err
	}
	defer cur.Close(t.ctx)

	out := []store.AuditEvent{}
	for cur.Next(t.ctx) {
		var doc auditEventDoc
		if err := cur.Decode(&doc); err != nil {
			return nil, err
		}
		out = append(out, store.AuditEvent{
			Timestamp: doc.Timestamp, Username: doc.Username, Namespace: doc.Namespace,
			App: doc.App, Action: doc.Action, Details: doc.Details,
		})
	}
	return out, cur.Err()
}
