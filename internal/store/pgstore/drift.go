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
package pgstore

import (
	"time"

	"github.com/sailorhq/sailor/internal/store"
)

func (t *pgTx) AppendDriftEvent(key store.ProjectKey, e store.DriftEvent) error {
	rid, err := t.resourceID(key, e.Resource)
	if err != nil {
		return err
	}

	detectedAt := e.DetectedAt
	if detectedAt.IsZero() {
		detectedAt = time.Now().UTC()
	}

	_, err = t.tx.Exec(t.ctx, `
		INSERT INTO drift_event (resource_id, target_uri, kind, detail, detected_at)
		VALUES ($1, $2, $3, $4, $5)`,
		rid, e.TargetURI, string(e.Kind), e.Detail, detectedAt)
	return err
}

func (t *pgTx) ListDriftEvents(key store.ProjectKey, resource string, n int) ([]store.DriftEvent, error) {
	if n <= 0 {
		return []store.DriftEvent{}, nil
	}

	rid, err := t.resourceID(key, resource)
	if err != nil {
		return nil, err
	}

	rows, err := t.tx.Query(t.ctx, `
		SELECT target_uri, kind, detail, detected_at
		FROM drift_event
		WHERE resource_id = $1
		ORDER BY detected_at DESC, id DESC
		LIMIT $2`, rid, n)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []store.DriftEvent{}
	for rows.Next() {
		var e store.DriftEvent
		var kind string
		if err := rows.Scan(&e.TargetURI, &kind, &e.Detail, &e.DetectedAt); err != nil {
			return nil, err
		}
		e.Resource = resource
		e.Kind = store.DriftKind(kind)
		out = append(out, e)
	}
	return out, rows.Err()
}
