package storage

import (
	"context"
	"time"

	"localirs/internal/finding"
)

// NotifierStore is the notifier's view of storage, bound to one notifier
// name.
type NotifierStore struct {
	P    *Postgres
	Name string
}

// ListOpenProblems returns the open findings a notifier may speak about, on
// hosts still in the registry: critical findings of the given checks, and
// every service_down finding. EpisodeStartedAt is when the problem last
// started, reopened or changed severity. Acknowledged and suppressed findings
// are returned too; the caller decides with EffectiveStatus.
func (s NotifierStore) ListOpenProblems(ctx context.Context, checks []string) ([]finding.Finding, error) {
	rows, err := s.P.pool.Query(ctx, `
		SELECT f.finding_id, f.host_id, h.name, f.check_name, f.subject, f.severity,
		       f.lifecycle_status, f.disposition, f.first_seen, ev.occurred_at, ev.id, f.last_seen,
		       f.evidence, f.suppress_until
		FROM findings f
		JOIN hosts h ON h.id = f.host_id
		JOIN LATERAL (
		    SELECT e.id, e.occurred_at FROM finding_events e
		    WHERE e.finding_id = f.finding_id AND e.event_type IN ('new', 'reopened', 'severity_changed')
		    ORDER BY e.id DESC LIMIT 1
		) ev ON true
		WHERE f.lifecycle_status IN ('new', 'ongoing')
		  AND h.enabled
		  AND ((f.severity = 'critical' AND f.check_name = ANY($1)) OR f.check_name = $2)
		ORDER BY ev.id
	`, checks, finding.CheckServiceDown)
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
			&lifecycleValue, &dispositionValue, &item.FirstSeen, &item.EpisodeStartedAt, &item.AlertStateEventID, &item.LastSeen,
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

// ListAlerts returns every alert this notifier has sent and not closed, with
// the present state of its finding.
func (s NotifierStore) ListAlerts(ctx context.Context) ([]finding.Alert, error) {
	rows, err := s.P.pool.Query(ctx, `
		SELECT a.finding_id, h.name, h.enabled, f.check_name, f.subject, f.severity,
		       f.lifecycle_status, f.evidence, f.resolved_at, a.since, a.last_sent_at
		FROM notifier_alerts a
		JOIN findings f ON f.finding_id = a.finding_id
		JOIN hosts h ON h.id = f.host_id
		WHERE a.name = $1 AND a.closed_at IS NULL
		ORDER BY a.since, a.finding_id
	`, s.Name)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]finding.Alert, 0)
	for rows.Next() {
		var item finding.Alert
		var lifecycleValue string
		var evidence []byte
		if err := rows.Scan(&item.FindingID, &item.HostName, &item.HostEnabled, &item.Check, &item.Subject, &item.Severity,
			&lifecycleValue, &evidence, &item.ResolvedAt, &item.Since, &item.LastSentAt); err != nil {
			return nil, err
		}
		item.LifecycleStatus = finding.LifecycleStatus(lifecycleValue)
		item.Evidence = append([]byte(nil), evidence...)
		items = append(items, item)
	}
	return items, rows.Err()
}

// LastSent returns when a message last went out for each host and check since
// a cutoff, closed alerts included. The key is finding.HostCheckKey.
func (s NotifierStore) LastSent(ctx context.Context, since time.Time) (map[string]time.Time, error) {
	rows, err := s.P.pool.Query(ctx, `
		SELECT h.name, f.check_name, max(a.last_sent_at)
		FROM notifier_alerts a
		JOIN findings f ON f.finding_id = a.finding_id
		JOIN hosts h ON h.id = f.host_id
		WHERE a.name = $1 AND a.last_sent_at > $2
		GROUP BY h.name, f.check_name
	`, s.Name, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := map[string]time.Time{}
	for rows.Next() {
		var hostName, check string
		var at time.Time
		if err := rows.Scan(&hostName, &check, &at); err != nil {
			return nil, err
		}
		result[finding.HostCheckKey(hostName, check)] = at
	}
	return result, rows.Err()
}

// SaveSent records that a message about these findings went out. since maps
// each finding to the start of its problem. A closed alert opens again; an
// open one keeps its start.
func (s NotifierStore) SaveSent(ctx context.Context, since map[string]time.Time, at time.Time) error {
	ids := make([]string, 0, len(since))
	starts := make([]time.Time, 0, len(since))
	for id, start := range since {
		ids, starts = append(ids, id), append(starts, start)
	}
	_, err := s.P.pool.Exec(ctx, `
		INSERT INTO notifier_alerts AS a (name, finding_id, since, last_sent_at)
		SELECT $1, n.finding_id, n.since, $2
		FROM unnest($3::text[], $4::timestamptz[]) AS n(finding_id, since)
		ON CONFLICT (name, finding_id) DO UPDATE
		SET since = CASE WHEN a.closed_at IS NULL THEN a.since ELSE EXCLUDED.since END,
		    last_sent_at = EXCLUDED.last_sent_at, closed_at = NULL
	`, s.Name, at, ids, starts)
	return err
}

// CloseAlerts marks alerts as over.
func (s NotifierStore) CloseAlerts(ctx context.Context, ids []string, at time.Time) error {
	_, err := s.P.pool.Exec(ctx, `
		UPDATE notifier_alerts SET closed_at = $3
		WHERE name = $1 AND finding_id = ANY($2::text[])
	`, s.Name, ids, at)
	return err
}
