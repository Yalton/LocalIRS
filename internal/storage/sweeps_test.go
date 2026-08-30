//go:build integration

package storage_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"localirs/internal/host"
	"localirs/internal/storage"
	"localirs/internal/sweep"
)

func seedHost(t *testing.T, ctx context.Context, store *storage.Postgres, name string) host.Host {
	t.Helper()
	if _, err := store.Reconcile(ctx, []host.Host{{ID: uuid.New(), Name: name, Kind: "guest"}}, time.Now().UTC()); err != nil {
		t.Fatalf("seed host: %v", err)
	}
	item, err := store.ByName(ctx, name)
	if err != nil {
		t.Fatalf("read seeded host: %v", err)
	}
	return item
}

func TestRecordPersistsASweepAndItsHosts(t *testing.T) {
	ctx, pool := newTestPool(t)
	store := storage.NewPostgres(pool)
	seeded := seedHost(t, ctx, store, "serviceStore")

	record := sweep.Record{
		ID:         uuid.New(),
		Sweep:      "fast",
		DatasetID:  uuid.New(),
		ReceivedAt: time.Now().UTC().Truncate(time.Second),
		HostCount:  1,
		Outcome:    sweep.OutcomeOK,
		Hosts: []sweep.HostRecord{{
			HostID:       seeded.ID,
			Name:         seeded.Name,
			Reachable:    true,
			ChecksSHA256: "0000000000000000000000000000000000000000000000000000000000000000",
		}},
	}
	if err := store.Record(ctx, record); err != nil {
		t.Fatalf("record: %v", err)
	}

	var sweeps, hosts int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM sweeps`).Scan(&sweeps); err != nil {
		t.Fatalf("count sweeps: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM sweep_hosts`).Scan(&hosts); err != nil {
		t.Fatalf("count sweep_hosts: %v", err)
	}
	if sweeps != 1 || hosts != 1 {
		t.Fatalf("expected 1 sweep and 1 host row, got %d and %d", sweeps, hosts)
	}
}

func TestRecordingTheSameDatasetTwiceIsANoOp(t *testing.T) {
	ctx, pool := newTestPool(t)
	store := storage.NewPostgres(pool)
	seeded := seedHost(t, ctx, store, "serviceStore")

	datasetID := uuid.New()
	build := func() sweep.Record {
		return sweep.Record{
			ID:         uuid.New(), // a redelivery is a fresh Record with a new id
			Sweep:      "fast",
			DatasetID:  datasetID,
			ReceivedAt: time.Now().UTC(),
			HostCount:  1,
			Outcome:    sweep.OutcomeOK,
			Hosts: []sweep.HostRecord{{
				HostID:       seeded.ID,
				Name:         seeded.Name,
				Reachable:    true,
				ChecksSHA256: "1111111111111111111111111111111111111111111111111111111111111111",
			}},
		}
	}

	if err := store.Record(ctx, build()); err != nil {
		t.Fatalf("first record: %v", err)
	}
	if err := store.Record(ctx, build()); err != nil {
		t.Fatalf("redelivery must not error: %v", err)
	}

	var sweeps, hosts int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM sweeps`).Scan(&sweeps); err != nil {
		t.Fatalf("count sweeps: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM sweep_hosts`).Scan(&hosts); err != nil {
		t.Fatalf("count sweep_hosts: %v", err)
	}
	if sweeps != 1 || hosts != 1 {
		t.Fatalf("at-least-once delivery must yield exactly one sweep, got %d sweeps and %d host rows", sweeps, hosts)
	}
}

func TestRecordPersistsAndReadsTheDatasetProcessingCheckpoint(t *testing.T) {
	ctx, pool := newTestPool(t)
	store := storage.NewPostgres(pool)
	seeded := seedHost(t, ctx, store, "serviceStore")
	sourceID := uuid.New()
	datasetID := uuid.New()
	receivedAt := time.Date(2026, 8, 30, 8, 0, 0, 0, time.UTC)

	if err := store.Record(ctx, sweep.Record{
		ID:         uuid.New(),
		SourceID:   sourceID,
		Sweep:      "fast",
		DatasetID:  datasetID,
		ReceivedAt: receivedAt,
		CollectedAt: func() *time.Time {
			value := receivedAt
			return &value
		}(),
		HostCount: 1,
		Outcome:   sweep.OutcomeOK,
		Hosts: []sweep.HostRecord{{
			HostID:       seeded.ID,
			Name:         seeded.Name,
			Reachable:    true,
			ChecksSHA256: "5555555555555555555555555555555555555555555555555555555555555555",
		}},
	}); err != nil {
		t.Fatalf("record: %v", err)
	}

	processed, err := store.IsDatasetProcessed(ctx, datasetID)
	if err != nil {
		t.Fatalf("is processed: %v", err)
	}
	if !processed {
		t.Fatalf("recorded dataset must have a processing marker")
	}

	checkpoint, ok, err := store.LastProcessed(ctx, sourceID)
	if err != nil {
		t.Fatalf("last processed: %v", err)
	}
	if !ok {
		t.Fatalf("expected a processing checkpoint")
	}
	if checkpoint.SourceID != sourceID || checkpoint.DatasetID != datasetID || !checkpoint.ReceivedAt.Equal(receivedAt) {
		t.Fatalf("checkpoint = %#v, want source=%v dataset=%v at=%v", checkpoint, sourceID, datasetID, receivedAt)
	}
}

func TestLastReceivedAtDistinguishesNeverRunFromOld(t *testing.T) {
	ctx, pool := newTestPool(t)
	store := storage.NewPostgres(pool)

	if _, ever, err := store.LastReceivedAt(ctx, "slow"); err != nil || ever {
		t.Fatalf("a sweep that never ran must report ever=false, got ever=%v err=%v", ever, err)
	}

	seeded := seedHost(t, ctx, store, "serviceStore")
	at := time.Now().UTC().Truncate(time.Second)
	if err := store.Record(ctx, sweep.Record{
		ID: uuid.New(), Sweep: "fast", DatasetID: uuid.New(), ReceivedAt: at,
		HostCount: 1, Outcome: sweep.OutcomeOK,
		Hosts: []sweep.HostRecord{{HostID: seeded.ID, Name: seeded.Name, Reachable: true, ChecksSHA256: "2222222222222222222222222222222222222222222222222222222222222222"}},
	}); err != nil {
		t.Fatalf("record: %v", err)
	}

	got, ever, err := store.LastReceivedAt(ctx, "fast")
	if err != nil || !ever {
		t.Fatalf("expected a recorded sweep, got ever=%v err=%v", ever, err)
	}
	if !got.Equal(at) {
		t.Fatalf("last received = %v, want %v", got, at)
	}
}

// TestLastReceivedAtReportsCollectedAtOverReceivedAt proves /healthz's
// staleness is computed from collection time, not ingest time. Paimon
// retries a failed delivery with backoff, so after a restart or a brief
// database outage a dataset collected a long time ago can be stamped
// received_at = now() -- collected_at is what survives that, and this is
// the case where the two genuinely disagree: a sweep whose collected_at is
// old but whose received_at is recent must report the OLD time (and, via
// the interval math in internal/httpapi, be treated as stale).
func TestLastReceivedAtReportsCollectedAtOverReceivedAt(t *testing.T) {
	ctx, pool := newTestPool(t)
	store := storage.NewPostgres(pool)
	seeded := seedHost(t, ctx, store, "serviceStore")

	receivedAt := time.Now().UTC().Truncate(time.Second)
	collectedAt := receivedAt.Add(-30 * time.Minute)
	if err := store.Record(ctx, sweep.Record{
		ID: uuid.New(), Sweep: "fast", DatasetID: uuid.New(),
		ReceivedAt: receivedAt, CollectedAt: &collectedAt,
		HostCount: 1, Outcome: sweep.OutcomeOK,
		Hosts: []sweep.HostRecord{{HostID: seeded.ID, Name: seeded.Name, Reachable: true, ChecksSHA256: "3333333333333333333333333333333333333333333333333333333333333333"}},
	}); err != nil {
		t.Fatalf("record: %v", err)
	}

	got, ever, err := store.LastReceivedAt(ctx, "fast")
	if err != nil || !ever {
		t.Fatalf("expected a recorded sweep, got ever=%v err=%v", ever, err)
	}
	if !got.Equal(collectedAt) {
		t.Fatalf("last received = %v, want collected_at = %v (not received_at = %v)", got, collectedAt, receivedAt)
	}
}

// TestLastReceivedAtFallsBackToReceivedAtWhenCollectedAtIsNull covers a row
// with no collected_at at all -- a pre-migration-002 row, or one where the
// metadata fetch fell back at ingest time and left CollectedAt nil in the Go
// struct, which the INSERT stores as SQL NULL.
func TestLastReceivedAtFallsBackToReceivedAtWhenCollectedAtIsNull(t *testing.T) {
	ctx, pool := newTestPool(t)
	store := storage.NewPostgres(pool)
	seeded := seedHost(t, ctx, store, "serviceStore")

	receivedAt := time.Now().UTC().Truncate(time.Second)
	if err := store.Record(ctx, sweep.Record{
		ID: uuid.New(), Sweep: "fast", DatasetID: uuid.New(),
		ReceivedAt: receivedAt, CollectedAt: nil,
		HostCount: 1, Outcome: sweep.OutcomeOK,
		Hosts: []sweep.HostRecord{{HostID: seeded.ID, Name: seeded.Name, Reachable: true, ChecksSHA256: "4444444444444444444444444444444444444444444444444444444444444444"}},
	}); err != nil {
		t.Fatalf("record: %v", err)
	}

	got, ever, err := store.LastReceivedAt(ctx, "fast")
	if err != nil || !ever {
		t.Fatalf("expected a recorded sweep, got ever=%v err=%v", ever, err)
	}
	if !got.Equal(receivedAt) {
		t.Fatalf("last received = %v, want it to fall back to received_at = %v", got, receivedAt)
	}
}
