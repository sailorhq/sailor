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
	"errors"
	"fmt"
	"time"

	"github.com/sailorhq/sailor/internal/store"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

type releaseDoc struct {
	ProjectKey    string    `bson:"project_key"`
	Resource      string    `bson:"resource"`
	Version       uint32    `bson:"version"`
	Description   string    `bson:"description"`
	Content       []byte    `bson:"content"`
	ContentSource string    `bson:"content_source"`
	ContentDigest string    `bson:"content_digest"`
	Diff          string    `bson:"diff"`
	IsRollback    bool      `bson:"is_rollback"`
	RollbackFrom  uint32    `bson:"rollback_from"`
	RollbackTo    uint32    `bson:"rollback_to"`
	CreatedBy     string    `bson:"created_by"`
	CreatedAt     time.Time `bson:"created_at"`
}

func releaseFromDoc(d releaseDoc) store.Release {
	return store.Release{
		Version: d.Version, Description: d.Description, Content: d.Content,
		ContentSource: store.ContentSource(d.ContentSource), ContentDigest: d.ContentDigest, Diff: d.Diff,
		IsRollback: d.IsRollback, RollbackFrom: d.RollbackFrom, RollbackTo: d.RollbackTo,
		CreatedBy: d.CreatedBy, CreatedAt: d.CreatedAt,
	}
}

// CreateRelease assigns Version=highest+1, computes ContentDigest/Diff via
// the shared pure helpers (store.Digest/MakeDiff/VerifyDiff -- reused, never
// reimplemented), and verifies the diff before writing. Two-layer optimistic
// concurrency, mirroring pgstore exactly:
//
//  1. Read the current max version inside the transaction; a stale
//     expectedLatest is an immediate ErrVersionConflict.
//  2. Insert under the unique {project_key, resource, version} index; a
//     duplicate-key race there (two concurrent transactions both saw the
//     same max and both tried to insert the same next version) is the
//     SECOND, real ErrVersionConflict.
func (t *mongoTx) CreateRelease(
	key store.ProjectKey, resource string, expectedLatest uint32, r store.Release,
) (store.Release, error) {
	latest, err := t.latestVersion(key, resource)
	if err != nil {
		return store.Release{}, err
	}
	if latest != expectedLatest {
		return store.Release{}, fmt.Errorf("%w: expected latest version %d, current is %d",
			store.ErrVersionConflict, expectedLatest, latest)
	}

	var prev []byte
	if latest > 0 {
		prevRelease, err := t.GetRelease(key, resource, latest)
		if err != nil {
			return store.Release{}, err
		}
		prev = prevRelease.Content
	}

	source, err := store.NormalizeContentSource(r.ContentSource)
	if err != nil {
		return store.Release{}, err
	}

	content := append([]byte(nil), r.Content...)
	diff := store.MakeDiff(prev, content)
	if err := store.VerifyDiff(prev, content, diff); err != nil {
		return store.Release{}, err
	}

	createdAt := r.CreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}

	out := r
	out.Version = latest + 1
	out.Content = content
	out.ContentSource = source
	out.ContentDigest = store.Digest(content)
	out.Diff = diff
	out.CreatedAt = createdAt

	doc := releaseDoc{
		ProjectKey: string(key), Resource: resource, Version: out.Version, Description: out.Description,
		Content: out.Content, ContentSource: string(out.ContentSource), ContentDigest: out.ContentDigest,
		Diff: out.Diff, IsRollback: out.IsRollback, RollbackFrom: out.RollbackFrom, RollbackTo: out.RollbackTo,
		CreatedBy: out.CreatedBy, CreatedAt: out.CreatedAt,
	}
	_, err = t.coll(collReleases).InsertOne(t.ctx, doc)
	if mongo.IsDuplicateKeyError(err) {
		return store.Release{}, fmt.Errorf("%w: version %d was created concurrently",
			store.ErrVersionConflict, out.Version)
	}
	if err != nil {
		return store.Release{}, err
	}
	return out, nil
}

func (t *mongoTx) GetRelease(key store.ProjectKey, resource string, version uint32) (store.Release, error) {
	var doc releaseDoc
	err := t.coll(collReleases).FindOne(t.ctx, bson.D{
		{Key: "project_key", Value: string(key)}, {Key: "resource", Value: resource}, {Key: "version", Value: version},
	}).Decode(&doc)
	if err != nil {
		return store.Release{}, notFound(err, "%q version %d", resource, version)
	}
	return releaseFromDoc(doc), nil
}

func (t *mongoTx) UpdateReleaseContent(
	key store.ProjectKey, resource string, version uint32, content []byte, diff string,
) error {
	res, err := t.coll(collReleases).UpdateOne(t.ctx,
		bson.D{
			{Key: "project_key", Value: string(key)},
			{Key: "resource", Value: resource},
			{Key: "version", Value: version},
		},
		bson.D{{Key: "$set", Value: bson.D{
			{Key: "content", Value: append([]byte(nil), content...)},
			{Key: "content_digest", Value: store.Digest(content)},
			{Key: "diff", Value: diff},
		}}},
	)
	if err != nil {
		return err
	}
	if res.MatchedCount == 0 {
		return fmt.Errorf("%w: %q version %d", store.ErrNotFound, resource, version)
	}
	return nil
}

// ListReleases: highest version first -- a wire contract (GetDeploymentHandler
// walks v0's bbolt cursor backwards, and the console renders the result
// positionally), not incidental ordering.
func (t *mongoTx) ListReleases(key store.ProjectKey, resource string) ([]store.Release, error) {
	cur, err := t.coll(collReleases).Find(t.ctx,
		bson.D{{Key: "project_key", Value: string(key)}, {Key: "resource", Value: resource}},
		options.Find().SetSort(bson.D{{Key: "version", Value: -1}}))
	if err != nil {
		return nil, err
	}
	defer cur.Close(t.ctx)

	out := []store.Release{}
	for cur.Next(t.ctx) {
		var doc releaseDoc
		if err := cur.Decode(&doc); err != nil {
			return nil, err
		}
		out = append(out, releaseFromDoc(doc))
	}
	return out, cur.Err()
}

func (t *mongoTx) LatestVersion(key store.ProjectKey, resource string) (uint32, error) {
	return t.latestVersion(key, resource)
}

func (t *mongoTx) latestVersion(key store.ProjectKey, resource string) (uint32, error) {
	var doc struct {
		Version uint32 `bson:"version"`
	}
	err := t.coll(collReleases).FindOne(t.ctx,
		bson.D{{Key: "project_key", Value: string(key)}, {Key: "resource", Value: resource}},
		options.FindOne().SetSort(bson.D{{Key: "version", Value: -1}}),
	).Decode(&doc)
	if err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			return 0, nil
		}
		return 0, err
	}
	return doc.Version, nil
}
