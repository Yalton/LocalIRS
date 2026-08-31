package sweep

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"localirs/internal/finding"
	"localirs/internal/host"
	"localirs/internal/paimon"
)

type fakeFetcher struct {
	raw      []byte
	err      error
	metadata paimon.DatasetMetadata
	metaErr  error
}

func (f fakeFetcher) DatasetRaw(context.Context, uuid.UUID) ([]byte, error) {
	return f.raw, f.err
}

func (f fakeFetcher) DatasetMetadata(context.Context, uuid.UUID) (paimon.DatasetMetadata, error) {
	return f.metadata, f.metaErr
}

type fakeHosts struct {
	byName map[string]host.Host
}

func (f fakeHosts) Reconcile(context.Context, []host.Host, time.Time) (host.ReconcileResult, error) {
	return host.ReconcileResult{}, nil
}

// List returns every host the fake registry holds, enabled or not, mirroring
// storage.Postgres.List. Ingest is the only caller that relies on this
// returning the real set rather than nil -- it is how it notices an enabled
// registry host absent from a sweep.
func (f fakeHosts) List(context.Context) ([]host.Host, error) {
	items := make([]host.Host, 0, len(f.byName))
	for _, item := range f.byName {
		items = append(items, item)
	}
	return items, nil
}

func (f fakeHosts) ByName(_ context.Context, name string) (host.Host, error) {
	item, ok := f.byName[name]
	if !ok {
		return host.Host{}, host.ErrNotFound
	}
	return item, nil
}

type fakeSweeps struct {
	records []Record
	err     error
}

type fakeEvaluator struct {
	calls int
	input finding.Input
	batch finding.Batch
	err   error
}

func (f *fakeEvaluator) Evaluate(_ context.Context, input finding.Input) (finding.Batch, error) {
	f.calls++
	f.input = input
	return f.batch, f.err
}

func (f *fakeSweeps) Record(_ context.Context, record Record) error {
	if f.err != nil {
		return f.err
	}
	f.records = append(f.records, record)
	return nil
}

func (f *fakeSweeps) LastReceivedAt(context.Context, string) (time.Time, bool, error) {
	return time.Time{}, false, nil
}

// registry builds a fake registry where every named host is enabled. Use
// registryWithDisabled directly when a test needs a disabled host too.
func registry(names ...string) fakeHosts {
	byName := make(map[string]host.Host, len(names))
	for _, name := range names {
		byName[name] = host.Host{ID: uuid.New(), Name: name, Kind: "guest", Enabled: true}
	}
	return fakeHosts{byName: byName}
}

const fastPayload = `{
  "schema": "localirs.sweep.v1",
  "sweep": "fast",
  "hosts": {
    "serviceStore": {"reachable": true, "checks": {"systemd_failed": {"status": "ok"}}},
    "botbox": {"reachable": false, "checks": {}}
  }
}`

func newTestServiceWithFetcher(fetcher fakeFetcher, hosts fakeHosts, repo *fakeSweeps) *Service {
	fixed := time.Date(2026, 8, 30, 9, 0, 0, 0, time.UTC)
	return NewService(fetcher, hosts, repo, func() time.Time { return fixed }, uuid.New, nil)
}

func newTestService(raw string, fetchErr error, hosts fakeHosts, repo *fakeSweeps) *Service {
	return newTestServiceWithFetcher(fakeFetcher{raw: []byte(raw), err: fetchErr}, hosts, repo)
}

func TestIngestRecordsEveryKnownHost(t *testing.T) {
	repo := &fakeSweeps{}
	service := newTestService(fastPayload, nil, registry("serviceStore", "botbox"), repo)

	record, err := service.Ingest(context.Background(), uuid.New())
	if err != nil {
		t.Fatalf("ingest: %v", err)
	}
	if record.Outcome != OutcomeOK {
		t.Fatalf("outcome = %q, want %q (error=%q)", record.Outcome, OutcomeOK, record.Error)
	}
	if record.HostCount != 2 || len(record.Hosts) != 2 {
		t.Fatalf("expected 2 hosts, got count=%d records=%d", record.HostCount, len(record.Hosts))
	}
	if len(repo.records) != 1 {
		t.Fatalf("expected exactly one persisted sweep, got %d", len(repo.records))
	}
	for _, item := range record.Hosts {
		if item.ChecksSHA256 == "" {
			t.Fatalf("every host record needs a fingerprint: %#v", item)
		}
		if item.Name == "botbox" && item.Reachable {
			t.Fatalf("botbox reported unreachable and must be recorded as such")
		}
	}
}

func TestIngestCarriesAnEvaluationBatchIntoPersistence(t *testing.T) {
	repo := &fakeSweeps{}
	evaluator := &fakeEvaluator{batch: finding.Batch{Coverage: []finding.Coverage{{HostID: uuid.New(), Check: finding.CheckDiskPressure}}}}
	service := newTestService(fastPayload, nil, registry("serviceStore", "botbox"), repo)
	service.evaluator = evaluator

	if _, err := service.Ingest(context.Background(), uuid.New()); err != nil {
		t.Fatalf("ingest: %v", err)
	}
	if evaluator.calls != 1 {
		t.Fatalf("evaluator calls = %d, want 1", evaluator.calls)
	}
	if len(repo.records) != 1 || len(repo.records[0].Evaluation.Coverage) != 1 {
		t.Fatalf("persisted record did not carry the evaluation batch: %#v", repo.records)
	}
}

func TestIngestPassesSweepNameToEvaluator(t *testing.T) {
	repo := &fakeSweeps{}
	evaluator := &fakeEvaluator{}
	payload := `{
  "schema": "localirs.sweep.v1",
  "sweep": "slow",
  "hosts": {
    "serviceStore": {"reachable": true, "checks": {"systemd_failed": {"status": "ok"}}}
  }
}`
	service := newTestService(payload, nil, registry("serviceStore"), repo)
	service.evaluator = evaluator

	if _, err := service.Ingest(context.Background(), uuid.New()); err != nil {
		t.Fatalf("ingest: %v", err)
	}
	if evaluator.calls != 1 {
		t.Fatalf("evaluator calls = %d, want 1", evaluator.calls)
	}
	if evaluator.input.Sweep != "slow" {
		t.Fatalf("evaluator input sweep = %q, want %q", evaluator.input.Sweep, "slow")
	}
}

func TestIngestDoesNotEvaluateAnInvalidPayload(t *testing.T) {
	repo := &fakeSweeps{}
	evaluator := &fakeEvaluator{}
	service := newTestService("{not json", nil, registry("serviceStore"), repo)
	service.evaluator = evaluator

	if _, err := service.Ingest(context.Background(), uuid.New()); !errors.Is(err, ErrInvalidPayload) {
		t.Fatalf("expected invalid payload, got %v", err)
	}
	if evaluator.calls != 0 {
		t.Fatalf("invalid payload must not invoke evaluator, got %d calls", evaluator.calls)
	}
	if len(repo.records) != 1 || len(repo.records[0].Evaluation.Observations) != 0 || len(repo.records[0].Evaluation.Coverage) != 0 {
		t.Fatalf("invalid record must not carry an evaluation batch: %#v", repo.records)
	}
}

func TestIngestReportsInventoryDriftWithoutDiscardingTheSweep(t *testing.T) {
	repo := &fakeSweeps{}
	// serviceStore is known; botbox is in the payload but not the registry.
	service := newTestService(fastPayload, nil, registry("serviceStore"), repo)

	record, err := service.Ingest(context.Background(), uuid.New())
	if err != nil {
		t.Fatalf("ingest: %v", err)
	}
	if record.Outcome != OutcomePartial {
		t.Fatalf("outcome = %q, want %q", record.Outcome, OutcomePartial)
	}
	if !strings.Contains(record.Error, "botbox") {
		t.Fatalf("the unknown host must be named in the error: %q", record.Error)
	}
	if !strings.Contains(record.Error, "hosts not in the registry") {
		t.Fatalf("the error must distinguish an unknown payload host from a missing registry host: %q", record.Error)
	}
	if len(record.Hosts) != 1 || record.Hosts[0].Name != "serviceStore" {
		t.Fatalf("the known host's data must still be recorded: %#v", record.Hosts)
	}
}

// TestIngestReportsAnEnabledRegistryHostAbsentFromTheSweep is the other
// direction of drift Task 11's brief calls out: `ok` used to mean only
// "every payload host resolved", so a payload naming 12 of the registry's
// 20 enabled hosts recorded `ok` with the eight absentees unremarked. An
// enabled registry host the payload never mentions must make the outcome
// `partial` and must be named, even though every host the payload DOES name
// resolves cleanly.
func TestIngestReportsAnEnabledRegistryHostAbsentFromTheSweep(t *testing.T) {
	repo := &fakeSweeps{}
	// Both payload hosts are registered, but "ghostHost" is an enabled
	// registry host the payload never mentions.
	hosts := registry("serviceStore", "botbox", "ghostHost")
	service := newTestService(fastPayload, nil, hosts, repo)

	record, err := service.Ingest(context.Background(), uuid.New())
	if err != nil {
		t.Fatalf("ingest: %v", err)
	}
	if record.Outcome != OutcomePartial {
		t.Fatalf("outcome = %q, want %q", record.Outcome, OutcomePartial)
	}
	if !strings.Contains(record.Error, "ghostHost") {
		t.Fatalf("the absent registry host must be named in the error: %q", record.Error)
	}
	if !strings.Contains(record.Error, "registry hosts absent from the sweep") {
		t.Fatalf("the error must distinguish this direction of drift from an unknown payload host: %q", record.Error)
	}
	if len(record.Hosts) != 2 {
		t.Fatalf("both payload hosts must still be recorded: %#v", record.Hosts)
	}
}

// TestIngestReportsBothDirectionsOfDriftAtOnce proves the two clauses
// combine, clearly distinguished, when a sweep has both kinds of drift at
// once.
func TestIngestReportsBothDirectionsOfDriftAtOnce(t *testing.T) {
	repo := &fakeSweeps{}
	// serviceStore is known; botbox is unknown to the registry; ghostHost is
	// an enabled registry host the payload never mentions.
	hosts := registry("serviceStore", "ghostHost")
	service := newTestService(fastPayload, nil, hosts, repo)

	record, err := service.Ingest(context.Background(), uuid.New())
	if err != nil {
		t.Fatalf("ingest: %v", err)
	}
	if record.Outcome != OutcomePartial {
		t.Fatalf("outcome = %q, want %q", record.Outcome, OutcomePartial)
	}
	if !strings.Contains(record.Error, "botbox") || !strings.Contains(record.Error, "hosts not in the registry") {
		t.Fatalf("the unknown payload host must be named: %q", record.Error)
	}
	if !strings.Contains(record.Error, "ghostHost") || !strings.Contains(record.Error, "registry hosts absent from the sweep") {
		t.Fatalf("the absent registry host must be named: %q", record.Error)
	}
}

// TestIngestIgnoresADisabledRegistryHostAbsentFromTheSweep proves the
// registry-absence check only looks at enabled hosts: a disabled host is,
// by definition, not expected to report, so its absence is not drift.
func TestIngestIgnoresADisabledRegistryHostAbsentFromTheSweep(t *testing.T) {
	repo := &fakeSweeps{}
	hosts := registry("serviceStore", "botbox")
	hosts.byName["retiredHost"] = host.Host{ID: uuid.New(), Name: "retiredHost", Kind: "guest", Enabled: false}
	service := newTestService(fastPayload, nil, hosts, repo)

	record, err := service.Ingest(context.Background(), uuid.New())
	if err != nil {
		t.Fatalf("ingest: %v", err)
	}
	if record.Outcome != OutcomeOK {
		t.Fatalf("outcome = %q, want %q (error=%q) -- a disabled host's absence is not drift", record.Outcome, OutcomeOK, record.Error)
	}
}

func TestIngestRecordsAnUnparseablePayloadAsInvalid(t *testing.T) {
	repo := &fakeSweeps{}
	service := newTestService("{not json", nil, registry("serviceStore"), repo)

	record, err := service.Ingest(context.Background(), uuid.New())
	if !errors.Is(err, ErrInvalidPayload) {
		t.Fatalf("expected ErrInvalidPayload, got %v", err)
	}
	if record.Outcome != OutcomeInvalid {
		t.Fatalf("outcome = %q, want %q", record.Outcome, OutcomeInvalid)
	}
	if record.Error == "" {
		t.Fatalf("an invalid sweep must carry the parse error, or the failure is untraceable")
	}
	if len(record.Hosts) != 0 {
		t.Fatalf("nothing is known about any host, so no host rows: %#v", record.Hosts)
	}
	// The record is still persisted: a broken producer must leave a durable
	// trace rather than only a log line that scrolls away.
	if len(repo.records) != 1 {
		t.Fatalf("an invalid sweep must still be recorded, got %d rows", len(repo.records))
	}
}

func TestIngestRecordsNothingWhenTheFetchFails(t *testing.T) {
	repo := &fakeSweeps{}
	service := newTestService("", errors.New("paimon unreachable"), registry("serviceStore"), repo)

	if _, err := service.Ingest(context.Background(), uuid.New()); err == nil {
		t.Fatalf("expected the fetch error to surface")
	}
	// Nothing is known -- not even that the sweep was malformed -- so nothing
	// may be asserted about it in the database.
	if len(repo.records) != 0 {
		t.Fatalf("a failed fetch must record no sweep, got %d", len(repo.records))
	}
}

func TestIngestSurfacesAPersistenceFailure(t *testing.T) {
	repo := &fakeSweeps{err: errors.New("database down")}
	service := newTestService(fastPayload, nil, registry("serviceStore", "botbox"), repo)

	if _, err := service.Ingest(context.Background(), uuid.New()); err == nil {
		t.Fatalf("a failed write must surface, or the caller reports success for a sweep it did not store")
	}
}

// TestIngestUsesDatasetMetadataReceivedAtAsCollectedAt proves the success
// path: CollectedAt comes from Paimon's own DatasetMetadata, not from the
// ingest-time clock, so a redelivery long after the fleet was actually
// swept still reports the real collection time.
func TestIngestUsesDatasetMetadataReceivedAtAsCollectedAt(t *testing.T) {
	repo := &fakeSweeps{}
	collectedAt := time.Date(2026, 8, 30, 8, 30, 0, 0, time.UTC) // 30 minutes before the fixed ingest clock
	fetcher := fakeFetcher{
		raw:      []byte(fastPayload),
		metadata: paimon.DatasetMetadata{ReceivedAt: collectedAt},
	}
	service := newTestServiceWithFetcher(fetcher, registry("serviceStore", "botbox"), repo)

	record, err := service.Ingest(context.Background(), uuid.New())
	if err != nil {
		t.Fatalf("ingest: %v", err)
	}
	if record.CollectedAt == nil || !record.CollectedAt.Equal(collectedAt) {
		t.Fatalf("CollectedAt = %v, want %v", record.CollectedAt, collectedAt)
	}
	if record.CollectedAt.Equal(record.ReceivedAt) {
		t.Fatalf("CollectedAt must come from Paimon's metadata, not the ingest clock")
	}
}

// TestIngestFallsBackToIngestTimeWhenMetadataFetchFails proves the fallback
// path: a metadata fetch failure must not fail ingestion (the payload
// itself was fetched successfully and is real data), and CollectedAt must
// fall back to the ingest time rather than being left silently blank.
func TestIngestFallsBackToIngestTimeWhenMetadataFetchFails(t *testing.T) {
	repo := &fakeSweeps{}
	fetcher := fakeFetcher{
		raw:     []byte(fastPayload),
		metaErr: errors.New("paimon unreachable"),
	}
	service := newTestServiceWithFetcher(fetcher, registry("serviceStore", "botbox"), repo)

	record, err := service.Ingest(context.Background(), uuid.New())
	if err != nil {
		t.Fatalf("a metadata fetch failure must not fail ingestion: %v", err)
	}
	if record.Outcome != OutcomeOK {
		t.Fatalf("outcome = %q, want %q -- the payload itself is fine", record.Outcome, OutcomeOK)
	}
	if record.CollectedAt == nil {
		t.Fatalf("CollectedAt must fall back to the ingest time, not be left nil")
	}
	if !record.CollectedAt.Equal(record.ReceivedAt) {
		t.Fatalf("CollectedAt = %v, want it to fall back to ReceivedAt = %v", record.CollectedAt, record.ReceivedAt)
	}
	if len(repo.records) != 1 {
		t.Fatalf("the sweep must still be recorded, got %d rows", len(repo.records))
	}
}

func TestIngestUsesTheConfiguredSourceWhenMetadataFetchFails(t *testing.T) {
	repo := &fakeSweeps{}
	service := newTestServiceWithFetcher(fakeFetcher{
		raw:     []byte(fastPayload),
		metaErr: errors.New("paimon metadata temporarily unavailable"),
	}, registry("serviceStore", "botbox"), repo)
	sourceID := uuid.New()
	service.SetSourceID(sourceID)

	record, err := service.Ingest(context.Background(), uuid.New())
	if err != nil {
		t.Fatalf("ingest: %v", err)
	}
	if record.SourceID != sourceID {
		t.Fatalf("source ID = %v, want configured source %v", record.SourceID, sourceID)
	}
}

func TestIngestWithReceivedAtUsesTheListingTimestampWhenMetadataFetchFails(t *testing.T) {
	repo := &fakeSweeps{}
	fixedIngestAt := time.Date(2026, 8, 30, 12, 0, 0, 0, time.UTC)
	listedAt := fixedIngestAt.Add(-45 * time.Minute)
	service := NewService(fakeFetcher{
		raw:     []byte(fastPayload),
		metaErr: errors.New("metadata endpoint unavailable"),
	}, registry("serviceStore", "botbox"), repo, func() time.Time { return fixedIngestAt }, uuid.New, nil)
	service.SetSourceID(uuid.New())

	record, err := service.IngestWithReceivedAt(context.Background(), uuid.New(), listedAt)
	if err != nil {
		t.Fatalf("ingest: %v", err)
	}
	if record.CollectedAt == nil || !record.CollectedAt.Equal(listedAt) {
		t.Fatalf("CollectedAt = %v, want listing timestamp %v", record.CollectedAt, listedAt)
	}
}

func TestIngestWithSourceUsesTheSourceHintAndListingTimestampWhenMetadataFetchFails(t *testing.T) {
	repo := &fakeSweeps{}
	fixedIngestAt := time.Date(2026, 8, 30, 12, 0, 0, 0, time.UTC)
	listedAt := fixedIngestAt.Add(-45 * time.Minute)
	sourceHint := uuid.New()
	payload := `{
  "schema": "localirs.sweep.v1",
  "sweep": "slow",
  "hosts": {
    "serviceStore": {"reachable": true, "checks": {"systemd_failed": {"status": "ok"}}}
  }
}`
	service := NewService(fakeFetcher{
		raw:     []byte(payload),
		metaErr: errors.New("metadata endpoint unavailable"),
	}, registry("serviceStore"), repo, func() time.Time { return fixedIngestAt }, uuid.New, nil)

	record, err := service.IngestWithSource(context.Background(), uuid.New(), sourceHint, listedAt)
	if err != nil {
		t.Fatalf("ingest: %v", err)
	}
	if record.SourceID != sourceHint {
		t.Fatalf("SourceID = %v, want source hint %v", record.SourceID, sourceHint)
	}
	if record.CollectedAt == nil || !record.CollectedAt.Equal(listedAt) {
		t.Fatalf("CollectedAt = %v, want listing timestamp %v", record.CollectedAt, listedAt)
	}
}
