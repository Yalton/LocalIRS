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
//
// The writes are set-based (homelab-p7p): a slow sweep carries ~20k
// observations, and the original path's three or four round trips per
// observation made its ingest take ~20-26s. The batch is now read with a
// handful of queries (host names, the existing rows locked FOR UPDATE, recent
// resolution counts for flapping), the lifecycle decisions are made in Go
// exactly as before, and the results are written with one multi-row INSERT,
// one multi-row UPDATE and one multi-row finding_events INSERT, in the same
// event order the per-observation path produced. findings_sequential_test.go
// keeps that original path and compares the two.
func (p *Postgres) applyBatch(ctx context.Context, tx pgx.Tx, record sweep.Record) error {
	if p.applyBatchOverride != nil {
		return p.applyBatchOverride(ctx, tx, record)
	}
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
	// Maintenance windows join the manual suppressions for this one matching
	// pass: a host_unreachable inside a declared window takes the same
	// suppressed disposition, with the window's note as the event note.
	suppressions = append(suppressions, p.windowSuppressions(eventAt)...)
	observations, observed := uniqueObservations(record.Evaluation.Observations)
	if err := applyObservations(ctx, tx, record.RunID, observations, suppressions, eventAt); err != nil {
		return err
	}

	coverage := uniqueCoverage(record.Evaluation.Coverage)
	sort.Slice(coverage, func(i, j int) bool {
		if coverage[i].HostID != coverage[j].HostID {
			return string(coverage[i].HostID[:]) < string(coverage[j].HostID[:])
		}
		return coverage[i].Check < coverage[j].Check
	})
	if err := resolveCovered(ctx, tx, coverage, observed, record.RunID, eventAt); err != nil {
		return err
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

type keyedObservation struct {
	id string
	finding.Observation
}

// uniqueObservations keeps the first of each finding ID, in batch order.
// validateBatch has already established that a duplicate is an exact
// duplicate, so applying it twice would only create a misleading second event.
func uniqueObservations(items []finding.Observation) ([]keyedObservation, map[string]struct{}) {
	observed := make(map[string]struct{}, len(items))
	result := make([]keyedObservation, 0, len(items))
	for _, observation := range items {
		findingID := finding.IDFor(observation.HostID, observation.Check, observation.Subject)
		if _, ok := observed[findingID]; ok {
			continue
		}
		observed[findingID] = struct{}{}
		result = append(result, keyedObservation{id: findingID, Observation: observation})
	}
	return result, observed
}

type storedFinding struct {
	lifecycle     string
	disposition   string
	resolvedAt    *time.Time
	ackNote       pgtype.Text
	suppressUntil *time.Time
	severity      string
}

// findingEventRows accumulates finding_events rows for one multi-row INSERT.
// Rows are inserted in the order they were added, so the BIGSERIAL ids follow
// the same order the per-observation path wrote them in.
type findingEventRows struct {
	findingIDs, eventTypes, fromStatuses, toStatuses, notes []string
}

func (e *findingEventRows) add(findingID, eventType, fromStatus, toStatus, note string) {
	e.findingIDs = append(e.findingIDs, findingID)
	e.eventTypes = append(e.eventTypes, eventType)
	e.fromStatuses = append(e.fromStatuses, fromStatus)
	e.toStatuses = append(e.toStatuses, toStatus)
	e.notes = append(e.notes, note)
}

func (e *findingEventRows) insert(ctx context.Context, tx pgx.Tx, occurredAt time.Time, runID uuid.UUID) error {
	if len(e.findingIDs) == 0 {
		return nil
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO finding_events (finding_id, event_type, from_status, to_status, occurred_at, run_id, note)
		SELECT e.finding_id, NULLIF(e.event_type, ''), NULLIF(e.from_status, ''), NULLIF(e.to_status, ''), $1, $2, NULLIF(e.note, '')
		FROM unnest($3::text[], $4::text[], $5::text[], $6::text[], $7::text[])
		     WITH ORDINALITY AS e(finding_id, event_type, from_status, to_status, note, ord)
		ORDER BY e.ord
	`, occurredAt, runID, e.findingIDs, e.eventTypes, e.fromStatuses, e.toStatuses, e.notes); err != nil {
		return fmt.Errorf("record %d finding events: %w", len(e.findingIDs), err)
	}
	return nil
}

func loadHostNames(ctx context.Context, tx pgx.Tx, observations []keyedObservation) (map[uuid.UUID]string, error) {
	seen := make(map[uuid.UUID]struct{})
	ids := make([]uuid.UUID, 0)
	for _, observation := range observations {
		if _, ok := seen[observation.HostID]; ok {
			continue
		}
		seen[observation.HostID] = struct{}{}
		ids = append(ids, observation.HostID)
	}
	rows, err := tx.Query(ctx, `SELECT id, name FROM hosts WHERE id = ANY($1::uuid[])`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	names := make(map[uuid.UUID]string, len(ids))
	for rows.Next() {
		var id uuid.UUID
		var name string
		if err := rows.Scan(&id, &name); err != nil {
			return nil, err
		}
		names[id] = name
	}
	return names, rows.Err()
}

// lockFindings reads and row-locks every existing finding in the batch. The
// lock order is by finding_id so two writers can never lock the same rows in
// opposite orders.
func lockFindings(ctx context.Context, tx pgx.Tx, ids []string) (map[string]storedFinding, error) {
	rows, err := tx.Query(ctx, `
		SELECT finding_id, lifecycle_status, disposition, resolved_at, ack_note, suppress_until, severity
		FROM findings
		WHERE finding_id = ANY($1::text[])
		ORDER BY finding_id
		FOR UPDATE
	`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make(map[string]storedFinding, len(ids))
	for rows.Next() {
		var id string
		var item storedFinding
		if err := rows.Scan(&id, &item.lifecycle, &item.disposition, &item.resolvedAt, &item.ackNote, &item.suppressUntil, &item.severity); err != nil {
			return nil, err
		}
		result[id] = item
	}
	return result, rows.Err()
}

// recentResolutionCounts counts each finding's 'resolved' events since a
// cutoff: the flapping input for a finding that is about to reopen.
func recentResolutionCounts(ctx context.Context, tx pgx.Tx, ids []string, since time.Time) (map[string]int, error) {
	result := make(map[string]int, len(ids))
	if len(ids) == 0 {
		return result, nil
	}
	rows, err := tx.Query(ctx, `
		SELECT finding_id, count(*) FROM finding_events
		WHERE finding_id = ANY($1::text[]) AND event_type = 'resolved' AND occurred_at >= $2
		GROUP BY finding_id
	`, ids, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var count int
		if err := rows.Scan(&id, &count); err != nil {
			return nil, err
		}
		result[id] = count
	}
	return result, rows.Err()
}

func timestamptz(value *time.Time) pgtype.Timestamptz {
	if value == nil {
		return pgtype.Timestamptz{}
	}
	return pgtype.Timestamptz{Time: *value, Valid: true}
}

// applyObservations applies every observed finding's lifecycle transition.
// The per-finding decisions are the same as the original per-observation
// path; only the reads and writes are batched.
func applyObservations(ctx context.Context, tx pgx.Tx, runID uuid.UUID, observations []keyedObservation, suppressions []finding.Suppression, eventAt time.Time) error {
	if len(observations) == 0 {
		return nil
	}
	hostNames, err := loadHostNames(ctx, tx, observations)
	if err != nil {
		return err
	}
	ids := make([]string, len(observations))
	for i, observation := range observations {
		ids[i] = observation.id
	}
	existing, err := lockFindings(ctx, tx, ids)
	if err != nil {
		return err
	}
	reopening := make([]string, 0)
	for id, item := range existing {
		if item.lifecycle == string(finding.LifecycleResolved) {
			reopening = append(reopening, id)
		}
	}
	resolutions, err := recentResolutionCounts(ctx, tx, reopening, eventAt.Add(-24*time.Hour))
	if err != nil {
		return err
	}

	var insert struct {
		ids, checks, subjects, severities, lifecycles, dispositions, evidence []string
		hostIDs                                                               []uuid.UUID
		suppressUntil                                                         []pgtype.Timestamptz
	}
	var update struct {
		ids, lifecycles, dispositions, evidence, severities []string
		resolvedAt, suppressUntil                           []pgtype.Timestamptz
		ackNotes                                            []pgtype.Text
	}
	var events findingEventRows

	for _, observation := range observations {
		findingID := observation.id
		hostName, known := hostNames[observation.HostID]
		if !known {
			return fmt.Errorf("finding %s references unknown host %s", findingID, observation.HostID)
		}
		matched := matchingSuppression(suppressions, hostName, observation.Check, observation.Subject)

		current, found := existing[findingID]
		if !found {
			lifecycle := finding.LifecycleNew
			disposition := finding.DispositionActive
			var matchedUntil *time.Time
			if matched != nil {
				disposition = finding.DispositionSuppressed
				matchedUntil = matched.ExpiresAt
			}
			insert.ids = append(insert.ids, findingID)
			insert.hostIDs = append(insert.hostIDs, observation.HostID)
			insert.checks = append(insert.checks, observation.Check)
			insert.subjects = append(insert.subjects, observation.Subject)
			insert.severities = append(insert.severities, observation.Severity)
			insert.lifecycles = append(insert.lifecycles, string(lifecycle))
			insert.dispositions = append(insert.dispositions, string(disposition))
			insert.evidence = append(insert.evidence, string(observation.Evidence))
			insert.suppressUntil = append(insert.suppressUntil, timestamptz(matchedUntil))
			events.add(findingID, "new", "", string(lifecycle), "")
			if matched != nil {
				events.add(findingID, "suppressed", "", string(lifecycle), matched.Note)
			}
			continue
		}

		resolvedAt := current.resolvedAt
		suppressUntil := current.suppressUntil
		ackNote := current.ackNote
		oldLifecycle := finding.LifecycleStatus(current.lifecycle)
		oldDisposition := finding.Disposition(current.disposition)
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
			ackNote = pgtype.Text{}
			suppressUntil = nil
		case finding.LifecycleOngoing:
			// A repeated observation remains ongoing; last_seen and evidence
			// still advance below without generating a noisy event per sweep.
		default:
			return fmt.Errorf("finding %s has unknown lifecycle status %q", findingID, current.lifecycle)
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
		// The first resolution precedes the first reopen. Three prior
		// resolutions therefore means this is the third reopen; the fourth
		// reopen is the flapping threshold.
		if eventType == "reopened" && resolutions[findingID] >= 4 && !neverFlapping(observation.Check) {
			flappingUntil := eventAt.Add(24 * time.Hour)
			newDisposition = finding.DispositionSuppressed
			newSuppressUntil = &flappingUntil
			flapping = true
		}

		update.ids = append(update.ids, findingID)
		update.lifecycles = append(update.lifecycles, string(newLifecycle))
		update.dispositions = append(update.dispositions, string(newDisposition))
		update.resolvedAt = append(update.resolvedAt, timestamptz(resolvedAt))
		update.evidence = append(update.evidence, string(observation.Evidence))
		update.ackNotes = append(update.ackNotes, ackNote)
		update.suppressUntil = append(update.suppressUntil, timestamptz(newSuppressUntil))
		update.severities = append(update.severities, observation.Severity)
		if current.severity != observation.Severity {
			events.add(findingID, "severity_changed", string(newLifecycle), string(newLifecycle), current.severity+" -> "+observation.Severity)
		}
		if eventType != "" {
			events.add(findingID, eventType, string(oldLifecycle), string(newLifecycle), "")
		}
		if matched != nil && newDisposition == finding.DispositionSuppressed && oldDisposition != finding.DispositionSuppressed {
			events.add(findingID, "suppressed", string(oldLifecycle), string(newLifecycle), matched.Note)
		}
		if flapping {
			events.add(findingID, "flapping", string(newLifecycle), string(newLifecycle), "automatically suppressed after repeated reopenings")
		}
	}

	if len(insert.ids) > 0 {
		if _, err := tx.Exec(ctx, `
			INSERT INTO findings (
				finding_id, host_id, check_name, subject, severity, lifecycle_status,
				disposition, first_seen, last_seen, evidence, run_id, suppress_until
			)
			SELECT n.finding_id, n.host_id, n.check_name, n.subject, n.severity, n.lifecycle_status,
			       n.disposition, $1, $1, n.evidence::jsonb, $2, n.suppress_until
			FROM unnest($3::text[], $4::uuid[], $5::text[], $6::text[], $7::text[], $8::text[], $9::text[], $10::text[], $11::timestamptz[])
			     AS n(finding_id, host_id, check_name, subject, severity, lifecycle_status, disposition, evidence, suppress_until)
		`, eventAt, runID, insert.ids, insert.hostIDs, insert.checks, insert.subjects, insert.severities,
			insert.lifecycles, insert.dispositions, insert.evidence, insert.suppressUntil); err != nil {
			return fmt.Errorf("insert %d findings: %w", len(insert.ids), err)
		}
	}
	if len(update.ids) > 0 {
		if _, err := tx.Exec(ctx, `
			UPDATE findings AS f
			SET lifecycle_status = u.lifecycle_status, disposition = u.disposition, last_seen = $1,
				resolved_at = u.resolved_at, evidence = u.evidence::jsonb, dataset_id = NULL, run_id = $2,
				ack_note = u.ack_note, suppress_until = u.suppress_until, severity = u.severity
			FROM unnest($3::text[], $4::text[], $5::text[], $6::timestamptz[], $7::text[], $8::text[], $9::timestamptz[], $10::text[])
			     AS u(finding_id, lifecycle_status, disposition, resolved_at, evidence, ack_note, suppress_until, severity)
			WHERE f.finding_id = u.finding_id
		`, eventAt, runID, update.ids, update.lifecycles, update.dispositions, update.resolvedAt,
			update.evidence, update.ackNotes, update.suppressUntil, update.severities); err != nil {
			return fmt.Errorf("update %d findings: %w", len(update.ids), err)
		}
	}
	return events.insert(ctx, tx, eventAt, runID)
}

func insertFindingEvent(ctx context.Context, tx pgx.Tx, findingID, eventType, fromStatus, toStatus string, occurredAt time.Time, runID uuid.UUID, note string) error {
	if _, err := tx.Exec(ctx, `
		INSERT INTO finding_events (finding_id, event_type, from_status, to_status, occurred_at, run_id, note)
		VALUES ($1, NULLIF($2, ''), NULLIF($3, ''), NULLIF($4, ''), $5, $6, NULLIF($7, ''))
	`, findingID, eventType, fromStatus, toStatus, occurredAt, runID, note); err != nil {
		return fmt.Errorf("record finding event %s/%s: %w", findingID, eventType, err)
	}
	return nil
}

// resolveCovered resolves every new or ongoing finding for a covered
// host/check that this batch did not observe and the coverage does not keep. Coverage arrives sorted by
// (host, check), and the resolved events are written in that order and then
// by finding_id.
func resolveCovered(ctx context.Context, tx pgx.Tx, coverage []finding.Coverage, observed map[string]struct{}, runID uuid.UUID, eventAt time.Time) error {
	if len(coverage) == 0 {
		return nil
	}
	hostIDs := make([]uuid.UUID, len(coverage))
	checks := make([]string, len(coverage))
	for i, item := range coverage {
		hostIDs[i], checks[i] = item.HostID, item.Check
	}
	rows, err := tx.Query(ctx, `
		SELECT c.ord, f.finding_id, f.subject, f.lifecycle_status
		FROM unnest($1::uuid[], $2::text[]) WITH ORDINALITY AS c(host_id, check_name, ord)
		JOIN findings f ON f.host_id = c.host_id AND f.check_name = c.check_name
		WHERE f.lifecycle_status IN ('new', 'ongoing')
		ORDER BY c.ord, f.finding_id
		FOR UPDATE OF f
	`, hostIDs, checks)
	if err != nil {
		return err
	}
	var resolved []string
	var events findingEventRows
	for rows.Next() {
		var ord int64
		var findingID, subject, lifecycleValue string
		if err := rows.Scan(&ord, &findingID, &subject, &lifecycleValue); err != nil {
			rows.Close()
			return err
		}
		if _, ok := observed[findingID]; ok {
			continue
		}
		if coverage[ord-1].Keeps(subject) {
			continue
		}
		resolved = append(resolved, findingID)
		events.add(findingID, "resolved", lifecycleValue, string(finding.LifecycleResolved), "")
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if len(resolved) == 0 {
		return nil
	}
	if _, err := tx.Exec(ctx, `
		UPDATE findings SET lifecycle_status = 'resolved', resolved_at = $2
		WHERE finding_id = ANY($1::text[])
	`, resolved, eventAt); err != nil {
		return fmt.Errorf("resolve %d findings: %w", len(resolved), err)
	}
	return events.insert(ctx, tx, eventAt, runID)
}

func matchingSuppression(items []finding.Suppression, hostName, checkName, subject string) *finding.Suppression {
	for i := range items {
		item := &items[i]
		if !globMatch(item.HostPattern, hostName) {
			continue
		}
		if globMatch(item.CheckPattern, checkName) && globMatch(item.SubjectPattern, subject) {
			return item
		}
		// A host that is expected to be away takes its services with it: a
		// planned restart is declared once, for the host.
		if checkName == finding.CheckServiceDown &&
			globMatch(item.CheckPattern, finding.CheckHostUnreachable) && globMatch(item.SubjectPattern, hostName) {
			return item
		}
	}
	return nil
}

// neverFlapping names the checks that repeated reopening must not silence for
// a day: a service or host that keeps dying is exactly what the owner wants
// to hear about, and the notifier already limits how often it speaks.
func neverFlapping(checkName string) bool {
	return checkName == finding.CheckServiceDown || checkName == finding.CheckHostUnreachable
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
		       f.resolved_at, f.evidence, COALESCE(f.dataset_id, f.run_id), f.ack_note, f.suppress_until
		FROM findings f
		JOIN hosts h ON h.id = f.host_id
		WHERE ($1 = '' OR h.name = $1)
		  AND (f.check_name = $2 OR ($2 = '' AND f.check_name <> ALL($4)))
		  AND ($3 = '' OR f.severity = $3)
	`, query.Host, query.Check, query.Severity, finding.ImageChecks)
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
