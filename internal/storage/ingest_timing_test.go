//go:build integration

package storage_test

import (
	"context"
	"encoding/json"
	"os"
	"reflect"
	"sort"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"localirs/internal/host"
	"localirs/internal/paimon"
	"localirs/internal/rules"
	"localirs/internal/storage"
	"localirs/internal/sweep"
)

type fileFetcher struct {
	raw        []byte
	sourceID   uuid.UUID
	receivedAt time.Time
}

func (f fileFetcher) DatasetRaw(context.Context, uuid.UUID) ([]byte, error) { return f.raw, nil }

func (f fileFetcher) DatasetMetadata(_ context.Context, id uuid.UUID) (paimon.DatasetMetadata, error) {
	return paimon.DatasetMetadata{ID: id, SourceID: f.sourceID, ReceivedAt: f.receivedAt}, nil
}

// TestIngestTimingOnARealPayload times the whole ingest of a real sweep
// payload (rules evaluation plus persistence) through the batched write path
// and through the original per-observation path, each in its own schema:
// once into an empty schema (every finding is new) and once more (every
// finding is an update, the steady state of the nightly slow sweep). The two
// schemas must end up with the same findings and events. It is a
// measurement, so it only runs when LOCALIRS_INGEST_TIMING_PAYLOAD names a
// payload file, e.g. a slow dataset downloaded from Paimon.
func TestIngestTimingOnARealPayload(t *testing.T) {
	path := os.Getenv("LOCALIRS_INGEST_TIMING_PAYLOAD")
	if path == "" {
		t.Skip("set LOCALIRS_INGEST_TIMING_PAYLOAD to a sweep payload file")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read payload: %v", err)
	}
	var payload struct {
		Hosts map[string]json.RawMessage `json:"hosts"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	names := make([]string, 0, len(payload.Hosts))
	for name := range payload.Hosts {
		names = append(names, name)
	}
	sort.Strings(names)
	hosts := make([]host.Host, 0, len(names))
	for _, name := range names {
		hosts = append(hosts, host.Host{ID: uuid.New(), Name: name, Kind: "guest"})
	}

	ctx, batchedPool := newTestPool(t)
	_, sequentialPool := newTestPool(t)
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	paths := []struct {
		label string
		pool  *pgxpool.Pool
		store *storage.Postgres
	}{
		{"batched", batchedPool, storage.NewPostgres(batchedPool)},
		{"sequential", sequentialPool, storage.NewSequentialPostgresForTest(sequentialPool)},
	}
	for _, path := range paths {
		if _, err := path.store.Reconcile(ctx, hosts, time.Now().UTC()); err != nil {
			t.Fatalf("reconcile hosts: %v", err)
		}
	}

	sourceID := uuid.New()
	base := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	for round, label := range []string{"empty schema (all inserts)", "second ingest (all updates)"} {
		at := base.Add(time.Duration(round) * time.Minute)
		datasetID := uuid.New()
		for _, path := range paths {
			fetcher := fileFetcher{raw: raw, sourceID: sourceID, receivedAt: at}
			service := sweep.NewService(fetcher, path.store, path.store, func() time.Time { return at }, nil, nil).WithEvaluator(rules.NewService(path.store))
			start := time.Now()
			record, err := service.Ingest(ctx, datasetID)
			took := time.Since(start)
			if err != nil {
				t.Fatalf("%s %s: ingest: %v", path.label, label, err)
			}
			t.Logf("%s, %s: outcome=%s hosts=%d observations=%d duration=%s", path.label, label, record.Outcome, record.HostCount, len(record.Evaluation.Observations), took.Round(time.Millisecond))
		}
	}
	got := snapshotFindingState(t, ctx, batchedPool)
	want := snapshotFindingState(t, ctx, sequentialPool)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("batched and sequential paths disagree: %d/%d findings, %d/%d events", len(got.findings), len(want.findings), len(got.events), len(want.events))
	}
	t.Logf("identical state: findings=%d finding_events=%d", len(got.findings), len(got.events))
}
