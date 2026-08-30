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
