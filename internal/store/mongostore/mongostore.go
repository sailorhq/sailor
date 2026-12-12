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

// Package mongostore is a MongoDB-backed implementation of store.Store,
// alongside pgstore (production) and memstore (fast in-process tests).
//
// It exists to prove the store.Store/store.Tx seam is genuinely
// backend-agnostic: storetest.Run -- the exact same contract suite pgstore
// and memstore pass, completely unmodified -- is the whole acceptance bar
// for this package. Nothing in internal/api, internal/publish,
// internal/reconcile, internal/signal, or the contract suite itself changes
// to accommodate it.
//
// Unlike pgstore, this package does not resolve a resource/project name to a
// surrogate id before every call. Mongo needs no normalization for that, so
// every resource-scoped collection carries ProjectKey + the resource name
// directly as indexed fields, matching the Tx method signatures
// (key store.ProjectKey, resource string, ...) one for one.
//
// Requires MongoDB running as a replica set (even single-node): standalone
// mongod cannot do the multi-document ACID transactions Store.Begin needs.
package mongostore

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/sailorhq/sailor/internal/store"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// Collection names, named once so every file in this package agrees.
const (
	collProjects          = "project"
	collResources         = "resource"
	collReleases          = "resource_version"
	collDeploymentHistory = "deployment_history"
	collGatekeeperHistory = "gatekeeper_history"
	collUsers             = "sailor_user"
	collSettings          = "instance_settings"
	collAudit             = "audit_event"
	collAppTokens         = "app_token"
	collAuthTokens        = "auth_token"
	collPublishIntents    = "publish_intent"
	collPublishDispatches = "publish_dispatch"
	collPublishTargets    = "publish_target"
	collConsumerSightings = "consumer_sighting"
	collDriftEvents       = "drift_event"
	collCounters          = "counters"
	settingsSingletonID   = "singleton"
)

// Store is the MongoDB-backed store.Store.
type Store struct {
	client *mongo.Client
	db     *mongo.Database
}

// New builds a Store over an already-connected database. The database's own
// Client is used to start transactional sessions.
func New(db *mongo.Database) *Store {
	return &Store{client: db.Client(), db: db}
}

// Close disconnects the underlying client.
//
// Mirrors pgstore.Close's shape, but note the ownership difference: a Mongo
// *mongo.Client is usually shared more widely than a *pgxpool.Pool is in this
// codebase (e.g. mongotest hands out one database per test from a single
// container-wide client). Callers that share a client across multiple Store
// values should not call Close on each -- see mongotest for how the test
// harness handles this (it disconnects the client itself once, in a
// package-level cleanup, not via Store.Close per test).
func (s *Store) Close() error {
	return s.client.Disconnect(context.Background())
}

// Begin opens a transaction. Built on the driver's WithTransaction, not a
// manual StartTransaction/CommitTransaction pair, specifically because
// MongoDB can surface a WriteConflict (error code 112, labeled
// TransientTransactionError) on concurrent writes to the same document
// inside a transaction -- an infrastructure signal meaning "redo the whole
// attempt, nothing committed," with no Postgres-READ-COMMITTED analogue.
// WithTransaction retries that transparently; fn never sees it. A guaranteed
// LOGICAL conflict (e.g. a duplicate key on a real unique index) is a
// different thing entirely and is translated to a sentinel error and
// propagated out of fn normally -- never retried.
func (s *Store) Begin(ctx context.Context, fn func(store.Tx) error) error {
	sess, err := s.client.StartSession()
	if err != nil {
		return err
	}
	defer sess.EndSession(ctx)

	_, err = sess.WithTransaction(ctx, func(sessCtx context.Context) (any, error) {
		tx := &mongoTx{db: s.db, ctx: sessCtx}
		return nil, fn(tx)
	})
	return err
}

// mongoTx implements store.Tx. Every method uses tx.ctx (the
// transaction-bound context WithTransaction handed back), never the
// surrounding request context directly -- that is what makes
// "reads see uncommitted writes from the same transaction" (which the
// contract suite tests directly) true.
type mongoTx struct {
	db  *mongo.Database
	ctx context.Context
}

func (t *mongoTx) coll(name string) *mongo.Collection { return t.db.Collection(name) }

// --- shared helpers ---

// notFound wraps err as store.ErrNotFound when it is mongo.ErrNoDocuments,
// and passes any other error through unwrapped -- mirroring pgstore's own
// notFound(), which only converts pgx.ErrNoRows the same way.
func notFound(err error, what string, args ...any) error {
	if errors.Is(err, mongo.ErrNoDocuments) {
		return fmt.Errorf("%w: "+what, append([]any{store.ErrNotFound}, args...)...)
	}
	return err
}

// nextSeq hands out a strictly-increasing int64 for name, atomically, via a
// dedicated counters collection -- the ordering authority for every
// append-only, order-sensitive collection (audit_event, drift_event,
// deployment_history, gatekeeper_history, publish_dispatch). Postgres gets
// this from GENERATED ALWAYS AS IDENTITY; Mongo has no native equivalent, and
// approximating it with ObjectID ordering would reintroduce the exact
// same-instant-collision problem this rewrite exists to fix (confirmed by
// the contract suite itself: its audit test appends two events, in two
// separate transactions, with an IDENTICAL caller-supplied Timestamp).
func nextSeq(ctx context.Context, db *mongo.Database, name string) (int64, error) {
	var doc struct {
		Seq int64 `bson:"seq"`
	}
	err := db.Collection(collCounters).FindOneAndUpdate(
		ctx,
		bson.D{{Key: "_id", Value: name}},
		bson.D{{Key: "$inc", Value: bson.D{{Key: "seq", Value: int64(1)}}}},
		options.FindOneAndUpdate().SetUpsert(true).SetReturnDocument(options.After),
	).Decode(&doc)
	if err != nil {
		return 0, fmt.Errorf("allocating next %s sequence: %w", name, err)
	}
	return doc.Seq, nil
}

// --- projects ---

type projectDoc struct {
	ID        string    `bson:"_id"` // store.ProjectKey: ns+"_"+app
	Ns        string    `bson:"ns"`
	App       string    `bson:"app"`
	CreatedAt time.Time `bson:"created_at"`
}

func (t *mongoTx) CreateProject(p store.Project) error {
	doc := projectDoc{ID: string(p.Key()), Ns: p.Ns, App: p.App, CreatedAt: time.Now().UTC()}
	_, err := t.coll(collProjects).InsertOne(t.ctx, doc)
	if mongo.IsDuplicateKeyError(err) {
		return fmt.Errorf("%w: project %q", store.ErrAlreadyExists, p.Key())
	}
	return err
}

func (t *mongoTx) GetProject(key store.ProjectKey) (store.Project, error) {
	var doc projectDoc
	err := t.coll(collProjects).FindOne(t.ctx, bson.D{{Key: "_id", Value: string(key)}}).Decode(&doc)
	if err != nil {
		return store.Project{}, notFound(err, "project %q", key)
	}
	return store.Project{Ns: doc.Ns, App: doc.App}, nil
}

func (t *mongoTx) ListProjects() ([]store.Project, error) {
	cur, err := t.coll(collProjects).Find(t.ctx, bson.D{},
		options.Find().SetSort(bson.D{{Key: "ns", Value: 1}, {Key: "app", Value: 1}}))
	if err != nil {
		return nil, err
	}
	defer cur.Close(t.ctx)

	out := []store.Project{}
	for cur.Next(t.ctx) {
		var doc projectDoc
		if err := cur.Decode(&doc); err != nil {
			return nil, err
		}
		out = append(out, store.Project{Ns: doc.Ns, App: doc.App})
	}
	return out, cur.Err()
}

// --- resources ---

type resourceDoc struct {
	ProjectKey       string    `bson:"project_key"`
	Name             string    `bson:"name"`
	Encrypted        bool      `bson:"encrypted"`
	Lang             string    `bson:"lang"`
	GatekeeperScript string    `bson:"gatekeeper_script"`
	SettingRaw       string    `bson:"setting_raw"`
	ActiveVersion    uint32    `bson:"active_version"`
	CreatedAt        time.Time `bson:"created_at"`
}

func resourceFromDoc(d resourceDoc) store.Resource {
	return store.Resource{
		Name: d.Name, Encrypted: d.Encrypted, Lang: d.Lang,
		GatekeeperScript: d.GatekeeperScript, SettingRaw: d.SettingRaw, CreatedAt: d.CreatedAt,
	}
}

func (t *mongoTx) CreateResource(key store.ProjectKey, r store.Resource) error {
	lang := r.Lang
	if lang == "" {
		lang = "json"
	}
	settingRaw := r.SettingRaw
	if settingRaw == "" {
		settingRaw = "{}"
	}
	createdAt := r.CreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}

	doc := resourceDoc{
		ProjectKey: string(key), Name: r.Name, Encrypted: r.Encrypted, Lang: lang,
		GatekeeperScript: r.GatekeeperScript, SettingRaw: settingRaw, CreatedAt: createdAt,
	}
	_, err := t.coll(collResources).InsertOne(t.ctx, doc)
	if mongo.IsDuplicateKeyError(err) {
		return fmt.Errorf("%w: resource %q in %q", store.ErrAlreadyExists, r.Name, key)
	}
	return err
}

func (t *mongoTx) GetResource(key store.ProjectKey, name string) (store.Resource, error) {
	var doc resourceDoc
	err := t.coll(collResources).FindOne(t.ctx,
		bson.D{{Key: "project_key", Value: string(key)}, {Key: "name", Value: name}}).Decode(&doc)
	if err != nil {
		return store.Resource{}, notFound(err, "resource %q in %q", name, key)
	}
	return resourceFromDoc(doc), nil
}

// PutResource updates lang/gatekeeper_script/setting_raw only -- Encrypted is
// immutable after creation, enforced here purely in Go, exactly as pgstore
// enforces it (there is no DB-level trigger backing this in either backend).
func (t *mongoTx) PutResource(key store.ProjectKey, r store.Resource) error {
	existing, err := t.GetResource(key, r.Name)
	if err != nil {
		return err
	}
	if existing.Encrypted != r.Encrypted {
		return fmt.Errorf("resource %q in %q: encrypted is immutable after creation "+
			"(it decides how every stored release's bytes are interpreted)", r.Name, key)
	}

	lang := r.Lang
	if lang == "" {
		lang = "json"
	}
	settingRaw := r.SettingRaw
	if settingRaw == "" {
		settingRaw = "{}"
	}

	_, err = t.coll(collResources).UpdateOne(t.ctx,
		bson.D{{Key: "project_key", Value: string(key)}, {Key: "name", Value: r.Name}},
		bson.D{{Key: "$set", Value: bson.D{
			{Key: "lang", Value: lang},
			{Key: "gatekeeper_script", Value: r.GatekeeperScript},
			{Key: "setting_raw", Value: settingRaw},
		}}})
	return err
}

func (t *mongoTx) ListResourceNames(key store.ProjectKey) ([]string, error) {
	if _, err := t.GetProject(key); err != nil {
		return nil, err
	}

	cur, err := t.coll(collResources).Find(t.ctx,
		bson.D{{Key: "project_key", Value: string(key)}},
		options.Find().SetSort(bson.D{{Key: "name", Value: 1}}).SetProjection(bson.D{{Key: "name", Value: 1}}))
	if err != nil {
		return nil, err
	}
	defer cur.Close(t.ctx)

	out := []string{}
	for cur.Next(t.ctx) {
		var doc struct {
			Name string `bson:"name"`
		}
		if err := cur.Decode(&doc); err != nil {
			return nil, err
		}
		out = append(out, doc.Name)
	}
	return out, cur.Err()
}

// --- active pointer ---

func (t *mongoTx) ActiveVersion(key store.ProjectKey, resource string) (uint32, error) {
	var doc resourceDoc
	err := t.coll(collResources).FindOne(t.ctx,
		bson.D{{Key: "project_key", Value: string(key)}, {Key: "name", Value: resource}}).Decode(&doc)
	if err != nil {
		return 0, notFound(err, "resource %q in %q", resource, key)
	}
	return doc.ActiveVersion, nil
}

func (t *mongoTx) SetActiveVersion(key store.ProjectKey, resource string, version uint32) error {
	count, err := t.coll(collReleases).CountDocuments(t.ctx, bson.D{
		{Key: "project_key", Value: string(key)}, {Key: "resource", Value: resource}, {Key: "version", Value: version},
	})
	if err != nil {
		return err
	}
	if count == 0 {
		return fmt.Errorf("%w: cannot activate %q version %d, which does not exist",
			store.ErrNotFound, resource, version)
	}

	res, err := t.coll(collResources).UpdateOne(t.ctx,
		bson.D{{Key: "project_key", Value: string(key)}, {Key: "name", Value: resource}},
		bson.D{{Key: "$set", Value: bson.D{{Key: "active_version", Value: version}}}})
	if err != nil {
		return err
	}
	if res.MatchedCount == 0 {
		return fmt.Errorf("%w: resource %q in %q", store.ErrNotFound, resource, key)
	}
	return nil
}
