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

// This file is the Postgres half of the publish/dispatch/target tables
// described in internal/store/store.go. Split out from pgstore.go because
// the publishstatus plumbing (stringifying/parsing six separate enums) is
// substantial enough to deserve its own file rather than growing the
// original past the point a reviewer can hold it in one pass.
package pgstore

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/sailorhq/sailor/internal/publishstatus"
	"github.com/sailorhq/sailor/internal/store"
)

// --- publish intents ---

func (t *pgTx) CreatePublishIntent(key store.ProjectKey, intent store.PublishIntent) error {
	rid, err := t.resourceID(key, intent.Resource)
	if err != nil {
		return err
	}

	createdAt := intent.CreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}

	_, err = t.tx.Exec(t.ctx, `
		INSERT INTO publish_intent (id, resource_id, version, created_by, created_at)
		VALUES ($1, $2, $3, $4, $5)`,
		intent.ID, rid, intent.Version, intent.CreatedBy, createdAt)
	if isUniqueViolation(err) {
		return fmt.Errorf("%w: publish intent %q", store.ErrAlreadyExists, intent.ID)
	}
	return err
}

func (t *pgTx) GetPublishIntent(key store.ProjectKey, id string) (store.PublishIntent, error) {
	var intent store.PublishIntent
	err := t.tx.QueryRow(t.ctx, `
		SELECT pi.id, r.name, pi.version, pi.created_by, pi.created_at
		FROM publish_intent pi
		JOIN resource r ON r.id = pi.resource_id
		JOIN project p ON p.id = r.project_id
		WHERE p.project_key = $1 AND pi.id = $2`, string(key), id).
		Scan(&intent.ID, &intent.Resource, &intent.Version, &intent.CreatedBy, &intent.CreatedAt)
	if err != nil {
		return store.PublishIntent{}, notFound(err, "publish intent %q", id)
	}
	return intent, nil
}

// --- publish dispatches ---

func (t *pgTx) CreatePublishDispatch(key store.ProjectKey, d store.PublishDispatch) error {
	status := d.Status
	if status == "" {
		status = store.DispatchPending
	}
	_, err := t.tx.Exec(t.ctx, `
		INSERT INTO publish_dispatch (intent_id, plug, target_uri, attempt, status)
		VALUES ($1, $2, $3, $4, $5)`,
		d.IntentID, d.Plug, d.TargetURI, d.Attempt, string(status))
	if isUniqueViolation(err) {
		return fmt.Errorf("%w: dispatch for plug %q under intent %q",
			store.ErrAlreadyExists, d.Plug, d.IntentID)
	}
	return err
}

func (t *pgTx) UpdatePublishDispatch(key store.ProjectKey, d store.PublishDispatch) error {
	status := d.Status
	if status == "" {
		status = store.DispatchReported
	}
	reportedAt := nullableTime(d.Reported.At)

	tag, err := t.tx.Exec(t.ctx, `
		UPDATE publish_dispatch SET
			target_uri = $3, attempt = $4, status = $5,
			reported_known = $6, reported_version = $7, reported_payload_digest = $8,
			reported_outcome = $9, reported_verified_readback = $10,
			reported_indeterminate = $11, reported_at = $12,
			message = $13
		WHERE intent_id = $1 AND plug = $2`,
		d.IntentID, d.Plug, d.TargetURI, d.Attempt, string(status),
		d.Reported.Known, d.Reported.Version, string(d.Reported.PayloadDigest),
		d.Reported.Outcome.String(), d.Reported.VerifiedReadback,
		d.Reported.Indeterminate, reportedAt,
		d.Message)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("%w: dispatch for plug %q under intent %q",
			store.ErrNotFound, d.Plug, d.IntentID)
	}
	return nil
}

func (t *pgTx) ListPublishDispatches(key store.ProjectKey, intentID string) ([]store.PublishDispatch, error) {
	rows, err := t.tx.Query(t.ctx, `
		SELECT intent_id, plug, target_uri, attempt, status,
			reported_known, reported_version, reported_payload_digest,
			reported_outcome, reported_verified_readback, reported_indeterminate, reported_at,
			message
		FROM publish_dispatch
		WHERE intent_id = $1
		ORDER BY id`, intentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []store.PublishDispatch{}
	for rows.Next() {
		d, err := scanPublishDispatch(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func scanPublishDispatch(row pgx.Row) (store.PublishDispatch, error) {
	var (
		d          store.PublishDispatch
		status     string
		outcome    string
		digest     string
		reportedAt sql.NullTime
	)
	err := row.Scan(&d.IntentID, &d.Plug, &d.TargetURI, &d.Attempt, &status,
		&d.Reported.Known, &d.Reported.Version, &digest,
		&outcome, &d.Reported.VerifiedReadback, &d.Reported.Indeterminate, &reportedAt,
		&d.Message)
	if err != nil {
		return store.PublishDispatch{}, err
	}
	d.Status = store.DispatchStatus(status)
	d.Reported.PayloadDigest = publishstatus.Digest(digest)
	if reportedAt.Valid {
		d.Reported.At = reportedAt.Time
	}
	d.Reported.Outcome, err = publishstatus.ParseApplyOutcome(outcome)
	if err != nil {
		return store.PublishDispatch{}, fmt.Errorf("dispatch for plug %q under intent %q: %w",
			d.Plug, d.IntentID, err)
	}
	return d, nil
}

// --- publish targets ---

func (t *pgTx) UpsertPublishTarget(key store.ProjectKey, target store.PublishTarget) error {
	if err := store.ValidateSyncStateInvariant(target); err != nil {
		return err
	}

	rid, err := t.resourceID(key, target.Resource)
	if err != nil {
		return err
	}

	_, err = t.tx.Exec(t.ctx, `
		INSERT INTO publish_target (
			resource_id, target_uri, plug, kind,
			desired_known, desired_version, desired_content_digest, desired_payload_digest,
			desired_digest_source, desired_set_at,
			reported_known, reported_version, reported_payload_digest, reported_outcome,
			reported_verified_readback, reported_indeterminate, reported_at,
			observed_known, observed_presence, observed_version, observed_payload_digest,
			observed_owner, observed_at,
			sync_state, unknown_reason
		) VALUES (
			$1, $2, $3, $4,
			$5, $6, $7, $8, $9, $10,
			$11, $12, $13, $14, $15, $16, $17,
			$18, $19, $20, $21, $22, $23,
			$24, $25
		)
		ON CONFLICT (resource_id, target_uri) DO UPDATE SET
			plug = EXCLUDED.plug, kind = EXCLUDED.kind,
			desired_known = EXCLUDED.desired_known, desired_version = EXCLUDED.desired_version,
			desired_content_digest = EXCLUDED.desired_content_digest,
			desired_payload_digest = EXCLUDED.desired_payload_digest,
			desired_digest_source = EXCLUDED.desired_digest_source,
			desired_set_at = EXCLUDED.desired_set_at,
			reported_known = EXCLUDED.reported_known, reported_version = EXCLUDED.reported_version,
			reported_payload_digest = EXCLUDED.reported_payload_digest,
			reported_outcome = EXCLUDED.reported_outcome,
			reported_verified_readback = EXCLUDED.reported_verified_readback,
			reported_indeterminate = EXCLUDED.reported_indeterminate,
			reported_at = EXCLUDED.reported_at,
			observed_known = EXCLUDED.observed_known, observed_presence = EXCLUDED.observed_presence,
			observed_version = EXCLUDED.observed_version,
			observed_payload_digest = EXCLUDED.observed_payload_digest,
			observed_owner = EXCLUDED.observed_owner, observed_at = EXCLUDED.observed_at,
			sync_state = EXCLUDED.sync_state, unknown_reason = EXCLUDED.unknown_reason`,
		rid, target.TargetURI, target.Plug, target.Kind,
		target.Desired.Known, target.Desired.Version, string(target.Desired.ContentDigest),
		string(target.Desired.PayloadDigest), target.Desired.DigestSource.String(),
		nullableTime(target.Desired.SetAt),
		target.Reported.Known, target.Reported.Version, string(target.Reported.PayloadDigest),
		target.Reported.Outcome.String(), target.Reported.VerifiedReadback,
		target.Reported.Indeterminate, nullableTime(target.Reported.At),
		target.Observed.Known, target.Observed.Presence.String(), target.Observed.Version,
		string(target.Observed.PayloadDigest), target.Observed.Owner, nullableTime(target.Observed.At),
		target.SyncState.String(), target.UnknownReason.String(),
	)
	return err
}

func (t *pgTx) GetPublishTarget(key store.ProjectKey, resource, targetURI string) (store.PublishTarget, error) {
	rid, err := t.resourceID(key, resource)
	if err != nil {
		return store.PublishTarget{}, err
	}

	row := t.tx.QueryRow(t.ctx, publishTargetSelect+` WHERE pt.resource_id = $1 AND pt.target_uri = $2`,
		rid, targetURI)
	target, err := scanPublishTarget(row, resource)
	if err != nil {
		return store.PublishTarget{}, notFound(err, "publish target %q for %q", targetURI, resource)
	}
	return target, nil
}

func (t *pgTx) ListPublishTargets(key store.ProjectKey, resource string) ([]store.PublishTarget, error) {
	rid, err := t.resourceID(key, resource)
	if err != nil {
		return nil, err
	}

	rows, err := t.tx.Query(t.ctx, publishTargetSelect+` WHERE pt.resource_id = $1`, rid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []store.PublishTarget{}
	for rows.Next() {
		target, err := scanPublishTarget(rows, resource)
		if err != nil {
			return nil, err
		}
		out = append(out, target)
	}
	return out, rows.Err()
}

// --- consumer sightings ---

func (t *pgTx) UpsertConsumerSighting(key store.ProjectKey, s store.ConsumerSighting) error {
	rid, err := t.resourceID(key, s.Resource)
	if err != nil {
		return err
	}

	var details []byte
	if s.Details != nil {
		b, err := json.Marshal(s.Details)
		if err != nil {
			return err
		}
		details = b
	}

	reportedAt := s.ReportedAt
	if reportedAt.IsZero() {
		reportedAt = time.Now().UTC()
	}

	_, err = t.tx.Exec(t.ctx, `
		INSERT INTO consumer_sighting (resource_id, consumer, version, digest, details, reported_at)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (resource_id, consumer) DO UPDATE SET
			version = EXCLUDED.version, digest = EXCLUDED.digest,
			details = EXCLUDED.details, reported_at = EXCLUDED.reported_at`,
		rid, s.Consumer, s.Version, s.Digest, details, reportedAt)
	return err
}

func (t *pgTx) ListConsumerSightings(key store.ProjectKey, resource string) ([]store.ConsumerSighting, error) {
	rid, err := t.resourceID(key, resource)
	if err != nil {
		return nil, err
	}

	rows, err := t.tx.Query(t.ctx, `
		SELECT consumer, version, digest, details, reported_at
		FROM consumer_sighting WHERE resource_id = $1`, rid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []store.ConsumerSighting{}
	for rows.Next() {
		var (
			s       store.ConsumerSighting
			details []byte
		)
		if err := rows.Scan(&s.Consumer, &s.Version, &s.Digest, &details, &s.ReportedAt); err != nil {
			return nil, err
		}
		if len(details) > 0 {
			if err := json.Unmarshal(details, &s.Details); err != nil {
				return nil, err
			}
		}
		s.Resource = resource
		out = append(out, s)
	}
	return out, rows.Err()
}

const publishTargetSelect = `
	SELECT pt.target_uri, pt.plug, pt.kind,
		pt.desired_known, pt.desired_version, pt.desired_content_digest, pt.desired_payload_digest,
		pt.desired_digest_source, pt.desired_set_at,
		pt.reported_known, pt.reported_version, pt.reported_payload_digest, pt.reported_outcome,
		pt.reported_verified_readback, pt.reported_indeterminate, pt.reported_at,
		pt.observed_known, pt.observed_presence, pt.observed_version, pt.observed_payload_digest,
		pt.observed_owner, pt.observed_at,
		pt.sync_state, pt.unknown_reason
	FROM publish_target pt`

func scanPublishTarget(row pgx.Row, resource string) (store.PublishTarget, error) {
	var (
		target                                     store.PublishTarget
		contentDigest, payloadDigest, digestSource string
		reportedDigest, reportedOutcome            string
		observedPresence, observedDigest           string
		syncState, unknownReason                   string
		desiredSetAt, reportedAt, observedAt       sql.NullTime
	)
	err := row.Scan(
		&target.TargetURI, &target.Plug, &target.Kind,
		&target.Desired.Known, &target.Desired.Version, &contentDigest, &payloadDigest,
		&digestSource, &desiredSetAt,
		&target.Reported.Known, &target.Reported.Version, &reportedDigest, &reportedOutcome,
		&target.Reported.VerifiedReadback, &target.Reported.Indeterminate, &reportedAt,
		&target.Observed.Known, &observedPresence, &target.Observed.Version, &observedDigest,
		&target.Observed.Owner, &observedAt,
		&syncState, &unknownReason,
	)
	if err != nil {
		return store.PublishTarget{}, err
	}

	target.Resource = resource
	target.Desired.ContentDigest = publishstatus.Digest(contentDigest)
	target.Desired.PayloadDigest = publishstatus.Digest(payloadDigest)
	if desiredSetAt.Valid {
		target.Desired.SetAt = desiredSetAt.Time
	}
	target.Reported.PayloadDigest = publishstatus.Digest(reportedDigest)
	if reportedAt.Valid {
		target.Reported.At = reportedAt.Time
	}
	target.Observed.PayloadDigest = publishstatus.Digest(observedDigest)
	if observedAt.Valid {
		target.Observed.At = observedAt.Time
	}

	if target.Desired.DigestSource, err = publishstatus.ParseDigestSource(digestSource); err != nil {
		return store.PublishTarget{}, fmt.Errorf("target %q: %w", target.TargetURI, err)
	}
	if target.Reported.Outcome, err = publishstatus.ParseApplyOutcome(reportedOutcome); err != nil {
		return store.PublishTarget{}, fmt.Errorf("target %q: %w", target.TargetURI, err)
	}
	if target.Observed.Presence, err = publishstatus.ParsePresence(observedPresence); err != nil {
		return store.PublishTarget{}, fmt.Errorf("target %q: %w", target.TargetURI, err)
	}
	if target.SyncState, err = publishstatus.ParseSyncState(syncState); err != nil {
		return store.PublishTarget{}, fmt.Errorf("target %q: %w", target.TargetURI, err)
	}
	if target.UnknownReason, err = publishstatus.ParseUnknownReason(unknownReason); err != nil {
		return store.PublishTarget{}, fmt.Errorf("target %q: %w", target.TargetURI, err)
	}

	return target, nil
}

// nullableTime converts a zero time.Time to SQL NULL, so a never-set instant
// is stored as "we do not have one" rather than as the year 1 -- which would
// both lie about having a value and sort before every real timestamp in an
// ORDER BY.
func nullableTime(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t
}
