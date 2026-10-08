package storage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"localirs/internal/finding"
	"localirs/internal/sweep"
)

// applyBatch is called by Record while the sweep transaction is still open.
// It intentionally does not have a public transaction of its own: a finding
// without its source sweep, or a processed marker without its findings, would
// make catch-up and lifecycle resolution disagree about reality.
func (p *Postgres) applyBatch(ctx context.Context, tx pgx.Tx, record sweep.Record) error {
	if err := validateBatch(record.Evaluation); err != nil {
		return err
	}
	eventAt := record.ReceivedAt.UTC()
	if eventAt.IsZero() {
		eventAt = time.Now().UTC()
	}

	suppressions, err := loadActiveSuppressions(ctx, tx, eventAt)
	if err != nil {
		return err
	}
	observed := make(map[string]struct{}, len(record.Evaluation.Observations))
	for _, observation := range record.Evaluation.Observations {
		findingID := finding.IDFor(observation.HostID, observation.Check, observation.Subject)
		if _, ok := observed[findingID]; ok {
			// validateBatch has already established that a duplicate is an
			// exact duplicate, so applying it twice would only create a
			// misleading second event.
			continue
		}
		observed[findingID] = struct{}{}
		if err := p.applyObservation(ctx, tx, record, observation, findingID, suppressions, eventAt); err != nil {
			return err
		}
	}

	coverage := uniqueCoverage(record.Evaluation.Coverage)
	sort.Slice(coverage, func(i, j int) bool {
		if coverage[i].HostID != coverage[j].HostID {
			return string(coverage[i].HostID[:]) < string(coverage[j].HostID[:])
		}
		return coverage[i].Check < coverage[j].Check
	})
	for _, item := range coverage {
		if err := p.resolveCovered(ctx, tx, item, observed, record.DatasetID, eventAt); err != nil {
			return err
		}
	}

	states := uniqueContainerStates(record.Evaluation.ContainerStates)
	for _, state := range states {
		if _, err := tx.Exec(ctx, `
			INSERT INTO finding_rule_state (host_id, check_name, subject, restart_count, updated_at)
			VALUES ($1, $2, $3, $4, $5)
			ON CONFLICT (host_id, check_name, subject) DO UPDATE
			SET restart_count = EXCLUDED.restart_count, updated_at = EXCLUDED.updated_at
		`, state.HostID, finding.CheckContainerState, state.Subject, state.RestartCount, eventAt); err != nil {
			return fmt.Errorf("persist container state %s/%s: %w", state.HostID, state.Subject, err)
		}
	}
	return replaceContainerInventories(ctx, tx, record.Evaluation.Inventories, record.DatasetID, eventAt)
}

func validateBatch(batch finding.Batch) error {
	seenObservations := make(map[string]finding.Observation, len(batch.Observations))
	for _, observation := range batch.Observations {
		if err := observation.Validate(); err != nil {
			return err
		}
		if !json.Valid(observation.Evidence) {
			return fmt.Errorf("finding %s has invalid JSON evidence", finding.IDFor(observation.HostID, observation.Check, observation.Subject))
		}
		id := finding.IDFor(observation.HostID, observation.Check, observation.Subject)
		if previous, ok := seenObservations[id]; ok {
			if previous.Severity != observation.Severity || !bytes.Equal(previous.Evidence, observation.Evidence) {
				return fmt.Errorf("finding %s has conflicting duplicate observations", id)
			}
			continue
		}
		seenObservations[id] = observation
	}
	for _, coverage := range batch.Coverage {
		if coverage.HostID == uuid.Nil {
			return errors.New("finding coverage host ID must not be nil")
		}
		if strings.TrimSpace(coverage.Check) == "" {
			return errors.New("finding coverage check must not be empty")
		}
	}
	seenStates := make(map[string]struct{}, len(batch.ContainerStates))
	for _, state := range batch.ContainerStates {
		if state.HostID == uuid.Nil {
			return errors.New("container state host ID must not be nil")
		}
		if strings.TrimSpace(state.Subject) == "" {
			return errors.New("container state subject must not be empty")
		}
		if state.RestartCount < 0 {
			return fmt.Errorf("container state %s/%s has a negative restart count", state.HostID, state.Subject)
		}
		key := state.HostID.String() + "\x00" + state.Subject
		if _, ok := seenStates[key]; ok {
			return fmt.Errorf("container state %s is duplicated", key)
		}
		seenStates[key] = struct{}{}
	}
	seenInventories := make(map[uuid.UUID]struct{}, len(batch.Inventories))
	for _, inventory := range batch.Inventories {
		if inventory.HostID == uuid.Nil {
			return errors.New("container inventory host ID must not be nil")
		}
		if _, ok := seenInventories[inventory.HostID]; ok {
			return fmt.Errorf("container inventory for host %s is duplicated", inventory.HostID)
		}
		seenInventories[inventory.HostID] = struct{}{}
		for _, c := range inventory.Containers {
			if strings.TrimSpace(c.Name) == "" {
				return fmt.Errorf("container inventory for host %s has an empty name", inventory.HostID)
			}
		}
	}
	return nil
}

func uniqueCoverage(items []finding.Coverage) []finding.Coverage {
	seen := make(map[string]struct{}, len(items))
	result := make([]finding.Coverage, 0, len(items))
	for _, item := range items {
		key := item.HostID.String() + "\x00" + item.Check
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		result = append(result, item)
	}
	return result
}

func uniqueContainerStates(items []finding.ContainerState) []finding.ContainerState {
	result := append([]finding.ContainerState(nil), items...)
	sort.Slice(result, func(i, j int) bool {
		if result[i].HostID != result[j].HostID {
			return string(result[i].HostID[:]) < string(result[j].HostID[:])
		}
		return result[i].Subject < result[j].Subject
	})
	return result
}

func loadActiveSuppressions(ctx context.Context, tx pgx.Tx, at time.Time) ([]finding.Suppression, error) {
	rows, err := tx.Query(ctx, `
		SELECT id, host_pattern, check_pattern, subject_pattern, expires_at, note, created_at
		FROM suppressions
		WHERE expires_at IS NULL OR expires_at > $1
		ORDER BY id
	`, at)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]finding.Suppression, 0)
	for rows.Next() {
		var item finding.Suppression
		if err := rows.Scan(&item.ID, &item.HostPattern, &item.CheckPattern, &item.SubjectPattern, &item.ExpiresAt, &item.Note, &item.CreatedAt); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func (p *Postgres) applyObservation(ctx context.Context, tx pgx.Tx, record sweep.Record, observation finding.Observation, findingID string, suppressions []finding.Suppression, eventAt time.Time) error {
	var hostName string
	if err := tx.QueryRow(ctx, `SELECT name FROM hosts WHERE id = $1`, observation.HostID).Scan(&hostName); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("finding %s references unknown host %s", findingID, observation.HostID)
		}
		return err
	}
	matched := matchingSuppression(suppressions, hostName, observation.Check, observation.Subject)

	var lifecycleValue, dispositionValue string
	var firstSeen, lastSeen time.Time
	var resolvedAt, suppressUntil *time.Time
	var oldSeverity string
	var ackNoteValue pgtype.Text
	err := tx.QueryRow(ctx, `
		SELECT lifecycle_status, disposition, first_seen, last_seen, resolved_at, ack_note, suppress_until, severity
		FROM findings
		WHERE finding_id = $1
		FOR UPDATE
	`, findingID).Scan(&lifecycleValue, &dispositionValue, &firstSeen, &lastSeen, &resolvedAt, &ackNoteValue, &suppressUntil, &oldSeverity)
	if errors.Is(err, pgx.ErrNoRows) {
		lifecycle := finding.LifecycleNew
		disposition := finding.DispositionActive
		var matchedUntil *time.Time
		if matched != nil {
			disposition = finding.DispositionSuppressed
			matchedUntil = matched.ExpiresAt
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO findings (
				finding_id, host_id, check_name, subject, severity, lifecycle_status,
				disposition, first_seen, last_seen, evidence, dataset_id, suppress_until
			)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $8, $9, $10, $11)
		`, findingID, observation.HostID, observation.Check, observation.Subject, observation.Severity,
			lifecycle, disposition, eventAt, observation.Evidence, record.DatasetID, matchedUntil); err != nil {
			return fmt.Errorf("insert finding %s: %w", findingID, err)
		}
		if err := insertFindingEvent(ctx, tx, findingID, "new", "", string(lifecycle), eventAt, record.DatasetID, ""); err != nil {
			return err
		}
		if matched != nil {
			if err := insertFindingEvent(ctx, tx, findingID, "suppressed", "", string(lifecycle), eventAt, record.DatasetID, matched.Note); err != nil {
				return err
			}
		}
		return nil
	}
	if err != nil {
		return err
	}
	var ackNote *string
	if ackNoteValue.Valid {
		value := ackNoteValue.String
		ackNote = &value
	}

	oldLifecycle := finding.LifecycleStatus(lifecycleValue)
	oldDisposition := finding.Disposition(dispositionValue)
	newLifecycle := oldLifecycle
	eventType := ""
	switch oldLifecycle {
	case finding.LifecycleNew:
		newLifecycle = finding.LifecycleOngoing
		eventType = "ongoing"
	case finding.LifecycleResolved:
		newLifecycle = finding.LifecycleNew
		eventType = "reopened"
		resolvedAt = nil
		oldDisposition = finding.DispositionActive
		ackNote = nil
		suppressUntil = nil
	case finding.LifecycleOngoing:
		// A repeated observation remains ongoing; last_seen and evidence
		// still advance below without generating a noisy event per sweep.
	default:
		return fmt.Errorf("finding %s has unknown lifecycle status %q", findingID, lifecycleValue)
	}

	newDisposition := oldDisposition
	newSuppressUntil := suppressUntil
	if oldDisposition == finding.DispositionSuppressed && (suppressUntil == nil || !suppressUntil.After(eventAt)) {
		newDisposition = finding.DispositionActive
		newSuppressUntil = nil
	}
	if matched != nil {
		newDisposition = finding.DispositionSuppressed
		newSuppressUntil = matched.ExpiresAt
	}
	if newLifecycle == finding.LifecycleNew && oldLifecycle == finding.LifecycleResolved {
		newDisposition = finding.DispositionActive
		newSuppressUntil = nil
	}

	flapping := false
	if eventType == "reopened" {
		var resolutions int
		if err := tx.QueryRow(ctx, `
			SELECT count(*) FROM finding_events
			WHERE finding_id = $1 AND event_type = 'resolved' AND occurred_at >= $2
		`, findingID, eventAt.Add(-24*time.Hour)).Scan(&resolutions); err != nil {
			return err
		}
		// The first resolution precedes the first reopen. Three prior
		// resolutions therefore means this is the third reopen; the fourth
		// reopen is the flapping threshold.
		if resolutions >= 4 {
			flappingUntil := eventAt.Add(24 * time.Hour)
			newDisposition = finding.DispositionSuppressed
			newSuppressUntil = &flappingUntil
			flapping = true
		}
	}

	if _, err := tx.Exec(ctx, `
		UPDATE findings
		SET lifecycle_status = $2, disposition = $3, last_seen = $4,
			resolved_at = $5, evidence = $6, dataset_id = $7,
			ack_note = $8, suppress_until = $9, severity = $10
		WHERE finding_id = $1
	`, findingID, newLifecycle, newDisposition, eventAt, resolvedAt, observation.Evidence, record.DatasetID, ackNote, newSuppressUntil, observation.Severity); err != nil {
		return fmt.Errorf("update finding %s: %w", findingID, err)
	}
	if oldSeverity != observation.Severity {
		if err := insertFindingEvent(ctx, tx, findingID, "severity_changed", string(newLifecycle), string(newLifecycle), eventAt, record.DatasetID, oldSeverity+" -> "+observation.Severity); err != nil {
			return err
		}
	}
	if eventType != "" {
		if err := insertFindingEvent(ctx, tx, findingID, eventType, string(oldLifecycle), string(newLifecycle), eventAt, record.DatasetID, ""); err != nil {
			return err
		}
	}
	if matched != nil && newDisposition == finding.DispositionSuppressed && oldDisposition != finding.DispositionSuppressed {
		if err := insertFindingEvent(ctx, tx, findingID, "suppressed", string(oldLifecycle), string(newLifecycle), eventAt, record.DatasetID, matched.Note); err != nil {
			return err
		}
	}
	if flapping {
		if err := insertFindingEvent(ctx, tx, findingID, "flapping", string(newLifecycle), string(newLifecycle), eventAt, record.DatasetID, "automatically suppressed after repeated reopenings"); err != nil {
			return err
		}
	}
	return nil
}

func insertFindingEvent(ctx context.Context, tx pgx.Tx, findingID, eventType, fromStatus, toStatus string, occurredAt time.Time, datasetID uuid.UUID, note string) error {
	if _, err := tx.Exec(ctx, `
		INSERT INTO finding_events (finding_id, event_type, from_status, to_status, occurred_at, dataset_id, note)
		VALUES ($1, NULLIF($2, ''), NULLIF($3, ''), NULLIF($4, ''), $5, $6, NULLIF($7, ''))
	`, findingID, eventType, fromStatus, toStatus, occurredAt, datasetID, note); err != nil {
		return fmt.Errorf("record finding event %s/%s: %w", findingID, eventType, err)
	}
	return nil
}

func (p *Postgres) resolveCovered(ctx context.Context, tx pgx.Tx, coverage finding.Coverage, observed map[string]struct{}, datasetID uuid.UUID, eventAt time.Time) error {
	rows, err := tx.Query(ctx, `
		SELECT finding_id, lifecycle_status
		FROM findings
		WHERE host_id = $1 AND check_name = $2
		  AND lifecycle_status IN ('new', 'ongoing')
		FOR UPDATE
	`, coverage.HostID, coverage.Check)
	if err != nil {
		return err
	}
	var candidates []struct {
		id     string
		status string
	}
	for rows.Next() {
		var findingID, lifecycleValue string
		if err := rows.Scan(&findingID, &lifecycleValue); err != nil {
			rows.Close()
			return err
		}
		candidates = append(candidates, struct {
			id     string
			status string
		}{id: findingID, status: lifecycleValue})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, candidate := range candidates {
		findingID, lifecycleValue := candidate.id, candidate.status
		if _, ok := observed[findingID]; ok {
			continue
		}
		if _, err := tx.Exec(ctx, `
			UPDATE findings SET lifecycle_status = 'resolved', resolved_at = $2
			WHERE finding_id = $1
		`, findingID, eventAt); err != nil {
			return fmt.Errorf("resolve finding %s: %w", findingID, err)
		}
		if err := insertFindingEvent(ctx, tx, findingID, "resolved", lifecycleValue, string(finding.LifecycleResolved), eventAt, datasetID, ""); err != nil {
			return err
		}
	}
	return nil
}

func matchingSuppression(items []finding.Suppression, hostName, checkName, subject string) *finding.Suppression {
	for i := range items {
		item := &items[i]
		if globMatch(item.HostPattern, hostName) && globMatch(item.CheckPattern, checkName) && globMatch(item.SubjectPattern, subject) {
			return item
		}
	}
	return nil
}

// globMatch intentionally treats '*' as matching '/' too. Finding subjects
// include filesystem mounts such as /var, so path.Match's slash boundary would
// make the default '*' suppression fail to match common disk findings.
func globMatch(pattern, value string) bool {
	p, v := []rune(pattern), []rune(value)
	pi, vi, star, match := 0, 0, -1, 0
	for vi < len(v) {
		if pi < len(p) && (p[pi] == '?' || p[pi] == v[vi]) {
			pi++
			vi++
			continue
		}
		if pi < len(p) && p[pi] == '*' {
			star = pi
			match = vi
			pi++
			continue
		}
		if star >= 0 {
			pi = star + 1
			match++
			vi = match
			continue
		}
		return false
	}
	for pi < len(p) && p[pi] == '*' {
		pi++
	}
	return pi == len(p)
}

// ContainerRestartCounts implements rules.StateRepository.
func (p *Postgres) ContainerRestartCounts(ctx context.Context, hostIDs []uuid.UUID) (map[uuid.UUID]map[string]int, error) {
	result := make(map[uuid.UUID]map[string]int)
	if len(hostIDs) == 0 {
		return result, nil
	}
	rows, err := p.pool.Query(ctx, `
		SELECT host_id, subject, restart_count
		FROM finding_rule_state
		WHERE check_name = $1 AND host_id = ANY($2::uuid[])
	`, finding.CheckContainerState, hostIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var hostID uuid.UUID
		var subject string
		var count int
		if err := rows.Scan(&hostID, &subject, &count); err != nil {
			return nil, err
		}
		if result[hostID] == nil {
			result[hostID] = make(map[string]int)
		}
		result[hostID][subject] = count
	}
	return result, rows.Err()
}

func (p *Postgres) ListFindings(ctx context.Context, query finding.Query, now time.Time) ([]finding.Finding, error) {
	statuses := map[string]bool{}
	if query.Status != "" {
		for _, status := range strings.Split(query.Status, ",") {
			status = strings.TrimSpace(status)
			if !validFindingStatus(status) {
				return nil, fmt.Errorf("%w: unknown finding status %q", finding.ErrInvalidInput, status)
			}
			statuses[status] = true
		}
	}
	rows, err := p.pool.Query(ctx, `
		SELECT f.finding_id, f.host_id, h.name, f.check_name, f.subject, f.severity,
		       f.lifecycle_status, f.disposition, f.first_seen,
		       CASE WHEN f.check_name = 'disk_pressure' THEN COALESCE((
		           SELECT e.occurred_at FROM finding_events e
		           WHERE e.finding_id = f.finding_id AND e.event_type = 'reopened'
		           ORDER BY e.occurred_at DESC LIMIT 1
		       ), f.first_seen) ELSE f.first_seen END,
		       CASE WHEN f.check_name = 'disk_pressure' THEN COALESCE((
		           SELECT e.id FROM finding_events e
		           WHERE e.finding_id = f.finding_id AND e.event_type IN ('new', 'reopened', 'severity_changed')
		           ORDER BY e.id DESC LIMIT 1
		       ), 0) ELSE 0 END, f.last_seen,
		       f.resolved_at, f.evidence, f.dataset_id, f.ack_note, f.suppress_until
		FROM findings f
		JOIN hosts h ON h.id = f.host_id
		WHERE ($1 = '' OR h.name = $1)
		  AND ($2 = '' OR f.check_name = $2)
		  AND ($3 = '' OR f.severity = $3)
	`, query.Host, query.Check, query.Severity)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]finding.Finding, 0)
	for rows.Next() {
		var item finding.Finding
		var lifecycleValue, dispositionValue string
		var evidence []byte
		var ackNoteValue pgtype.Text
		if err := rows.Scan(
			&item.FindingID, &item.HostID, &item.HostName, &item.Check, &item.Subject, &item.Severity,
			&lifecycleValue, &dispositionValue, &item.FirstSeen, &item.EpisodeStartedAt, &item.AlertStateEventID, &item.LastSeen,
			&item.ResolvedAt, &evidence, &item.DatasetID, &ackNoteValue, &item.SuppressUntil,
		); err != nil {
			return nil, err
		}
		item.LifecycleStatus = finding.LifecycleStatus(lifecycleValue)
		item.Disposition = finding.Disposition(dispositionValue)
		item.Evidence = append([]byte(nil), evidence...)
		if ackNoteValue.Valid {
			item.AckNote = ackNoteValue.String
		}
		if len(statuses) > 0 && !statuses[item.EffectiveStatus(now)] {
			continue
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.Slice(items, func(i, j int) bool { return finding.Less(items[i], items[j]) })
	return items, nil
}

func validFindingStatus(value string) bool {
	switch value {
	case string(finding.LifecycleNew), string(finding.LifecycleOngoing), string(finding.LifecycleResolved),
		string(finding.DispositionAcked), string(finding.DispositionSuppressed):
		return true
	default:
		return false
	}
}

func (p *Postgres) Ack(ctx context.Context, findingID, note string, at time.Time) error {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var lifecycleValue string
	if err := tx.QueryRow(ctx, `SELECT lifecycle_status FROM findings WHERE finding_id = $1 FOR UPDATE`, findingID).Scan(&lifecycleValue); errors.Is(err, pgx.ErrNoRows) {
		return finding.ErrNotFound
	} else if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE findings SET disposition = 'acked', ack_note = $2, suppress_until = NULL WHERE finding_id = $1`, findingID, note); err != nil {
		return err
	}
	if err := insertFindingEvent(ctx, tx, findingID, "acked", lifecycleValue, lifecycleValue, at.UTC(), uuid.Nil, note); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (p *Postgres) Suppress(ctx context.Context, findingID string, until *time.Time, note string, at time.Time) error {
	if until != nil && !until.After(at) {
		return fmt.Errorf("%w: suppression must expire in the future", finding.ErrInvalidInput)
	}
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var lifecycleValue string
	if err := tx.QueryRow(ctx, `SELECT lifecycle_status FROM findings WHERE finding_id = $1 FOR UPDATE`, findingID).Scan(&lifecycleValue); errors.Is(err, pgx.ErrNoRows) {
		return finding.ErrNotFound
	} else if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE findings SET disposition = 'suppressed', suppress_until = $2 WHERE finding_id = $1`, findingID, until); err != nil {
		return err
	}
	if err := insertFindingEvent(ctx, tx, findingID, "suppressed", lifecycleValue, lifecycleValue, at.UTC(), uuid.Nil, note); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (p *Postgres) ListSuppressions(ctx context.Context) ([]finding.Suppression, error) {
	rows, err := p.pool.Query(ctx, `
		SELECT id, host_pattern, check_pattern, subject_pattern, expires_at, note, created_at
		FROM suppressions ORDER BY created_at ASC, id ASC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]finding.Suppression, 0)
	for rows.Next() {
		var item finding.Suppression
		if err := rows.Scan(&item.ID, &item.HostPattern, &item.CheckPattern, &item.SubjectPattern, &item.ExpiresAt, &item.Note, &item.CreatedAt); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func (p *Postgres) CreateSuppression(ctx context.Context, input finding.SuppressionInput, at time.Time) (finding.Suppression, error) {
	if strings.TrimSpace(input.Note) == "" {
		return finding.Suppression{}, fmt.Errorf("%w: suppression note must not be empty", finding.ErrInvalidInput)
	}
	if input.ExpiresAt != nil && !input.ExpiresAt.After(at) {
		return finding.Suppression{}, fmt.Errorf("%w: suppression must expire in the future", finding.ErrInvalidInput)
	}
	item := finding.Suppression{
		ID: uuid.New(), HostPattern: normalizePattern(input.HostPattern),
		CheckPattern: normalizePattern(input.CheckPattern), SubjectPattern: normalizePattern(input.SubjectPattern),
		ExpiresAt: input.ExpiresAt, Note: strings.TrimSpace(input.Note), CreatedAt: at.UTC(),
	}
	if _, err := p.pool.Exec(ctx, `
		INSERT INTO suppressions (id, host_pattern, check_pattern, subject_pattern, expires_at, note, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
	`, item.ID, item.HostPattern, item.CheckPattern, item.SubjectPattern, item.ExpiresAt, item.Note, item.CreatedAt); err != nil {
		return finding.Suppression{}, err
	}
	return item, nil
}

func normalizePattern(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return "*"
	}
	return value
}

func (p *Postgres) DeleteSuppression(ctx context.Context, id uuid.UUID) error {
	result, err := p.pool.Exec(ctx, `DELETE FROM suppressions WHERE id = $1`, id)
	if err != nil {
		return err
	}
	if result.RowsAffected() == 0 {
		return finding.ErrNotFound
	}
	return nil
}

var _ finding.Repository = (*Postgres)(nil)
