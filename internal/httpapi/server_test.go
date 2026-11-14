package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"localirs/internal/host"
	"localirs/internal/sweep"
)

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
// sweep name for the healthz tests.
type fakeSweepRepo struct {
	records      []sweep.Record
	err          error
	lastReceived map[string]time.Time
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

func newTestHandler(t *testing.T, hosts fakeHostRepo, repo *fakeSweepRepo, deps Dependencies) http.Handler {
	t.Helper()
	svc := sweep.NewService(hosts, repo, deps.Now, uuid.New, nil)
	deps.Sweeps = svc
	return NewHandler(deps)
}

// TestTheWebhookRouteIsGone pins the removal: LocalIRS runs its own sweeps,
// and nothing may be able to push a document at it over HTTP.
func TestTheWebhookRouteIsGone(t *testing.T) {
	h := newTestHandler(t, fakeHostRepo{}, &fakeSweepRepo{}, Dependencies{})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/webhooks/paimon", strings.NewReader(`{"event":"dataset.discovered","dataset_id":"`+uuid.NewString()+`"}`)))

	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusNotFound)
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
	h := newTestHandler(t, fakeHostRepo{}, repo, Dependencies{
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
	h := newTestHandler(t, fakeHostRepo{}, repo, Dependencies{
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
	h := newTestHandler(t, fakeHostRepo{}, repo, Dependencies{
		SweepIntervals: map[string]time.Duration{"fast": time.Minute},
		StaleFactor:    2,
		Now:            func() time.Time { return fixed },
	})

	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	// Deliberately no Authorization header.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d -- healthz must not require a bearer token", rec.Code, http.StatusOK)
	}
}

type fakeRuns struct {
	runs  map[string]sweep.RunRecord
	err   error
	calls int
}

func (f *fakeRuns) LastRun(_ context.Context, name string) (sweep.RunRecord, bool, error) {
	f.calls++
	if f.err != nil {
		return sweep.RunRecord{}, false, f.err
	}
	run, ok := f.runs[name]
	return run, ok, nil
}

// TestHealthzShowsAFailingSweepCommand is what an operator sees when the
// sweep command keeps failing: the sweep goes stale, and last_run says the
// command failed rather than leaving the cause to guesswork. The error text
// stays out of this unauthenticated reply.
func TestHealthzShowsAFailingSweepCommand(t *testing.T) {
	fixed := time.Date(2026, 8, 30, 9, 0, 0, 0, time.UTC)
	interval := 5 * time.Minute
	repo := &fakeSweepRepo{lastReceived: map[string]time.Time{"fast": fixed.Add(-3 * interval)}}
	runs := &fakeRuns{runs: map[string]sweep.RunRecord{"fast": {
		ID: uuid.New(), Sweep: "fast", StartedAt: fixed.Add(-time.Minute), FinishedAt: fixed.Add(-50 * time.Second),
		Status: sweep.RunFailed, Error: "exit status 1: secret-looking stderr",
	}}}
	h := newTestHandler(t, fakeHostRepo{}, repo, Dependencies{
		SweepIntervals: map[string]time.Duration{"fast": interval},
		StaleFactor:    2,
		Runs:           runs,
		Now:            func() time.Time { return fixed },
	})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))

	response := decodeHealth(t, rec)
	if response.Status != "degraded" || !response.Sweeps[0].Stale {
		t.Fatalf("response = %#v, want a degraded, stale fast sweep", response)
	}
	run := response.Sweeps[0].LastRun
	if run == nil || run.Status != sweep.RunFailed || !run.StartedAt.Equal(fixed.Add(-time.Minute)) || !run.FinishedAt.Equal(fixed.Add(-50*time.Second)) {
		t.Fatalf("last_run = %#v, want the failed run", run)
	}
	if strings.Contains(rec.Body.String(), "stderr") {
		t.Fatalf("healthz must not carry a run's error text: %s", rec.Body.String())
	}
}

func TestHealthzStillAnswersWhenTheLastRunCannotBeRead(t *testing.T) {
	fixed := time.Date(2026, 8, 30, 9, 0, 0, 0, time.UTC)
	repo := &fakeSweepRepo{lastReceived: map[string]time.Time{"fast": fixed}}
	h := newTestHandler(t, fakeHostRepo{}, repo, Dependencies{
		SweepIntervals: map[string]time.Duration{"fast": time.Minute},
		StaleFactor:    2,
		Runs:           &fakeRuns{err: errors.New("database down")},
		Now:            func() time.Time { return fixed },
	})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))

	response := decodeHealth(t, rec)
	if rec.Code != http.StatusOK || response.Status != "ok" || response.Sweeps[0].LastRun != nil {
		t.Fatalf("code = %d, response = %#v; want 200, ok and no last_run", rec.Code, response)
	}
}

// TestHealthzKeepsTheFieldsReadersDecode pins the reply's shape for existing
// readers: status, and per sweep the name, last_received_at and stale.
func TestHealthzKeepsTheFieldsReadersDecode(t *testing.T) {
	fixed := time.Date(2026, 8, 30, 9, 0, 0, 0, time.UTC)
	repo := &fakeSweepRepo{lastReceived: map[string]time.Time{"fast": fixed}}
	h := newTestHandler(t, fakeHostRepo{}, repo, Dependencies{
		SweepIntervals: map[string]time.Duration{"fast": time.Minute, "slow": time.Hour},
		StaleFactor:    2,
		Now:            func() time.Time { return fixed },
	})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))

	want := `{"status":"degraded","sweeps":[{"sweep":"fast","last_received_at":"2026-08-30T09:00:00Z","stale":false},{"sweep":"slow","last_received_at":null,"stale":true}]}`
	if got := strings.TrimSpace(rec.Body.String()); got != want {
		t.Fatalf("healthz body = %s\nwant          %s", got, want)
	}
}
