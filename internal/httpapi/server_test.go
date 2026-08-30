package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"localirs/internal/host"
	"localirs/internal/paimon"
	"localirs/internal/sweep"
)

// fakeFetcher stands in for the Paimon client. It ignores the dataset id
// entirely and returns the same bytes every call, which is enough to drive
// the webhook handler: what matters to these tests is whether Ingest was
// called at all, not which dataset it was called with. DatasetMetadata
// answers with a zero value and no error by default -- these tests care
// about the webhook and healthz routing, not sweep.Service's collected_at
// fallback, which is internal/sweep's own test suite's job.
type fakeFetcher struct {
	raw   []byte
	err   error
	calls int
}

func (f *fakeFetcher) DatasetRaw(context.Context, uuid.UUID) ([]byte, error) {
	f.calls++
	return f.raw, f.err
}

func (f *fakeFetcher) DatasetMetadata(context.Context, uuid.UUID) (paimon.DatasetMetadata, error) {
	return paimon.DatasetMetadata{}, nil
}

type fakeHostRepo struct {
	byName map[string]host.Host
}

func (f fakeHostRepo) Reconcile(context.Context, []host.Host, time.Time) (host.ReconcileResult, error) {
	return host.ReconcileResult{}, nil
}

func (f fakeHostRepo) List(context.Context) ([]host.Host, error) {
	items := make([]host.Host, 0, len(f.byName))
	for _, item := range f.byName {
		items = append(items, item)
	}
	return items, nil
}

func (f fakeHostRepo) ByName(_ context.Context, name string) (host.Host, error) {
	item, ok := f.byName[name]
	if !ok {
		return host.Host{}, host.ErrNotFound
	}
	return item, nil
}

// fakeSweepRepo is sweep.Repository. lastReceived holds a fixed answer per
// sweep name for the healthz tests; records accumulates what the webhook
// path actually persisted, which is what "one ingest" / "zero ingests"
// assertions check.
type fakeSweepRepo struct {
	records      []sweep.Record
	err          error
	lastReceived map[string]time.Time
}

type fakeDeliverer struct {
	calls  []uuid.UUID
	record sweep.Record
	err    error
}

func (f *fakeDeliverer) Deliver(_ context.Context, datasetID uuid.UUID) (sweep.Record, error) {
	f.calls = append(f.calls, datasetID)
	return f.record, f.err
}

func (f *fakeSweepRepo) Record(_ context.Context, record sweep.Record) error {
	if f.err != nil {
		return f.err
	}
	f.records = append(f.records, record)
	return nil
}

func (f *fakeSweepRepo) LastReceivedAt(_ context.Context, name string) (time.Time, bool, error) {
	receivedAt, ok := f.lastReceived[name]
	if !ok {
		return time.Time{}, false, nil
	}
	return receivedAt, true, nil
}

const validSweepPayload = `{
  "schema": "localirs.sweep.v1",
  "sweep": "fast",
  "hosts": {
    "botbox": {"reachable": true, "checks": {}}
  }
}`

func newTestHandler(t *testing.T, fetcher *fakeFetcher, hosts fakeHostRepo, repo *fakeSweepRepo, deps Dependencies) http.Handler {
	t.Helper()
	svc := sweep.NewService(fetcher, hosts, repo, deps.Now, uuid.New, nil)
	deps.Sweeps = svc
	return NewHandler(deps)
}

func webhookRequest(body string) *http.Request {
	return httptest.NewRequest(http.MethodPost, "/webhooks/paimon", strings.NewReader(body))
}

func TestWebhookIngestsACompleteDelivery(t *testing.T) {
	fetcher := &fakeFetcher{raw: []byte(validSweepPayload)}
	repo := &fakeSweepRepo{}
	hosts := fakeHostRepo{byName: map[string]host.Host{"botbox": {ID: uuid.New(), Name: "botbox"}}}
	h := newTestHandler(t, fetcher, hosts, repo, Dependencies{})

	body := `{"event":"dataset.discovered","dataset_id":"` + uuid.New().String() + `","status":"complete"}`
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, webhookRequest(body))

	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusNoContent)
	}
	if len(repo.records) != 1 {
		t.Fatalf("expected exactly one ingested sweep, got %d", len(repo.records))
	}
}

func TestWebhookUsesTheConfiguredDeliverer(t *testing.T) {
	fetcher := &fakeFetcher{raw: []byte(validSweepPayload)}
	repo := &fakeSweepRepo{}
	hosts := fakeHostRepo{byName: map[string]host.Host{"botbox": {ID: uuid.New(), Name: "botbox"}}}
	deliverer := &fakeDeliverer{record: sweep.Record{Sweep: "fast", Outcome: sweep.OutcomeOK}}
	h := newTestHandler(t, fetcher, hosts, repo, Dependencies{Deliverer: deliverer})
	datasetID := uuid.New()

	body := `{"event":"dataset.discovered","dataset_id":"` + datasetID.String() + `","status":"complete"}`
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, webhookRequest(body))

	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusNoContent)
	}
	if len(deliverer.calls) != 1 || deliverer.calls[0] != datasetID {
		t.Fatalf("deliverer calls = %v, want [%v]", deliverer.calls, datasetID)
	}
	if fetcher.calls != 0 || len(repo.records) != 0 {
		t.Fatalf("configured deliverer must replace direct ingestion: fetches=%d records=%d", fetcher.calls, len(repo.records))
	}
}

func TestWebhookIngestsAFailedDeliveryToo(t *testing.T) {
	fetcher := &fakeFetcher{raw: []byte(validSweepPayload)}
	repo := &fakeSweepRepo{}
	hosts := fakeHostRepo{byName: map[string]host.Host{"botbox": {ID: uuid.New(), Name: "botbox"}}}
	h := newTestHandler(t, fetcher, hosts, repo, Dependencies{})

	// LocalIRS parses the raw bytes itself and never reads Paimon's discovery
	// status, so a "failed" delivery must be ingested exactly like a
	// "complete" one -- the sweep document itself is still readable.
	body := `{"event":"dataset.discovered","dataset_id":"` + uuid.New().String() + `","status":"failed"}`
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, webhookRequest(body))

	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusNoContent)
	}
	if len(repo.records) != 1 {
		t.Fatalf("expected exactly one ingested sweep, got %d", len(repo.records))
	}
}

func TestWebhookAcknowledgesAnUnknownEventWithoutIngesting(t *testing.T) {
	fetcher := &fakeFetcher{raw: []byte(validSweepPayload)}
	repo := &fakeSweepRepo{}
	hosts := fakeHostRepo{byName: map[string]host.Host{"botbox": {ID: uuid.New(), Name: "botbox"}}}
	h := newTestHandler(t, fetcher, hosts, repo, Dependencies{})

	body := `{"event":"dataset.superseded","dataset_id":"` + uuid.New().String() + `","status":"complete"}`
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, webhookRequest(body))

	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusAccepted)
	}
	if len(repo.records) != 0 {
		t.Fatalf("an unrecognized event must not ingest, got %d records", len(repo.records))
	}
	if fetcher.calls != 0 {
		t.Fatalf("an unrecognized event must not even fetch the dataset, got %d calls", fetcher.calls)
	}
}

func TestWebhookRejectsAMalformedBody(t *testing.T) {
	fetcher := &fakeFetcher{raw: []byte(validSweepPayload)}
	repo := &fakeSweepRepo{}
	hosts := fakeHostRepo{}
	h := newTestHandler(t, fetcher, hosts, repo, Dependencies{})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, webhookRequest("{not json"))

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusBadRequest)
	}
	if len(repo.records) != 0 {
		t.Fatalf("a malformed body must not ingest, got %d records", len(repo.records))
	}
}

func TestWebhookRejectsAMalformedDatasetID(t *testing.T) {
	fetcher := &fakeFetcher{raw: []byte(validSweepPayload)}
	repo := &fakeSweepRepo{}
	hosts := fakeHostRepo{}
	h := newTestHandler(t, fetcher, hosts, repo, Dependencies{})

	body := `{"event":"dataset.discovered","dataset_id":"not-a-uuid","status":"complete"}`
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, webhookRequest(body))

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusBadRequest)
	}
	if fetcher.calls != 0 {
		t.Fatalf("a malformed dataset id must not reach the fetcher, got %d calls", fetcher.calls)
	}
}

func TestWebhookRejectsAWrongSecret(t *testing.T) {
	fetcher := &fakeFetcher{raw: []byte(validSweepPayload)}
	repo := &fakeSweepRepo{}
	hosts := fakeHostRepo{}
	h := newTestHandler(t, fetcher, hosts, repo, Dependencies{WebhookSecret: "correct-secret"})

	body := `{"event":"dataset.discovered","dataset_id":"` + uuid.New().String() + `","status":"complete"}`
	req := webhookRequest(body)
	req.Header.Set("Authorization", "Bearer wrong-secret")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusUnauthorized)
	}
	if fetcher.calls != 0 {
		t.Fatalf("a rejected caller must never reach ingestion, got %d calls", fetcher.calls)
	}
}

func TestWebhookAcceptsAnyCallerWhenNoSecretIsConfigured(t *testing.T) {
	fetcher := &fakeFetcher{raw: []byte(validSweepPayload)}
	repo := &fakeSweepRepo{}
	hosts := fakeHostRepo{byName: map[string]host.Host{"botbox": {ID: uuid.New(), Name: "botbox"}}}
	// WebhookSecret left empty: unauthenticated delivery is the supported
	// mode on a trusted network, and config validation already forced this
	// choice deliberately.
	h := newTestHandler(t, fetcher, hosts, repo, Dependencies{WebhookSecret: ""})

	body := `{"event":"dataset.discovered","dataset_id":"` + uuid.New().String() + `","status":"complete"}`
	req := webhookRequest(body)
	// Deliberately no Authorization header at all.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusNoContent)
	}
}

func decodeHealth(t *testing.T, rec *httptest.ResponseRecorder) healthResponse {
	t.Helper()
	var response healthResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode health response: %v (body=%s)", err, rec.Body.String())
	}
	return response
}

func TestHealthzReportsANeverRunSweepAsStale(t *testing.T) {
	fixed := time.Date(2026, 8, 30, 9, 0, 0, 0, time.UTC)
	repo := &fakeSweepRepo{lastReceived: map[string]time.Time{}}
	h := newTestHandler(t, &fakeFetcher{}, fakeHostRepo{}, repo, Dependencies{
		SweepIntervals: map[string]time.Duration{"slow": time.Hour},
		StaleFactor:    2,
		Now:            func() time.Time { return fixed },
	})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
	}
	response := decodeHealth(t, rec)
	if response.Status != "degraded" {
		t.Fatalf("status = %q, want degraded", response.Status)
	}
	if len(response.Sweeps) != 1 || response.Sweeps[0].Sweep != "slow" {
		t.Fatalf("unexpected sweeps: %#v", response.Sweeps)
	}
	if !response.Sweeps[0].Stale {
		t.Fatalf("a sweep that has never run must report stale=true")
	}
	if response.Sweeps[0].LastReceivedAt != nil {
		t.Fatalf("a sweep that has never run must report last_received_at=null, got %v", response.Sweeps[0].LastReceivedAt)
	}
}

func TestHealthzReportsARecentSweepAsFresh(t *testing.T) {
	fixed := time.Date(2026, 8, 30, 9, 0, 0, 0, time.UTC)
	interval := time.Minute
	staleFactor := 2
	// Received one interval ago: the stale deadline is receivedAt + 2*interval,
	// which is one interval in the future of "now" -- inside the boundary, so
	// this must read as fresh rather than depending on wall-clock timing.
	receivedAt := fixed.Add(-interval)
	repo := &fakeSweepRepo{lastReceived: map[string]time.Time{"fast": receivedAt}}
	h := newTestHandler(t, &fakeFetcher{}, fakeHostRepo{}, repo, Dependencies{
		SweepIntervals: map[string]time.Duration{"fast": interval},
		StaleFactor:    staleFactor,
		Now:            func() time.Time { return fixed },
	})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
	}
	response := decodeHealth(t, rec)
	if response.Status != "ok" {
		t.Fatalf("status = %q, want ok", response.Status)
	}
	if len(response.Sweeps) != 1 || response.Sweeps[0].Sweep != "fast" {
		t.Fatalf("unexpected sweeps: %#v", response.Sweeps)
	}
	if response.Sweeps[0].Stale {
		t.Fatalf("a sweep received well inside its interval must not be stale")
	}
	if response.Sweeps[0].LastReceivedAt == nil || !response.Sweeps[0].LastReceivedAt.Equal(receivedAt) {
		t.Fatalf("last_received_at = %v, want %v", response.Sweeps[0].LastReceivedAt, receivedAt)
	}
}

func TestHealthzNeedsNoBearerToken(t *testing.T) {
	fixed := time.Date(2026, 8, 30, 9, 0, 0, 0, time.UTC)
	repo := &fakeSweepRepo{lastReceived: map[string]time.Time{"fast": fixed}}
	h := newTestHandler(t, &fakeFetcher{}, fakeHostRepo{}, repo, Dependencies{
		SweepIntervals: map[string]time.Duration{"fast": time.Minute},
		StaleFactor:    2,
		Now:            func() time.Time { return fixed },
		// WebhookSecret is irrelevant here: /healthz has no auth gate at all,
		// unlike /webhooks/paimon.
	})

	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	// Deliberately no Authorization header.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d -- healthz must not require a bearer token", rec.Code, http.StatusOK)
	}
}
