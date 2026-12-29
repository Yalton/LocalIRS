//go:build integration

package storage

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"localirs/internal/finding"
	"localirs/internal/sweep"
)

// NewSequentialPostgresForTest returns a store whose sweep ingest uses the
// original per-observation write path instead of the batched one, so tests
// can apply the same sweeps through both and compare the resulting rows.
func NewSequentialPostgresForTest(pool *pgxpool.Pool) *Postgres {
	p := &Postgres{pool: pool}
	p.applyBatchOverride = p.applyBatchSequential
	return p
}

// applyBatchSequential is the pre-homelab-p7p applyBatch, kept verbatim
// (apart from names) as the reference the batched path is compared against:
// one SELECT ... FOR UPDATE, one INSERT or UPDATE and one finding_events
// INSERT per observation, then one query per coverage item plus one UPDATE
// and one INSERT per resolved finding.
func (p *Postgres) applyBatchSequential(ctx context.Context, tx pgx.Tx, record sweep.Record) error {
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
	// The batched path appends maintenance-window suppressions the same way;
	// the two must agree or the equivalence comparison lies.
	suppressions = append(suppressions, p.windowSuppressions(eventAt)...)
	observed := make(map[string]struct{}, len(record.Evaluation.Observations))
	// Host names are looked up once per host rather than once per
	// observation: a slow sweep carries ~10k image_cve observations across a
	// dozen hosts, and the per-observation lookup was a third of the ingest's
	// database round trips.
	hostNames := make(map[uuid.UUID]string)
	for _, observation := range record.Evaluation.Observations {
		findingID := finding.IDFor(observation.HostID, observation.Check, observation.Subject)
		if _, ok := observed[findingID]; ok {
			// validateBatch has already established that a duplicate is an
			// exact duplicate, so applying it twice would only create a
			// misleading second event.
			continue
		}
		observed[findingID] = struct{}{}
		if err := p.applyObservationSequential(ctx, tx, record, observation, findingID, suppressions, hostNames, eventAt); err != nil {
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
		if err := p.resolveCoveredSequential(ctx, tx, item, observed, record.RunID, eventAt); err != nil {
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
	return replaceContainerInventories(ctx, tx, record.Evaluation.Inventories, record.RunID, eventAt)
}

func (p *Postgres) applyObservationSequential(ctx context.Context, tx pgx.Tx, record sweep.Record, observation finding.Observation, findingID string, suppressions []finding.Suppression, hostNames map[uuid.UUID]string, eventAt time.Time) error {
	hostName, known := hostNames[observation.HostID]
	if !known {
		if err := tx.QueryRow(ctx, `SELECT name FROM hosts WHERE id = $1`, observation.HostID).Scan(&hostName); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("finding %s references unknown host %s", findingID, observation.HostID)
			}
			return err
		}
		hostNames[observation.HostID] = hostName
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
				disposition, first_seen, last_seen, evidence, run_id, suppress_until
			)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $8, $9, $10, $11)
		`, findingID, observation.HostID, observation.Check, observation.Subject, observation.Severity,
			lifecycle, disposition, eventAt, observation.Evidence, record.RunID, matchedUntil); err != nil {
			return fmt.Errorf("insert finding %s: %w", findingID, err)
		}
		if err := insertFindingEvent(ctx, tx, findingID, "new", "", string(lifecycle), eventAt, record.RunID, ""); err != nil {
			return err
		}
		if matched != nil {
			if err := insertFindingEvent(ctx, tx, findingID, "suppressed", "", string(lifecycle), eventAt, record.RunID, matched.Note); err != nil {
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
	if matched == nil && newLifecycle == finding.LifecycleNew && oldLifecycle == finding.LifecycleResolved {
		newDisposition = finding.DispositionActive
		newSuppressUntil = nil
	}

	flapping := false
	if eventType == "reopened" && !neverFlapping(observation.Check) {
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
			resolved_at = $5, evidence = $6, dataset_id = NULL, run_id = $7,
			ack_note = $8, suppress_until = $9, severity = $10
		WHERE finding_id = $1
	`, findingID, newLifecycle, newDisposition, eventAt, resolvedAt, observation.Evidence, record.RunID, ackNote, newSuppressUntil, observation.Severity); err != nil {
		return fmt.Errorf("update finding %s: %w", findingID, err)
	}
	if oldSeverity != observation.Severity {
		if err := insertFindingEvent(ctx, tx, findingID, "severity_changed", string(newLifecycle), string(newLifecycle), eventAt, record.RunID, oldSeverity+" -> "+observation.Severity); err != nil {
			return err
		}
	}
	if eventType != "" {
		if err := insertFindingEvent(ctx, tx, findingID, eventType, string(oldLifecycle), string(newLifecycle), eventAt, record.RunID, ""); err != nil {
			return err
		}
	}
	if matched != nil && newDisposition == finding.DispositionSuppressed && oldDisposition != finding.DispositionSuppressed {
		if err := insertFindingEvent(ctx, tx, findingID, "suppressed", string(oldLifecycle), string(newLifecycle), eventAt, record.RunID, matched.Note); err != nil {
			return err
		}
	}
	if flapping {
		if err := insertFindingEvent(ctx, tx, findingID, "flapping", string(newLifecycle), string(newLifecycle), eventAt, record.RunID, "automatically suppressed after repeated reopenings"); err != nil {
			return err
		}
	}
	return nil
}

func (p *Postgres) resolveCoveredSequential(ctx context.Context, tx pgx.Tx, coverage finding.Coverage, observed map[string]struct{}, datasetID uuid.UUID, eventAt time.Time) error {
	rows, err := tx.Query(ctx, `
		SELECT finding_id, subject, lifecycle_status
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
		var findingID, subject, lifecycleValue string
		if err := rows.Scan(&findingID, &subject, &lifecycleValue); err != nil {
			rows.Close()
			return err
		}
		if coverage.Keeps(subject) {
			continue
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
