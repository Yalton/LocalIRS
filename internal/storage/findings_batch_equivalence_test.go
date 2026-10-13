//go:build integration

package storage_test

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"localirs/internal/finding"
	"localirs/internal/host"
	"localirs/internal/storage"
	"localirs/internal/sweep"
)

// TestBatchedFindingWritesMatchTheSequentialPath drives the same randomized
// sequence of sweeps, acks, manual suppressions and suppression rules through
// the batched write path and through the original per-observation path
// (storage.NewSequentialPostgresForTest), each in its own schema, and requires
// the findings rows and each finding's event history to be identical.
func TestBatchedFindingWritesMatchTheSequentialPath(t *testing.T) {
	ctx, batchedPool := newTestPool(t)
	_, sequentialPool := newTestPool(t)
	batched := storage.NewPostgres(batchedPool)
	sequential := storage.NewSequentialPostgresForTest(sequentialPool)
	stores := []*storage.Postgres{batched, sequential}

	hosts := []host.Host{
		{ID: uuid.New(), Name: "alpha", Kind: "guest"},
		{ID: uuid.New(), Name: "bravo", Kind: "guest"},
		{ID: uuid.New(), Name: "charlie", Kind: "guest"},
	}
	for _, store := range stores {
		if _, err := store.Reconcile(ctx, hosts, time.Now().UTC()); err != nil {
			t.Fatalf("reconcile: %v", err)
		}
	}
	checks := []string{finding.CheckDiskPressure, finding.CheckImageCVE, finding.CheckSecurityUpdates}
	severities := []string{finding.SeverityCritical, finding.SeverityWarning, finding.SeverityInfo}
	const subjects = 12

	rng := rand.New(rand.NewSource(20261006))
	sourceID := uuid.New()
	base := time.Date(2026, 10, 6, 0, 0, 0, 0, time.UTC)
	// Suppression rules use disjoint subject patterns: rule IDs are random
	// per store, and loadActiveSuppressions picks the first match by ID.
	ruleSubjects := []string{"s00*", "s01", "s02"}
	var ruleIDs [][]uuid.UUID

	for round := 0; round < 60; round++ {
		at := base.Add(time.Duration(round) * 10 * time.Minute)
		var batch finding.Batch
		for _, h := range hosts {
			for _, check := range checks {
				if rng.Intn(5) > 0 {
					batch.Coverage = append(batch.Coverage, finding.Coverage{HostID: h.ID, Check: check})
				}
				for s := 0; s < subjects; s++ {
					if rng.Intn(2) == 0 {
						continue
					}
					observation := finding.Observation{
						HostID: h.ID, Check: check, Subject: fmt.Sprintf("s%02d", s),
						Severity: severities[rng.Intn(len(severities))],
						Evidence: json.RawMessage(fmt.Sprintf(`{"round":%d,"n":%d}`, round, rng.Intn(3))),
					}
					batch.Observations = append(batch.Observations, observation)
					if rng.Intn(10) == 0 {
						batch.Observations = append(batch.Observations, observation)
					}
				}
			}
		}
		rng.Shuffle(len(batch.Observations), func(i, j int) {
			batch.Observations[i], batch.Observations[j] = batch.Observations[j], batch.Observations[i]
		})
		datasetID := uuid.New()
		recordID := uuid.New()
		for _, store := range stores {
			collectedAt := at
			record := sweep.Record{
				ID: recordID, SourceID: sourceID, Sweep: "slow", DatasetID: datasetID,
				ReceivedAt: at, CollectedAt: &collectedAt, HostCount: len(hosts), Outcome: sweep.OutcomeOK,
				Evaluation: batch,
			}
			if err := store.Record(ctx, record); err != nil {
				t.Fatalf("round %d: record: %v", round, err)
			}
		}

		// Manual dispositions and suppression rules between sweeps.
		opAt := at.Add(time.Minute)
		target := batch.Observations[rng.Intn(len(batch.Observations))]
		targetID := finding.IDFor(target.HostID, target.Check, target.Subject)
		switch rng.Intn(6) {
		case 0:
			for _, store := range stores {
				if err := store.Ack(ctx, targetID, "looked at it", opAt); err != nil {
					t.Fatalf("round %d: ack: %v", round, err)
				}
			}
		case 1:
			until := opAt.Add(time.Duration(1+rng.Intn(4)) * 10 * time.Minute)
			for _, store := range stores {
				if err := store.Suppress(ctx, targetID, &until, "quiet for now", opAt); err != nil {
					t.Fatalf("round %d: suppress: %v", round, err)
				}
			}
		case 2:
			for _, store := range stores {
				if err := store.Suppress(ctx, targetID, nil, "quiet forever", opAt); err != nil {
					t.Fatalf("round %d: suppress forever: %v", round, err)
				}
			}
		case 3:
			if len(ruleIDs) < len(ruleSubjects) {
				subject := ruleSubjects[len(ruleIDs)]
				var expires *time.Time
				if rng.Intn(2) == 0 {
					value := opAt.Add(time.Duration(2+rng.Intn(6)) * 10 * time.Minute)
					expires = &value
				}
				// Drawn once so both stores get the same rule.
				checkPattern := checks[rng.Intn(len(checks))]
				ids := make([]uuid.UUID, 0, len(stores))
				for _, store := range stores {
					item, err := store.CreateSuppression(ctx, finding.SuppressionInput{
						HostPattern: "*", CheckPattern: checkPattern, SubjectPattern: subject,
						ExpiresAt: expires, Note: "rule " + subject,
					}, opAt)
					if err != nil {
						t.Fatalf("round %d: create suppression: %v", round, err)
					}
					ids = append(ids, item.ID)
				}
				ruleIDs = append(ruleIDs, ids)
			}
		case 4:
			if len(ruleIDs) > 0 && rng.Intn(2) == 0 {
				ids := ruleIDs[len(ruleIDs)-1]
				for i, store := range stores {
					if err := store.DeleteSuppression(ctx, ids[i]); err != nil {
						t.Fatalf("round %d: delete suppression: %v", round, err)
					}
				}
				ruleIDs = ruleIDs[:len(ruleIDs)-1]
				ruleSubjects = append(ruleSubjects[1:], ruleSubjects[0])
			}
		}
	}

	want := snapshotFindingState(t, ctx, sequentialPool)
	got := snapshotFindingState(t, ctx, batchedPool)
	if len(want.findings) == 0 || len(want.events) == 0 {
		t.Fatalf("scenario produced no state: %d findings, %d events", len(want.findings), len(want.events))
	}
	for _, eventType := range []string{"new", "ongoing", "resolved", "reopened", "suppressed", "flapping", "acked"} {
		if want.eventTypes[eventType] == 0 {
			t.Errorf("scenario never produced a %q event; widen it", eventType)
		}
	}
	if !reflect.DeepEqual(got.findings, want.findings) {
		for i := range want.findings {
			if i >= len(got.findings) || got.findings[i] != want.findings[i] {
				t.Fatalf("findings differ at row %d:\n batched:    %v\n sequential: %s", i, valueAt(got.findings, i), want.findings[i])
			}
		}
		t.Fatalf("batched path has %d findings, sequential %d", len(got.findings), len(want.findings))
	}
	if !reflect.DeepEqual(got.events, want.events) {
		for i := range want.events {
			if i >= len(got.events) || got.events[i] != want.events[i] {
				t.Fatalf("finding events differ at row %d:\n batched:    %v\n sequential: %s", i, valueAt(got.events, i), want.events[i])
			}
		}
		t.Fatalf("batched path has %d events, sequential %d", len(got.events), len(want.events))
	}
	t.Logf("compared %d findings and %d events (%v)", len(want.findings), len(want.events), want.eventTypes)
}

type findingState struct {
	findings   []string
	events     []string
	eventTypes map[string]int
}

func snapshotFindingState(t *testing.T, ctx context.Context, pool *pgxpool.Pool) findingState {
	t.Helper()
	state := findingState{eventTypes: map[string]int{}}
	rows, err := pool.Query(ctx, `SELECT row_to_json(f)::text FROM findings f ORDER BY finding_id`)
	if err != nil {
		t.Fatalf("read findings: %v", err)
	}
	for rows.Next() {
		var row string
		if err := rows.Scan(&row); err != nil {
			t.Fatalf("scan finding: %v", err)
		}
		state.findings = append(state.findings, row)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatalf("read findings: %v", err)
	}
	// Each finding's history in insertion order. The global interleaving of
	// different findings' 'resolved' events within one covered host/check was
	// never defined (the sequential path read candidates without ORDER BY).
	rows, err = pool.Query(ctx, `
		SELECT event_type, json_build_array(finding_id, event_type, from_status, to_status, occurred_at, dataset_id, note)::text
		FROM finding_events ORDER BY finding_id, id
	`)
	if err != nil {
		t.Fatalf("read finding events: %v", err)
	}
	for rows.Next() {
		var eventType, row string
		if err := rows.Scan(&eventType, &row); err != nil {
			t.Fatalf("scan finding event: %v", err)
		}
		state.events = append(state.events, row)
		state.eventTypes[eventType]++
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatalf("read finding events: %v", err)
	}
	return state
}

func valueAt(items []string, i int) string {
	if i < len(items) {
		return items[i]
	}
	return "<missing>"
}
