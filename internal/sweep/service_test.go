package sweep

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"localirs/internal/host"
)

type fakeFetcher struct {
	raw []byte
	err error
}

func (f fakeFetcher) DatasetRaw(context.Context, uuid.UUID) ([]byte, error) {
	return f.raw, f.err
}

type fakeHosts struct {
	byName map[string]host.Host
}

func (f fakeHosts) Reconcile(context.Context, []host.Host, time.Time) (host.ReconcileResult, error) {
	return host.ReconcileResult{}, nil
}

func (f fakeHosts) List(context.Context) ([]host.Host, error) { return nil, nil }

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

func newTestService(raw string, fetchErr error, hosts fakeHosts, repo *fakeSweeps) *Service {
	fixed := time.Date(2026, 8, 30, 9, 0, 0, 0, time.UTC)
	return NewService(
		fakeFetcher{raw: []byte(raw), err: fetchErr},
		hosts,
		repo,
		func() time.Time { return fixed },
		uuid.New,
	)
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
	if len(record.Hosts) != 1 || record.Hosts[0].Name != "serviceStore" {
		t.Fatalf("the known host's data must still be recorded: %#v", record.Hosts)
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
