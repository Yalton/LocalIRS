package storage

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"localirs/internal/finding"
)

// ListAlertCandidates returns critical findings of the given checks that are
// not resolved and whose latest new, reopened or severity_changed event has
// an id above afterEventID. AlertStateEventID is filled for every check here
// (ListFindings fills it only for disk_pressure). Acknowledged and suppressed
// findings are returned too; the caller decides with EffectiveStatus.
func (p *Postgres) ListAlertCandidates(ctx context.Context, checks []string, afterEventID int64, now time.Time) ([]finding.Finding, error) {
	rows, err := p.pool.Query(ctx, `
		SELECT f.finding_id, f.host_id, h.name, f.check_name, f.subject, f.severity,
		       f.lifecycle_status, f.disposition, f.first_seen, ev.id, f.last_seen,
		       f.evidence, f.suppress_until
		FROM findings f
		JOIN hosts h ON h.id = f.host_id
		JOIN LATERAL (
		    SELECT e.id FROM finding_events e
		    WHERE e.finding_id = f.finding_id AND e.event_type IN ('new', 'reopened', 'severity_changed')
		    ORDER BY e.id DESC LIMIT 1
		) ev ON true
		WHERE f.severity = 'critical'
		  AND f.lifecycle_status IN ('new', 'ongoing')
		  AND f.check_name = ANY($1)
		  AND ev.id > $2
		ORDER BY ev.id
	`, checks, afterEventID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]finding.Finding, 0)
	for rows.Next() {
		var item finding.Finding
		var lifecycleValue, dispositionValue string
		var evidence []byte
		if err := rows.Scan(
			&item.FindingID, &item.HostID, &item.HostName, &item.Check, &item.Subject, &item.Severity,
			&lifecycleValue, &dispositionValue, &item.FirstSeen, &item.AlertStateEventID, &item.LastSeen,
			&evidence, &item.SuppressUntil,
		); err != nil {
			return nil, err
		}
		item.LifecycleStatus = finding.LifecycleStatus(lifecycleValue)
		item.Disposition = finding.Disposition(dispositionValue)
		item.Evidence = append([]byte(nil), evidence...)
		items = append(items, item)
	}
	return items, rows.Err()
}

// NotifierWatermark returns the highest event id the named notifier has
// delivered, or 0 when it has delivered nothing.
func (p *Postgres) NotifierWatermark(ctx context.Context, name string) (int64, error) {
	var id int64
	err := p.pool.QueryRow(ctx, `SELECT last_event_id FROM notifier_watermarks WHERE name = $1`, name).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	return id, err
}

// SetNotifierWatermark records delivery up to eventID. It never moves the
// watermark backwards.
func (p *Postgres) SetNotifierWatermark(ctx context.Context, name string, eventID int64) error {
	_, err := p.pool.Exec(ctx, `
		INSERT INTO notifier_watermarks (name, last_event_id, updated_at)
		VALUES ($1, $2, now())
		ON CONFLICT (name) DO UPDATE
		SET last_event_id = GREATEST(notifier_watermarks.last_event_id, EXCLUDED.last_event_id),
		    updated_at = EXCLUDED.updated_at
	`, name, eventID)
	return err
}
