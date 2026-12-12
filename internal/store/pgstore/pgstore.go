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

// Package pgstore is the production store.Store, backed by Postgres.
//
// It exists to replace bbolt, whose single-process file lock made it
// impossible to run more than one Sailor replica — a hard ceiling on a
// service everything else depends on.
//
// Its correctness claim is not "it looks right": it is that it passes
// storetest.Run, the same contract the in-memory store passes, assertion for
// assertion. A divergence between the two is a bug in whichever one differs
// from the contract, never a reason to weaken the contract.
package pgstore

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/sailorhq/sailor/internal/store"
)

//go:embed schema.sql
var schemaSQL string

// Postgres error codes worth naming rather than matching by string.
const (
	pgUniqueViolation = "23505"
)

// Store is a Postgres-backed store.Store.
type Store struct {
	pool *pgxpool.Pool
}

// New wraps an existing pool.
func New(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

// Migrate applies the schema. Idempotent — every statement is IF NOT EXISTS.
func Migrate(ctx context.Context, pool *pgxpool.Pool) error {
	if _, err := pool.Exec(ctx, schemaSQL); err != nil {
		return fmt.Errorf("applying schema: %w", err)
	}
	return nil
}

// Close releases the pool.
func (s *Store) Close() error {
	s.pool.Close()
	return nil
}

// Begin runs fn inside a transaction, committing on nil and rolling back on
// any error.
//
// The rollback path is what makes "a Gatekeeper-blocked rollback leaves
// nothing behind" true rather than hoped for: the appended version, the
// moved pointer and the history row are one unit of work.
func (s *Store) Begin(ctx context.Context, fn func(store.Tx) error) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}

	if err := fn(&pgTx{tx: tx, ctx: ctx}); err != nil {
		// Rollback failure is deliberately not surfaced over the caller's
		// error: they need to know WHY the work was abandoned, and a
		// connection that cannot roll back is already being discarded by the
		// pool.
		_ = tx.Rollback(ctx)
		return err
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

type pgTx struct {
	tx  pgx.Tx
	ctx context.Context
}

// isUniqueViolation reports whether err is a duplicate-key failure.
func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == pgUniqueViolation
}

// notFound wraps pgx.ErrNoRows into the store's own sentinel, so callers
// match on store.ErrNotFound rather than on a driver detail.
func notFound(err error, what string, args ...any) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("%w: "+what, append([]any{store.ErrNotFound}, args...)...)
	}
	return err
}

// --- projects ---

func (t *pgTx) CreateProject(p store.Project) error {
	_, err := t.tx.Exec(t.ctx,
		`INSERT INTO project (ns, app) VALUES ($1, $2)`, p.Ns, p.App)
	if isUniqueViolation(err) {
		return fmt.Errorf("%w: project %q", store.ErrAlreadyExists, p.Key())
	}
	return err
}

func (t *pgTx) GetProject(key store.ProjectKey) (store.Project, error) {
	var p store.Project
	err := t.tx.QueryRow(t.ctx,
		`SELECT ns, app FROM project WHERE project_key = $1`, string(key)).
		Scan(&p.Ns, &p.App)
	if err != nil {
		return store.Project{}, notFound(err, "project %q", key)
	}
	return p, nil
}

func (t *pgTx) ListProjects() ([]store.Project, error) {
	rows, err := t.tx.Query(t.ctx,
		`SELECT ns, app FROM project ORDER BY ns, app`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []store.Project{}
	for rows.Next() {
		var p store.Project
		if err := rows.Scan(&p.Ns, &p.App); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// projectID resolves a project key to its row id, which every scoped query
// needs.
func (t *pgTx) projectID(key store.ProjectKey) (int64, error) {
	var id int64
	err := t.tx.QueryRow(t.ctx,
		`SELECT id FROM project WHERE project_key = $1`, string(key)).Scan(&id)
	if err != nil {
		return 0, notFound(err, "project %q", key)
	}
	return id, nil
}

// resourceID resolves a (project, resource) pair in one round trip.
func (t *pgTx) resourceID(key store.ProjectKey, name string) (int64, error) {
	var id int64
	err := t.tx.QueryRow(t.ctx, `
		SELECT r.id FROM resource r
		JOIN project p ON p.id = r.project_id
		WHERE p.project_key = $1 AND r.name = $2`, string(key), name).Scan(&id)
	if err != nil {
		return 0, notFound(err, "resource %q in %q", name, key)
	}
	return id, nil
}

// --- resources ---

func (t *pgTx) CreateResource(key store.ProjectKey, r store.Resource) error {
	pid, err := t.projectID(key)
	if err != nil {
		return err
	}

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

	_, err = t.tx.Exec(t.ctx, `
		INSERT INTO resource (project_id, name, encrypted, lang, gatekeeper_script, setting_raw, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`,
		pid, r.Name, r.Encrypted, lang, r.GatekeeperScript, settingRaw, createdAt)
	if isUniqueViolation(err) {
		return fmt.Errorf("%w: resource %q in %q", store.ErrAlreadyExists, r.Name, key)
	}
	return err
}

func (t *pgTx) GetResource(key store.ProjectKey, name string) (store.Resource, error) {
	var r store.Resource
	err := t.tx.QueryRow(t.ctx, `
		SELECT r.name, r.encrypted, r.lang, r.gatekeeper_script, r.setting_raw, r.created_at
		FROM resource r JOIN project p ON p.id = r.project_id
		WHERE p.project_key = $1 AND r.name = $2`, string(key), name).
		Scan(&r.Name, &r.Encrypted, &r.Lang, &r.GatekeeperScript, &r.SettingRaw, &r.CreatedAt)
	if err != nil {
		return store.Resource{}, notFound(err, "resource %q in %q", name, key)
	}
	return r, nil
}

func (t *pgTx) PutResource(key store.ProjectKey, r store.Resource) error {
	existing, err := t.GetResource(key, r.Name)
	if err != nil {
		return err
	}

	// Encrypted decides how every stored release is interpreted, so flipping
	// it would reinterpret bytes that already exist. v0 exposes no endpoint
	// to change it; the store refuses outright.
	if existing.Encrypted != r.Encrypted {
		return fmt.Errorf("resource %q: Encrypted is immutable after creation "+
			"(it determines how every existing release is interpreted)", r.Name)
	}

	id, err := t.resourceID(key, r.Name)
	if err != nil {
		return err
	}

	lang := r.Lang
	if lang == "" {
		lang = "json"
	}
	settingRaw := r.SettingRaw
	if settingRaw == "" {
		settingRaw = "{}"
	}
	_, err = t.tx.Exec(t.ctx,
		`UPDATE resource SET lang = $2, gatekeeper_script = $3, setting_raw = $4 WHERE id = $1`,
		id, lang, r.GatekeeperScript, settingRaw)
	return err
}

func (t *pgTx) ListResourceNames(key store.ProjectKey) ([]string, error) {
	if _, err := t.projectID(key); err != nil {
		return nil, err
	}

	rows, err := t.tx.Query(t.ctx, `
		SELECT r.name FROM resource r
		JOIN project p ON p.id = r.project_id
		WHERE p.project_key = $1 ORDER BY r.name`, string(key))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []string{}
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// --- releases ---

func (t *pgTx) CreateRelease(
	key store.ProjectKey, resource string, expectedLatest uint32, r store.Release,
) (store.Release, error) {
	rid, err := t.resourceID(key, resource)
	if err != nil {
		return store.Release{}, err
	}

	var latest uint32
	var prev []byte
	err = t.tx.QueryRow(t.ctx, `
		SELECT COALESCE(MAX(version), 0) FROM resource_version WHERE resource_id = $1`, rid).
		Scan(&latest)
	if err != nil {
		return store.Release{}, err
	}

	if latest != expectedLatest {
		return store.Release{}, fmt.Errorf(
			"%w: expected latest version %d, current is %d",
			store.ErrVersionConflict, expectedLatest, latest)
	}

	if latest > 0 {
		if err := t.tx.QueryRow(t.ctx,
			`SELECT content FROM resource_version WHERE resource_id = $1 AND version = $2`,
			rid, latest).Scan(&prev); err != nil {
			return store.Release{}, err
		}
	}

	content := append([]byte(nil), r.Content...)

	source, err := store.NormalizeContentSource(r.ContentSource)
	if err != nil {
		return store.Release{}, err
	}

	// Computed by the store, never accepted from the caller: the digest and
	// the diff are facts about the stored bytes, not claims about them.
	r.Version = latest + 1
	r.Content = content
	r.ContentSource = source
	r.ContentDigest = store.Digest(content)
	r.Diff = store.MakeDiff(prev, content)
	if r.CreatedAt.IsZero() {
		r.CreatedAt = time.Now().UTC()
	}

	// The write-time integrity gate. Content is authoritative, so a bad diff
	// cannot corrupt what is served — but a differ that misbehaves is worth
	// refusing the write over, and it is the signal v0 discarded.
	if err := store.VerifyDiff(prev, content, r.Diff); err != nil {
		return store.Release{}, err
	}

	_, err = t.tx.Exec(t.ctx, `
		INSERT INTO resource_version
			(resource_id, version, description, content, content_digest, content_source, diff,
			 is_rollback, rollback_from, rollback_to, created_by, created_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`,
		rid, r.Version, r.Description, r.Content, r.ContentDigest, r.ContentSource, r.Diff,
		r.IsRollback, r.RollbackFrom, r.RollbackTo, r.CreatedBy, r.CreatedAt)
	if isUniqueViolation(err) {
		// Two concurrent creates computed the same next version. The unique
		// index caught it, which is the whole reason it exists.
		return store.Release{}, fmt.Errorf(
			"%w: version %d was created concurrently", store.ErrVersionConflict, r.Version)
	}
	if err != nil {
		return store.Release{}, err
	}

	return r, nil
}

const releaseColumns = `version, description, content, content_digest, content_source, diff,
	is_rollback, rollback_from, rollback_to, created_by, created_at`

func scanRelease(row pgx.Row) (store.Release, error) {
	var r store.Release
	err := row.Scan(&r.Version, &r.Description, &r.Content, &r.ContentDigest, &r.ContentSource, &r.Diff,
		&r.IsRollback, &r.RollbackFrom, &r.RollbackTo, &r.CreatedBy, &r.CreatedAt)
	return r, err
}

func (t *pgTx) GetRelease(key store.ProjectKey, resource string, version uint32) (store.Release, error) {
	rid, err := t.resourceID(key, resource)
	if err != nil {
		return store.Release{}, err
	}

	r, err := scanRelease(t.tx.QueryRow(t.ctx,
		`SELECT `+releaseColumns+` FROM resource_version WHERE resource_id = $1 AND version = $2`,
		rid, version))
	if err != nil {
		return store.Release{}, notFound(err, "%q version %d", resource, version)
	}
	return r, nil
}

func (t *pgTx) ListReleases(key store.ProjectKey, resource string) ([]store.Release, error) {
	rid, err := t.resourceID(key, resource)
	if err != nil {
		return nil, err
	}

	// Highest first: a wire contract, not a convenience. GetDeploymentHandler
	// serves this order and the console renders it positionally.
	rows, err := t.tx.Query(t.ctx,
		`SELECT `+releaseColumns+` FROM resource_version
		 WHERE resource_id = $1 ORDER BY version DESC`, rid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []store.Release{}
	for rows.Next() {
		r, err := scanRelease(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (t *pgTx) LatestVersion(key store.ProjectKey, resource string) (uint32, error) {
	rid, err := t.resourceID(key, resource)
	if err != nil {
		return 0, err
	}

	var v uint32
	err = t.tx.QueryRow(t.ctx,
		`SELECT COALESCE(MAX(version), 0) FROM resource_version WHERE resource_id = $1`, rid).
		Scan(&v)
	return v, err
}

// --- active pointer ---

func (t *pgTx) ActiveVersion(key store.ProjectKey, resource string) (uint32, error) {
	var v uint32
	err := t.tx.QueryRow(t.ctx, `
		SELECT r.active_version FROM resource r
		JOIN project p ON p.id = r.project_id
		WHERE p.project_key = $1 AND r.name = $2`, string(key), resource).Scan(&v)
	if err != nil {
		return 0, notFound(err, "resource %q in %q", resource, key)
	}
	return v, nil
}

func (t *pgTx) SetActiveVersion(key store.ProjectKey, resource string, version uint32) error {
	rid, err := t.resourceID(key, resource)
	if err != nil {
		return err
	}

	var exists bool
	if err := t.tx.QueryRow(t.ctx,
		`SELECT EXISTS(SELECT 1 FROM resource_version WHERE resource_id = $1 AND version = $2)`,
		rid, version).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		return fmt.Errorf("%w: cannot activate %q version %d, which does not exist",
			store.ErrNotFound, resource, version)
	}

	_, err = t.tx.Exec(t.ctx, `UPDATE resource SET active_version = $2 WHERE id = $1`, rid, version)
	return err
}

// --- deployment history ---

func (t *pgTx) AppendDeploymentHistory(
	key store.ProjectKey, resource string, e store.DeploymentHistoryEntry,
) error {
	rid, err := t.resourceID(key, resource)
	if err != nil {
		return err
	}
	if e.DeployedAt.IsZero() {
		e.DeployedAt = time.Now().UTC()
	}

	_, err = t.tx.Exec(t.ctx, `
		INSERT INTO deployment_history
			(resource_id, version, deployed_by, deployed_at, is_rollback, rollback_from, rollback_to)
		VALUES ($1,$2,$3,$4,$5,$6,$7)`,
		rid, e.Version, e.DeployedBy, e.DeployedAt, e.IsRollback, e.RollbackFrom, e.RollbackTo)
	return err
}

func (t *pgTx) ListDeploymentHistory(
	key store.ProjectKey, resource string, version uint32,
) ([]store.DeploymentHistoryEntry, error) {
	rid, err := t.resourceID(key, resource)
	if err != nil {
		return nil, err
	}

	// Oldest first, by insertion order. The identity column is the authority
	// rather than deployed_at, which two activations in the same instant
	// share.
	rows, err := t.tx.Query(t.ctx, `
		SELECT version, deployed_by, deployed_at, is_rollback, rollback_from, rollback_to
		FROM deployment_history
		WHERE resource_id = $1 AND version = $2
		ORDER BY id ASC`, rid, version)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []store.DeploymentHistoryEntry{}
	for rows.Next() {
		var e store.DeploymentHistoryEntry
		if err := rows.Scan(&e.Version, &e.DeployedBy, &e.DeployedAt,
			&e.IsRollback, &e.RollbackFrom, &e.RollbackTo); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// --- gatekeeper history ---

func (t *pgTx) AppendGatekeeperHistory(
	key store.ProjectKey, resource string, e store.GatekeeperHistoryEntry,
) error {
	rid, err := t.resourceID(key, resource)
	if err != nil {
		return err
	}
	if e.UpdatedAt.IsZero() {
		e.UpdatedAt = time.Now().UTC()
	}

	_, err = t.tx.Exec(t.ctx, `
		INSERT INTO gatekeeper_history (resource_id, script, updated_by, updated_at)
		VALUES ($1,$2,$3,$4)`, rid, e.Script, e.UpdatedBy, e.UpdatedAt)
	return err
}

func (t *pgTx) ListGatekeeperHistory(
	key store.ProjectKey, resource string,
) ([]store.GatekeeperHistoryEntry, error) {
	rid, err := t.resourceID(key, resource)
	if err != nil {
		return nil, err
	}

	// Newest first, the opposite of deployment history. Both orderings are
	// wire contracts: a reader wants the most recently superseded script at
	// the top, and the full activation sequence in order.
	rows, err := t.tx.Query(t.ctx, `
		SELECT script, updated_by, updated_at FROM gatekeeper_history
		WHERE resource_id = $1 ORDER BY id DESC`, rid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []store.GatekeeperHistoryEntry{}
	for rows.Next() {
		var e store.GatekeeperHistoryEntry
		if err := rows.Scan(&e.Script, &e.UpdatedBy, &e.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// --- users ---

func (t *pgTx) PutUser(u store.User) error {
	_, err := t.tx.Exec(t.ctx, `
		INSERT INTO sailor_user
			(email, username, password_argon2, password_hash, permissions, roles, allowed_apps)
		VALUES ($1,$2,$3,$4,$5,$6,$7)
		ON CONFLICT (email) DO UPDATE SET
			username = EXCLUDED.username,
			password_argon2 = EXCLUDED.password_argon2,
			password_hash = EXCLUDED.password_hash,
			permissions = EXCLUDED.permissions,
			roles = EXCLUDED.roles,
			allowed_apps = EXCLUDED.allowed_apps`,
		u.Email, u.Username, u.PasswordArgon2, u.PasswordHash[:],
		nonNil(u.Permissions), nonNil(u.Roles), nonNil(u.AllowedApps))
	return err
}

func (t *pgTx) GetUser(email string) (store.User, error) {
	var (
		u    store.User
		hash []byte
	)
	err := t.tx.QueryRow(t.ctx, `
		SELECT email, username, password_argon2, password_hash, permissions, roles, allowed_apps
		FROM sailor_user WHERE email = $1`, email).
		Scan(&u.Email, &u.Username, &u.PasswordArgon2, &hash, &u.Permissions, &u.Roles, &u.AllowedApps)
	if err != nil {
		return store.User{}, notFound(err, "user %q", email)
	}
	copy(u.PasswordHash[:], hash)
	return u, nil
}

// nonNil keeps a nil slice out of a NOT NULL text[] column, where it would
// otherwise be rejected.
func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// --- instance settings ---

func (t *pgTx) GetSettings() (store.InstanceSettings, error) {
	var (
		s   store.InstanceSettings
		raw []byte
	)
	err := t.tx.QueryRow(t.ctx,
		`SELECT instance_id, key_canary, host_url, raw FROM instance_settings`).
		Scan(&s.InstanceID, &s.KeyCanary, &s.HostURL, &raw)
	if err != nil {
		return store.InstanceSettings{}, notFound(err, "instance settings")
	}

	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &s.Raw); err != nil {
			return store.InstanceSettings{}, fmt.Errorf("decoding settings blocks: %w", err)
		}
	}
	return s, nil
}

func (t *pgTx) PutSettings(s store.InstanceSettings) error {
	raw, err := json.Marshal(nonNilMap(s.Raw))
	if err != nil {
		return err
	}

	_, err = t.tx.Exec(t.ctx, `
		INSERT INTO instance_settings (only_row, instance_id, key_canary, host_url, raw)
		VALUES (true, $1, $2, $3, $4)
		ON CONFLICT (only_row) DO UPDATE SET
			instance_id = EXCLUDED.instance_id,
			key_canary  = EXCLUDED.key_canary,
			host_url    = EXCLUDED.host_url,
			raw         = EXCLUDED.raw`,
		s.InstanceID, s.KeyCanary, s.HostURL, raw)
	return err
}

func nonNilMap(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	return m
}

// --- audit ---

func (t *pgTx) AppendAudit(e store.AuditEvent) error {
	if e.Timestamp.IsZero() {
		e.Timestamp = time.Now().UTC()
	}

	var details []byte
	if e.Details != nil {
		b, err := json.Marshal(e.Details)
		if err != nil {
			return err
		}
		details = b
	}

	_, err := t.tx.Exec(t.ctx, `
		INSERT INTO audit_event (ts, username, namespace, app, action, details)
		VALUES ($1,$2,$3,$4,$5,$6)`,
		e.Timestamp, e.Username, e.Namespace, e.App, e.Action, details)
	return err
}

func (t *pgTx) ListAudit(n int) ([]store.AuditEvent, error) {
	if n <= 0 {
		return []store.AuditEvent{}, nil
	}

	// Newest first by APPEND order, not by timestamp: two events in the same
	// instant must both survive in the order they happened, and sorting by
	// time alone would make that pair arbitrary.
	rows, err := t.tx.Query(t.ctx, `
		SELECT ts, username, namespace, app, action, details
		FROM audit_event ORDER BY id DESC LIMIT $1`, n)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []store.AuditEvent{}
	for rows.Next() {
		var (
			e       store.AuditEvent
			details []byte
		)
		if err := rows.Scan(&e.Timestamp, &e.Username, &e.Namespace,
			&e.App, &e.Action, &details); err != nil {
			return nil, err
		}
		if len(details) > 0 {
			if err := json.Unmarshal(details, &e.Details); err != nil {
				return nil, err
			}
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// --- app tokens ---

func (t *pgTx) PutAppToken(key store.ProjectKey, tok store.AppToken) error {
	pid, err := t.projectID(key)
	if err != nil {
		return err
	}
	if tok.CreatedAt.IsZero() {
		tok.CreatedAt = time.Now().UTC()
	}

	_, err = t.tx.Exec(t.ctx, `
		INSERT INTO app_token (id, project_id, token_hash, note, created_at, expires_at, revoked)
		VALUES ($1,$2,$3,$4,$5,$6,$7)
		ON CONFLICT (id) DO UPDATE SET
			token_hash = EXCLUDED.token_hash,
			note = EXCLUDED.note,
			expires_at = EXCLUDED.expires_at,
			revoked = EXCLUDED.revoked`,
		tok.ID, pid, tok.TokenHash, tok.Note, tok.CreatedAt, tok.ExpiresAt, tok.Revoked)
	return err
}

func (t *pgTx) GetAppToken(key store.ProjectKey, id string) (store.AppToken, error) {
	pid, err := t.projectID(key)
	if err != nil {
		return store.AppToken{}, err
	}

	var tok store.AppToken
	err = t.tx.QueryRow(t.ctx, `
		SELECT id, token_hash, note, created_at, expires_at, revoked
		FROM app_token WHERE project_id = $1 AND id = $2`, pid, id).
		Scan(&tok.ID, &tok.TokenHash, &tok.Note, &tok.CreatedAt, &tok.ExpiresAt, &tok.Revoked)
	if err != nil {
		return store.AppToken{}, notFound(err, "app token %q in %q", id, key)
	}
	return tok, nil
}

func (t *pgTx) ListAppTokens(key store.ProjectKey) ([]store.AppToken, error) {
	pid, err := t.projectID(key)
	if err != nil {
		return nil, err
	}

	rows, err := t.tx.Query(t.ctx, `
		SELECT id, token_hash, note, created_at, expires_at, revoked
		FROM app_token WHERE project_id = $1
		ORDER BY created_at DESC, id DESC`, pid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []store.AppToken{}
	for rows.Next() {
		var tok store.AppToken
		if err := rows.Scan(&tok.ID, &tok.TokenHash, &tok.Note, &tok.CreatedAt,
			&tok.ExpiresAt, &tok.Revoked); err != nil {
			return nil, err
		}
		out = append(out, tok)
	}
	return out, rows.Err()
}

// --- opaque auth tokens ---

func (t *pgTx) PutAuthToken(tok store.AuthToken) error {
	if tok.CreatedAt.IsZero() {
		tok.CreatedAt = time.Now().UTC()
	}
	_, err := t.tx.Exec(t.ctx, `
		INSERT INTO auth_token (id, token_hash, kind, user_email, project_key, note, created_at, expires_at, revoked)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)
		ON CONFLICT (id) DO UPDATE SET
			token_hash = EXCLUDED.token_hash,
			note = EXCLUDED.note,
			expires_at = EXCLUDED.expires_at,
			revoked = EXCLUDED.revoked`,
		tok.ID, tok.TokenHash, string(tok.Kind), tok.UserEmail, string(tok.ProjectKey),
		tok.Note, tok.CreatedAt, tok.ExpiresAt, tok.Revoked)
	if isUniqueViolation(err) {
		return fmt.Errorf("%w: auth token hash already exists", store.ErrAlreadyExists)
	}
	return err
}

func (t *pgTx) GetAuthTokenByHash(tokenHash string) (store.AuthToken, error) {
	var (
		tok  store.AuthToken
		kind string
		pk   string
	)
	err := t.tx.QueryRow(t.ctx, `
		SELECT id, token_hash, kind, user_email, project_key, note, created_at, expires_at, revoked
		FROM auth_token WHERE token_hash = $1`, tokenHash).
		Scan(&tok.ID, &tok.TokenHash, &kind, &tok.UserEmail, &pk, &tok.Note, &tok.CreatedAt, &tok.ExpiresAt, &tok.Revoked)
	if err != nil {
		return store.AuthToken{}, notFound(err, "auth token")
	}
	tok.Kind = store.AuthTokenKind(kind)
	tok.ProjectKey = store.ProjectKey(pk)
	return tok, nil
}

func (t *pgTx) RevokeAuthToken(id string) error {
	tag, err := t.tx.Exec(t.ctx, `UPDATE auth_token SET revoked = true WHERE id = $1`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("%w: auth token %q", store.ErrNotFound, id)
	}
	return nil
}

func (t *pgTx) RevokeUserTokens(email string) error {
	_, err := t.tx.Exec(t.ctx, `UPDATE auth_token SET revoked = true WHERE kind = 'user' AND user_email = $1`, email)
	return err
}

func (t *pgTx) UpdateReleaseContent(
	key store.ProjectKey, resource string, version uint32, content []byte, diff string,
) error {
	rid, err := t.resourceID(key, resource)
	if err != nil {
		return err
	}
	tag, err := t.tx.Exec(t.ctx, `
		UPDATE resource_version SET content = $1, content_digest = $2, diff = $3
		WHERE resource_id = $4 AND version = $5`,
		content, store.Digest(content), diff, rid, int32(version))
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("%w: %q version %d", store.ErrNotFound, resource, version)
	}
	return nil
}
