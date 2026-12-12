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

	"github.com/sailorhq/sailor/internal/publishstatus"
	"github.com/sailorhq/sailor/internal/store"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// --- publish intents ---

type publishIntentDoc struct {
	ID         string    `bson:"_id"` // caller-generated, see store.PublishIntent
	ProjectKey string    `bson:"project_key"`
	Resource   string    `bson:"resource"`
	Version    uint32    `bson:"version"`
	CreatedBy  string    `bson:"created_by"`
	CreatedAt  time.Time `bson:"created_at"`
}

func (t *mongoTx) CreatePublishIntent(key store.ProjectKey, intent store.PublishIntent) error {
	createdAt := intent.CreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}
	doc := publishIntentDoc{
		ID: intent.ID, ProjectKey: string(key), Resource: intent.Resource,
		Version: intent.Version, CreatedBy: intent.CreatedBy, CreatedAt: createdAt,
	}
	_, err := t.coll(collPublishIntents).InsertOne(t.ctx, doc)
	if mongo.IsDuplicateKeyError(err) {
		return fmt.Errorf("%w: publish intent %q", store.ErrAlreadyExists, intent.ID)
	}
	return err
}

func (t *mongoTx) GetPublishIntent(key store.ProjectKey, id string) (store.PublishIntent, error) {
	var doc publishIntentDoc
	err := t.coll(collPublishIntents).FindOne(t.ctx,
		bson.D{{Key: "_id", Value: id}, {Key: "project_key", Value: string(key)}}).Decode(&doc)
	if err != nil {
		return store.PublishIntent{}, notFound(err, "publish intent %q", id)
	}
	return store.PublishIntent{
		ID: doc.ID, Resource: doc.Resource, Version: doc.Version, CreatedBy: doc.CreatedBy, CreatedAt: doc.CreatedAt,
	}, nil
}

// --- publish dispatches ---

type publishDispatchDoc struct {
	IntentID   string `bson:"intent_id"`
	ProjectKey string `bson:"project_key"`
	Plug       string `bson:"plug"`
	TargetURI  string `bson:"target_uri"`
	Attempt    uint32 `bson:"attempt"`
	Status     string `bson:"status"`

	ReportedKnown            bool      `bson:"reported_known"`
	ReportedVersion          uint32    `bson:"reported_version"`
	ReportedPayloadDigest    string    `bson:"reported_payload_digest"`
	ReportedOutcome          string    `bson:"reported_outcome"`
	ReportedVerifiedReadback bool      `bson:"reported_verified_readback"`
	ReportedIndeterminate    bool      `bson:"reported_indeterminate"`
	ReportedAt               time.Time `bson:"reported_at,omitempty"`

	Message string `bson:"message"`
	Seq     int64  `bson:"seq"`
}

func dispatchDocFromReported(d store.PublishDispatch) (status, outcome string) {
	status = string(d.Status)
	if status == "" {
		status = string(store.DispatchPending)
	}
	outcome = d.Reported.Outcome.String()
	return status, outcome
}

// CreatePublishDispatch writes one outbox row per (intent, plug) -- a plug
// is re-used across retries (Attempt increments on the SAME row) rather than
// multiplying rows, enforced by the unique {intent_id, plug} index.
func (t *mongoTx) CreatePublishDispatch(key store.ProjectKey, d store.PublishDispatch) error {
	seq, err := nextSeq(t.ctx, t.db, collPublishDispatches)
	if err != nil {
		return err
	}
	status, outcome := dispatchDocFromReported(d)
	doc := publishDispatchDoc{
		IntentID: d.IntentID, ProjectKey: string(key), Plug: d.Plug, TargetURI: d.TargetURI,
		Attempt: d.Attempt, Status: status,
		ReportedKnown: d.Reported.Known, ReportedVersion: d.Reported.Version,
		ReportedPayloadDigest: string(d.Reported.PayloadDigest), ReportedOutcome: outcome,
		ReportedVerifiedReadback: d.Reported.VerifiedReadback, ReportedIndeterminate: d.Reported.Indeterminate,
		ReportedAt: d.Reported.At, Message: d.Message, Seq: seq,
	}
	_, err = t.coll(collPublishDispatches).InsertOne(t.ctx, doc)
	if mongo.IsDuplicateKeyError(err) {
		return fmt.Errorf("%w: dispatch for plug %q under intent %q", store.ErrAlreadyExists, d.Plug, d.IntentID)
	}
	return err
}

// UpdatePublishDispatch matches by (IntentID, Plug) -- a dispatch has no
// TargetURI to match on until this call sets it, since only the plug's own
// response reveals its target's real identity.
func (t *mongoTx) UpdatePublishDispatch(key store.ProjectKey, d store.PublishDispatch) error {
	status := string(d.Status)
	if status == "" {
		status = string(store.DispatchReported)
	}
	res, err := t.coll(collPublishDispatches).UpdateOne(t.ctx,
		bson.D{{Key: "intent_id", Value: d.IntentID}, {Key: "plug", Value: d.Plug}},
		bson.D{{Key: "$set", Value: bson.D{
			{Key: "target_uri", Value: d.TargetURI},
			{Key: "attempt", Value: d.Attempt},
			{Key: "status", Value: status},
			{Key: "reported_known", Value: d.Reported.Known},
			{Key: "reported_version", Value: d.Reported.Version},
			{Key: "reported_payload_digest", Value: string(d.Reported.PayloadDigest)},
			{Key: "reported_outcome", Value: d.Reported.Outcome.String()},
			{Key: "reported_verified_readback", Value: d.Reported.VerifiedReadback},
			{Key: "reported_indeterminate", Value: d.Reported.Indeterminate},
			{Key: "reported_at", Value: d.Reported.At},
			{Key: "message", Value: d.Message},
		}}})
	if err != nil {
		return err
	}
	if res.MatchedCount == 0 {
		return fmt.Errorf("%w: dispatch for plug %q under intent %q", store.ErrNotFound, d.Plug, d.IntentID)
	}
	return nil
}

// ListPublishDispatches: fan-out/creation order (ascending seq), not
// completion order -- a partial result is still reported against a stable,
// predictable list.
func (t *mongoTx) ListPublishDispatches(key store.ProjectKey, intentID string) ([]store.PublishDispatch, error) {
	cur, err := t.coll(collPublishDispatches).Find(t.ctx,
		bson.D{{Key: "intent_id", Value: intentID}},
		options.Find().SetSort(bson.D{{Key: "seq", Value: 1}}))
	if err != nil {
		return nil, err
	}
	defer cur.Close(t.ctx)

	out := []store.PublishDispatch{}
	for cur.Next(t.ctx) {
		var doc publishDispatchDoc
		if err := cur.Decode(&doc); err != nil {
			return nil, err
		}
		d, err := dispatchFromDoc(doc)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, cur.Err()
}

func dispatchFromDoc(doc publishDispatchDoc) (store.PublishDispatch, error) {
	outcome, err := publishstatus.ParseApplyOutcome(doc.ReportedOutcome)
	if err != nil {
		return store.PublishDispatch{}, fmt.Errorf("dispatch for plug %q under intent %q: %w", doc.Plug, doc.IntentID, err)
	}
	return store.PublishDispatch{
		IntentID: doc.IntentID, Plug: doc.Plug, TargetURI: doc.TargetURI, Attempt: doc.Attempt,
		Status: store.DispatchStatus(doc.Status),
		Reported: publishstatus.Reported{
			Known: doc.ReportedKnown, Version: doc.ReportedVersion,
			PayloadDigest: publishstatus.Digest(doc.ReportedPayloadDigest), Outcome: outcome,
			VerifiedReadback: doc.ReportedVerifiedReadback, Indeterminate: doc.ReportedIndeterminate, At: doc.ReportedAt,
		},
		Message: doc.Message,
	}, nil
}

// --- publish targets ---

type publishTargetDoc struct {
	ProjectKey string `bson:"project_key"`
	Resource   string `bson:"resource"`
	TargetURI  string `bson:"target_uri"`
	Plug       string `bson:"plug"`
	Kind       string `bson:"kind"`

	DesiredKnown         bool      `bson:"desired_known"`
	DesiredVersion       uint32    `bson:"desired_version"`
	DesiredContentDigest string    `bson:"desired_content_digest"`
	DesiredPayloadDigest string    `bson:"desired_payload_digest"`
	DesiredDigestSource  string    `bson:"desired_digest_source"`
	DesiredSetAt         time.Time `bson:"desired_set_at,omitempty"`

	ReportedKnown            bool      `bson:"reported_known"`
	ReportedVersion          uint32    `bson:"reported_version"`
	ReportedPayloadDigest    string    `bson:"reported_payload_digest"`
	ReportedOutcome          string    `bson:"reported_outcome"`
	ReportedVerifiedReadback bool      `bson:"reported_verified_readback"`
	ReportedIndeterminate    bool      `bson:"reported_indeterminate"`
	ReportedAt               time.Time `bson:"reported_at,omitempty"`

	ObservedKnown         bool      `bson:"observed_known"`
	ObservedPresence      string    `bson:"observed_presence"`
	ObservedVersion       uint32    `bson:"observed_version"`
	ObservedPayloadDigest string    `bson:"observed_payload_digest"`
	ObservedOwner         string    `bson:"observed_owner"`
	ObservedAt            time.Time `bson:"observed_at,omitempty"`

	SyncState     string `bson:"sync_state"`
	UnknownReason string `bson:"unknown_reason"`
}

func publishTargetDocFrom(key store.ProjectKey, tgt store.PublishTarget) publishTargetDoc {
	return publishTargetDoc{
		ProjectKey: string(key), Resource: tgt.Resource, TargetURI: tgt.TargetURI, Plug: tgt.Plug, Kind: tgt.Kind,

		DesiredKnown: tgt.Desired.Known, DesiredVersion: tgt.Desired.Version,
		DesiredContentDigest: string(tgt.Desired.ContentDigest), DesiredPayloadDigest: string(tgt.Desired.PayloadDigest),
		DesiredDigestSource: tgt.Desired.DigestSource.String(), DesiredSetAt: tgt.Desired.SetAt,

		ReportedKnown: tgt.Reported.Known, ReportedVersion: tgt.Reported.Version,
		ReportedPayloadDigest: string(tgt.Reported.PayloadDigest), ReportedOutcome: tgt.Reported.Outcome.String(),
		ReportedVerifiedReadback: tgt.Reported.VerifiedReadback, ReportedIndeterminate: tgt.Reported.Indeterminate,
		ReportedAt: tgt.Reported.At,

		ObservedKnown: tgt.Observed.Known, ObservedPresence: tgt.Observed.Presence.String(),
		ObservedVersion: tgt.Observed.Version, ObservedPayloadDigest: string(tgt.Observed.PayloadDigest),
		ObservedOwner: tgt.Observed.Owner, ObservedAt: tgt.Observed.At,

		SyncState: tgt.SyncState.String(), UnknownReason: tgt.UnknownReason.String(),
	}
}

func publishTargetFromDoc(doc publishTargetDoc) (store.PublishTarget, error) {
	digestSource, err := publishstatus.ParseDigestSource(doc.DesiredDigestSource)
	if err != nil {
		return store.PublishTarget{}, fmt.Errorf("target %q: %w", doc.TargetURI, err)
	}
	outcome, err := publishstatus.ParseApplyOutcome(doc.ReportedOutcome)
	if err != nil {
		return store.PublishTarget{}, fmt.Errorf("target %q: %w", doc.TargetURI, err)
	}
	presence, err := publishstatus.ParsePresence(doc.ObservedPresence)
	if err != nil {
		return store.PublishTarget{}, fmt.Errorf("target %q: %w", doc.TargetURI, err)
	}
	syncState, err := publishstatus.ParseSyncState(doc.SyncState)
	if err != nil {
		return store.PublishTarget{}, fmt.Errorf("target %q: %w", doc.TargetURI, err)
	}
	unknownReason, err := publishstatus.ParseUnknownReason(doc.UnknownReason)
	if err != nil {
		return store.PublishTarget{}, fmt.Errorf("target %q: %w", doc.TargetURI, err)
	}

	return store.PublishTarget{
		Resource: doc.Resource, TargetURI: doc.TargetURI, Plug: doc.Plug, Kind: doc.Kind,
		Desired: publishstatus.Desired{
			Known: doc.DesiredKnown, Version: doc.DesiredVersion,
			ContentDigest: publishstatus.Digest(doc.DesiredContentDigest), PayloadDigest: publishstatus.Digest(doc.DesiredPayloadDigest),
			DigestSource: digestSource, SetAt: doc.DesiredSetAt,
		},
		Reported: publishstatus.Reported{
			Known: doc.ReportedKnown, Version: doc.ReportedVersion,
			PayloadDigest: publishstatus.Digest(doc.ReportedPayloadDigest), Outcome: outcome,
			VerifiedReadback: doc.ReportedVerifiedReadback, Indeterminate: doc.ReportedIndeterminate, At: doc.ReportedAt,
		},
		Observed: publishstatus.Observed{
			Known: doc.ObservedKnown, Presence: presence, Version: doc.ObservedVersion,
			PayloadDigest: publishstatus.Digest(doc.ObservedPayloadDigest), Owner: doc.ObservedOwner, At: doc.ObservedAt,
		},
		SyncState: syncState, UnknownReason: unknownReason,
	}, nil
}

// UpsertPublishTarget validates the SyncState/UnknownReason invariant BEFORE
// touching the database (the primary enforcement point, same call pgstore
// makes), then does a true full-document replace keyed on
// (resource, TargetURI) -- every field replaced, never a partial merge,
// mirroring pgstore's ON CONFLICT ... DO UPDATE SET <every column>.
func (t *mongoTx) UpsertPublishTarget(key store.ProjectKey, tgt store.PublishTarget) error {
	if err := store.ValidateSyncStateInvariant(tgt); err != nil {
		return err
	}
	doc := publishTargetDocFrom(key, tgt)
	_, err := t.coll(collPublishTargets).ReplaceOne(t.ctx,
		bson.D{{Key: "project_key", Value: string(key)}, {Key: "resource", Value: tgt.Resource}, {Key: "target_uri", Value: tgt.TargetURI}},
		doc, options.Replace().SetUpsert(true))
	return err
}

func (t *mongoTx) GetPublishTarget(key store.ProjectKey, resource, targetURI string) (store.PublishTarget, error) {
	var doc publishTargetDoc
	err := t.coll(collPublishTargets).FindOne(t.ctx, bson.D{
		{Key: "project_key", Value: string(key)}, {Key: "resource", Value: resource}, {Key: "target_uri", Value: targetURI},
	}).Decode(&doc)
	if err != nil {
		return store.PublishTarget{}, notFound(err, "publish target %q for %q", targetURI, resource)
	}
	return publishTargetFromDoc(doc)
}

func (t *mongoTx) ListPublishTargets(key store.ProjectKey, resource string) ([]store.PublishTarget, error) {
	cur, err := t.coll(collPublishTargets).Find(t.ctx,
		bson.D{{Key: "project_key", Value: string(key)}, {Key: "resource", Value: resource}})
	if err != nil {
		return nil, err
	}
	defer cur.Close(t.ctx)

	out := []store.PublishTarget{}
	for cur.Next(t.ctx) {
		var doc publishTargetDoc
		if err := cur.Decode(&doc); err != nil {
			return nil, err
		}
		tgt, err := publishTargetFromDoc(doc)
		if err != nil {
			return nil, err
		}
		out = append(out, tgt)
	}
	return out, cur.Err()
}

// --- consumer sightings ---

type consumerSightingDoc struct {
	ProjectKey string         `bson:"project_key"`
	Resource   string         `bson:"resource"`
	Consumer   string         `bson:"consumer"`
	Version    string         `bson:"version"`
	Digest     string         `bson:"digest"`
	Details    map[string]any `bson:"details,omitempty"`
	ReportedAt time.Time      `bson:"reported_at"`
}

// UpsertConsumerSighting is a true full-document replace keyed on
// (resource, Consumer), mirroring UpsertPublishTarget exactly -- no
// SyncState-style invariant to validate here, since a sighting is just a
// self-report, not a derived verdict.
func (t *mongoTx) UpsertConsumerSighting(key store.ProjectKey, s store.ConsumerSighting) error {
	reportedAt := s.ReportedAt
	if reportedAt.IsZero() {
		reportedAt = time.Now().UTC()
	}
	doc := consumerSightingDoc{
		ProjectKey: string(key), Resource: s.Resource, Consumer: s.Consumer,
		Version: s.Version, Digest: s.Digest, Details: s.Details, ReportedAt: reportedAt,
	}
	_, err := t.coll(collConsumerSightings).ReplaceOne(t.ctx,
		bson.D{{Key: "project_key", Value: string(key)}, {Key: "resource", Value: s.Resource}, {Key: "consumer", Value: s.Consumer}},
		doc, options.Replace().SetUpsert(true))
	return err
}

func (t *mongoTx) ListConsumerSightings(key store.ProjectKey, resource string) ([]store.ConsumerSighting, error) {
	if _, err := t.GetResource(key, resource); err != nil {
		return nil, err
	}
	cur, err := t.coll(collConsumerSightings).Find(t.ctx,
		bson.D{{Key: "project_key", Value: string(key)}, {Key: "resource", Value: resource}})
	if err != nil {
		return nil, err
	}
	defer cur.Close(t.ctx)

	out := []store.ConsumerSighting{}
	for cur.Next(t.ctx) {
		var doc consumerSightingDoc
		if err := cur.Decode(&doc); err != nil {
			return nil, err
		}
		out = append(out, store.ConsumerSighting{
			Resource: doc.Resource, Consumer: doc.Consumer, Version: doc.Version,
			Digest: doc.Digest, Details: doc.Details, ReportedAt: doc.ReportedAt,
		})
	}
	return out, cur.Err()
}
