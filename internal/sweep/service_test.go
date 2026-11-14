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
)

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

// testService feeds one fixed document to the service, so a test reads as
// "ingest this payload" without building a Run each time.
type testService struct {
	*Service
	raw []byte
}

func (s testService) Ingest(ctx context.Context, runID uuid.UUID) (Record, error) {
	return s.Service.Ingest(ctx, Run{ID: runID, Raw: s.raw})
}

var fixedIngestAt = time.Date(2026, 8, 30, 9, 0, 0, 0, time.UTC)

func newTestService(raw string, hosts fakeHosts, repo *fakeSweeps) testService {
	return testService{
		Service: NewService(hosts, repo, func() time.Time { return fixedIngestAt }, uuid.New, nil),
		raw:     []byte(raw),
	}
}

func TestIngestRecordsEveryKnownHost(t *testing.T) {
	repo := &fakeSweeps{}
	service := newTestService(fastPayload, registry("serviceStore", "botbox"), repo)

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
	service := newTestService(fastPayload, registry("serviceStore", "botbox"), repo)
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
	service := newTestService(payload, registry("serviceStore"), repo)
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
	service := newTestService("{not json", registry("serviceStore"), repo)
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
	service := newTestService(fastPayload, registry("serviceStore"), repo)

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
	service := newTestService(fastPayload, hosts, repo)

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
	service := newTestService(fastPayload, hosts, repo)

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
	service := newTestService(fastPayload, hosts, repo)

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
	service := newTestService("{not json", registry("serviceStore"), repo)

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

func TestIngestSurfacesAPersistenceFailure(t *testing.T) {
	repo := &fakeSweeps{err: errors.New("database down")}
	service := newTestService(fastPayload, registry("serviceStore", "botbox"), repo)

	if _, err := service.Ingest(context.Background(), uuid.New()); err == nil {
		t.Fatalf("a failed write must surface, or the caller reports success for a sweep it did not store")
	}
}

// TestIngestRecordsTheRunIDAndWhenTheCommandFinished proves a record is tied
// to the local run that produced it and keeps the run's own finish time as
// CollectedAt, separate from the ingest clock.
func TestIngestRecordsTheRunIDAndWhenTheCommandFinished(t *testing.T) {
	repo := &fakeSweeps{}
	evaluator := &fakeEvaluator{}
	service := newTestService(fastPayload, registry("serviceStore", "botbox"), repo)
	service.evaluator = evaluator
	runID := uuid.New()
	finishedAt := fixedIngestAt.Add(-30 * time.Second)

	record, err := service.Service.Ingest(context.Background(), Run{ID: runID, CollectedAt: finishedAt, Raw: service.raw, ExpectSweep: "fast"})
	if err != nil {
		t.Fatalf("ingest: %v", err)
	}
	if record.RunID != runID || repo.records[0].RunID != runID {
		t.Fatalf("RunID = %v, want %v", record.RunID, runID)
	}
	if evaluator.input.RunID != runID {
		t.Fatalf("evaluator RunID = %v, want %v", evaluator.input.RunID, runID)
	}
	if record.CollectedAt == nil || !record.CollectedAt.Equal(finishedAt) {
		t.Fatalf("CollectedAt = %v, want %v", record.CollectedAt, finishedAt)
	}
	if !evaluator.input.CollectedAt.Equal(finishedAt) {
		t.Fatalf("evaluator CollectedAt = %v, want %v", evaluator.input.CollectedAt, finishedAt)
	}
	if !record.ReceivedAt.Equal(fixedIngestAt) {
		t.Fatalf("ReceivedAt = %v, want the ingest clock %v", record.ReceivedAt, fixedIngestAt)
	}
}

func TestIngestFallsBackToIngestTimeWhenTheRunHasNoFinishTime(t *testing.T) {
	repo := &fakeSweeps{}
	service := newTestService(fastPayload, registry("serviceStore", "botbox"), repo)

	record, err := service.Ingest(context.Background(), uuid.New())
	if err != nil {
		t.Fatalf("ingest: %v", err)
	}
	if record.CollectedAt == nil || !record.CollectedAt.Equal(record.ReceivedAt) {
		t.Fatalf("CollectedAt = %v, want it to fall back to ReceivedAt = %v", record.CollectedAt, record.ReceivedAt)
	}
}

// TestIngestRejectsADocumentForAnotherSweep covers a miswired command: the
// slow sweep's schedule must not refresh the fast sweep's findings.
func TestIngestRejectsADocumentForAnotherSweep(t *testing.T) {
	repo := &fakeSweeps{}
	evaluator := &fakeEvaluator{}
	service := newTestService(fastPayload, registry("serviceStore", "botbox"), repo)
	service.evaluator = evaluator

	record, err := service.Service.Ingest(context.Background(), Run{ID: uuid.New(), Raw: service.raw, ExpectSweep: "slow"})
	if !errors.Is(err, ErrInvalidPayload) {
		t.Fatalf("expected ErrInvalidPayload, got %v", err)
	}
	if record.Outcome != OutcomeInvalid || record.Sweep != "unknown" || !strings.Contains(record.Error, `"fast"`) {
		t.Fatalf("record = %#v, want an invalid sweep naming the document's sweep", record)
	}
	if evaluator.calls != 0 || len(repo.records) != 1 {
		t.Fatalf("evaluator calls = %d, records = %d; want 0 and 1", evaluator.calls, len(repo.records))
	}
}

func TestIngestRefusesANilRunID(t *testing.T) {
	repo := &fakeSweeps{}
	service := newTestService(fastPayload, registry("serviceStore", "botbox"), repo)

	if _, err := service.Ingest(context.Background(), uuid.Nil); err == nil {
		t.Fatalf("a run with no ID must be refused: nothing could cite it")
	}
	if len(repo.records) != 0 {
		t.Fatalf("nothing may be recorded for a run with no ID, got %d", len(repo.records))
	}
}
