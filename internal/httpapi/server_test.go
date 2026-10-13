package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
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

// blockingDeliverer holds each Deliver call until release is closed, and
// reports the context error it saw once released. It is what a slow sweep
// looks like to the handler.
type blockingDeliverer struct {
	mu      sync.Mutex
	calls   int
	entered chan struct{}
	release chan struct{}
	ctxErr  chan error
}

func newBlockingDeliverer() *blockingDeliverer {
	return &blockingDeliverer{entered: make(chan struct{}, 8), release: make(chan struct{}), ctxErr: make(chan error, 8)}
}

func (b *blockingDeliverer) Deliver(ctx context.Context, _ uuid.UUID) (sweep.Record, error) {
	b.mu.Lock()
	b.calls++
	b.mu.Unlock()
	b.entered <- struct{}{}
	<-b.release
	b.ctxErr <- ctx.Err()
	return sweep.Record{Sweep: "slow", Outcome: sweep.OutcomeOK}, ctx.Err()
}

func (b *blockingDeliverer) callCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.calls
}

func TestWebhookIngestSurvivesACancelledRequestContext(t *testing.T) {
	deliverer := newBlockingDeliverer()
	h := NewHandler(Dependencies{Deliverer: deliverer, AckAfter: 20 * time.Millisecond, IngestTimeout: time.Minute})

	ctx, cancel := context.WithCancel(context.Background())
	body := `{"event":"dataset.discovered","dataset_id":"` + uuid.New().String() + `","status":"complete"}`
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, webhookRequest(body).WithContext(ctx))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want %d for an ingest still running", rec.Code, http.StatusAccepted)
	}

	<-deliverer.entered
	// Paimon's client timing out is the request context ending.
	cancel()
	close(deliverer.release)
	select {
	case err := <-deliverer.ctxErr:
		if err != nil {
			t.Fatalf("ingest context error = %v, want nil after the request was cancelled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ingest never completed")
	}
}

func TestWebhookDuplicateDuringBackgroundIngestDoesNotStartASecondIngest(t *testing.T) {
	deliverer := newBlockingDeliverer()
	h := NewHandler(Dependencies{Deliverer: deliverer, AckAfter: 20 * time.Millisecond, IngestTimeout: time.Minute})
	body := `{"event":"dataset.discovered","dataset_id":"` + uuid.New().String() + `","status":"complete"}`

	first := httptest.NewRecorder()
	h.ServeHTTP(first, webhookRequest(body))
	<-deliverer.entered
	for i := 0; i < 3; i++ {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, webhookRequest(body))
		if rec.Code != http.StatusAccepted {
			t.Fatalf("duplicate %d status = %d, want %d", i, rec.Code, http.StatusAccepted)
		}
	}
	if got := deliverer.callCount(); got != 1 {
		t.Fatalf("Deliver calls = %d, want 1 while the first ingest is running", got)
	}

	close(deliverer.release)
	<-deliverer.ctxErr
	// Once the first ingest is done, a later redelivery reaches the
	// Deliverer again, whose processing marker makes it a no-op.
	deadline := time.Now().Add(5 * time.Second)
	for {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, webhookRequest(body))
		if deliverer.callCount() == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("redelivery after completion never reached the Deliverer")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestWebhookReportsAFastIngestFailureSoPaimonRetries(t *testing.T) {
	deliverer := &fakeDeliverer{err: context.DeadlineExceeded}
	h := NewHandler(Dependencies{Deliverer: deliverer})
	body := `{"event":"dataset.discovered","dataset_id":"` + uuid.New().String() + `","status":"complete"}`
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, webhookRequest(body))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusInternalServerError)
	}
}

type fakeSourceRuns struct {
	run   SourceRun
	ok    bool
	err   error
	calls int
}

func (f *fakeSourceRuns) LastSourceRun(_ context.Context, _ string) (SourceRun, bool, error) {
	f.calls++
	return f.run, f.ok, f.err
}

func TestHealthzCountsAnUnchangedPaimonRunAsFresh(t *testing.T) {
	fixed := time.Date(2026, 10, 6, 18, 0, 0, 0, time.UTC)
	interval := 5 * time.Minute
	receivedAt := fixed.Add(-11 * time.Minute) // past the 2x deadline
	cases := []struct {
		name      string
		runs      *fakeSourceRuns
		wantStale bool
		wantRunAt *time.Time
	}{
		{name: "unchanged run inside the window", runs: &fakeSourceRuns{ok: true, run: SourceRun{At: fixed.Add(-time.Minute), Status: "unchanged"}}, wantStale: false, wantRunAt: ptrTime(fixed.Add(-time.Minute))},
		{name: "unchanged run itself stale", runs: &fakeSourceRuns{ok: true, run: SourceRun{At: fixed.Add(-11 * time.Minute).Add(time.Second), Status: "unchanged"}}, wantStale: true},
		{name: "failed run", runs: &fakeSourceRuns{ok: true, run: SourceRun{At: fixed.Add(-time.Minute), Status: "failed"}}, wantStale: true},
		{name: "ok run whose dataset was not ingested", runs: &fakeSourceRuns{ok: true, run: SourceRun{At: fixed.Add(-time.Minute), Status: "ok"}}, wantStale: true},
		{name: "unchanged run older than the last dataset", runs: &fakeSourceRuns{ok: true, run: SourceRun{At: receivedAt.Add(-time.Minute), Status: "unchanged"}}, wantStale: true},
		{name: "no run", runs: &fakeSourceRuns{}, wantStale: true},
		{name: "paimon error", runs: &fakeSourceRuns{err: errors.New("paimon down")}, wantStale: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := &fakeSweepRepo{lastReceived: map[string]time.Time{"fast": receivedAt}}
			h := newTestHandler(t, &fakeFetcher{}, fakeHostRepo{}, repo, Dependencies{
				SweepIntervals: map[string]time.Duration{"fast": interval},
				StaleFactor:    2,
				SourceRuns:     tc.runs,
				Now:            func() time.Time { return fixed },
			})
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
			response := decodeHealth(t, rec)
			if response.Sweeps[0].Stale != tc.wantStale {
				t.Fatalf("stale = %v, want %v", response.Sweeps[0].Stale, tc.wantStale)
			}
			wantStatus := "ok"
			if tc.wantStale {
				wantStatus = "degraded"
			}
			if response.Status != wantStatus {
				t.Fatalf("status = %q, want %q", response.Status, wantStatus)
			}
			got := response.Sweeps[0].LastUnchangedRunAt
			if (got == nil) != (tc.wantRunAt == nil) || (got != nil && !got.Equal(*tc.wantRunAt)) {
				t.Fatalf("last_unchanged_run_at = %v, want %v", got, tc.wantRunAt)
			}
		})
	}
}

func TestHealthzDoesNotAskPaimonWhileTheLastDatasetIsFresh(t *testing.T) {
	fixed := time.Date(2026, 10, 6, 18, 0, 0, 0, time.UTC)
	runs := &fakeSourceRuns{}
	repo := &fakeSweepRepo{lastReceived: map[string]time.Time{"fast": fixed.Add(-time.Minute)}}
	h := newTestHandler(t, &fakeFetcher{}, fakeHostRepo{}, repo, Dependencies{
		SweepIntervals: map[string]time.Duration{"fast": 5 * time.Minute, "slow": 24 * time.Hour},
		StaleFactor:    2,
		SourceRuns:     runs,
		Now:            func() time.Time { return fixed },
	})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	// "slow" never ran: stale, and never-run is not rescued by Paimon either.
	if runs.calls != 0 {
		t.Fatalf("Paimon asked %d times, want 0", runs.calls)
	}
	if response := decodeHealth(t, rec); response.Status != "degraded" {
		t.Fatalf("status = %q, want degraded (slow never ran)", response.Status)
	}
}

func ptrTime(t time.Time) *time.Time { return &t }
