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

	"localirs/internal/auth"
	"localirs/internal/finding"
)

type fakeFindingRepository struct {
	items              []finding.Finding
	query              finding.Query
	ackID              string
	ackNote            string
	suppressID         string
	suppressUntil      *time.Time
	suppressNote       string
	suppressions       []finding.Suppression
	createdSuppression finding.SuppressionInput
	deletedSuppression uuid.UUID
}

func (f *fakeFindingRepository) ListFindings(_ context.Context, query finding.Query, _ time.Time) ([]finding.Finding, error) {
	f.query = query
	return f.items, nil
}

func (f *fakeFindingRepository) Ack(_ context.Context, id, note string, _ time.Time) error {
	f.ackID, f.ackNote = id, note
	return nil
}

func (f *fakeFindingRepository) Suppress(_ context.Context, id string, until *time.Time, note string, _ time.Time) error {
	f.suppressID, f.suppressUntil, f.suppressNote = id, until, note
	return nil
}

func (f *fakeFindingRepository) ListSuppressions(context.Context) ([]finding.Suppression, error) {
	return f.suppressions, nil
}

func (f *fakeFindingRepository) CreateSuppression(_ context.Context, input finding.SuppressionInput, _ time.Time) (finding.Suppression, error) {
	f.createdSuppression = input
	item := finding.Suppression{ID: uuid.New(), HostPattern: input.HostPattern, CheckPattern: input.CheckPattern, SubjectPattern: input.SubjectPattern, Note: input.Note}
	f.suppressions = append(f.suppressions, item)
	return item, nil
}

func (f *fakeFindingRepository) DeleteSuppression(_ context.Context, id uuid.UUID) error {
	f.deletedSuppression = id
	return nil
}

func findingsHandler(t *testing.T, repo *fakeFindingRepository) http.Handler {
	t.Helper()
	validator, err := auth.New("operator-token")
	if err != nil {
		t.Fatalf("auth validator: %v", err)
	}
	return NewHandler(Dependencies{Auth: validator, Findings: repo, Now: func() time.Time {
		return time.Date(2026, 8, 30, 12, 0, 0, 0, time.UTC)
	}})
}

func authorizedRequest(method, target, body string) *http.Request {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer operator-token")
	return req
}

func TestFindingsRequireTheOperatorBearerToken(t *testing.T) {
	repo := &fakeFindingRepository{}
	h := findingsHandler(t, repo)

	for _, header := range []string{"", "Bearer wrong-token"} {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/findings", nil)
		req.Header.Set("Authorization", header)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("header %q status = %d, want 401", header, rec.Code)
		}
	}
}

func TestReaderTokenCanListButCannotMutateFindings(t *testing.T) {
	repo := &fakeFindingRepository{}
	operator, err := auth.New("operator-token")
	if err != nil {
		t.Fatal(err)
	}
	reader, err := auth.New("reader-token")
	if err != nil {
		t.Fatal(err)
	}
	h := NewHandler(Dependencies{Auth: operator, ReaderAuth: &reader, Findings: repo})
	for _, tc := range []struct {
		method, path string
		want         int
	}{
		{http.MethodGet, "/api/v1/findings", http.StatusOK},
		{http.MethodPost, "/api/v1/findings/finding-1/ack", http.StatusUnauthorized},
		{http.MethodPost, "/api/v1/findings/finding-1/suppress", http.StatusUnauthorized},
		{http.MethodPost, "/api/v1/suppressions", http.StatusUnauthorized},
		{http.MethodDelete, "/api/v1/suppressions/" + uuid.NewString(), http.StatusUnauthorized},
	} {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		req.Header.Set("Authorization", "Bearer reader-token")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != tc.want {
			t.Fatalf("%s %s: %d, want %d", tc.method, tc.path, rec.Code, tc.want)
		}
	}
	if repo.ackID != "" || repo.suppressID != "" || repo.deletedSuppression != uuid.Nil || repo.createdSuppression != (finding.SuppressionInput{}) {
		t.Fatal("reader mutated finding state")
	}
}

func TestFindingsListPassesFiltersAndReturnsOperatorFields(t *testing.T) {
	item := finding.Finding{
		FindingID: "finding-1", HostID: uuid.New(), HostName: "serviceStore",
		Check: finding.CheckDiskPressure, Subject: "/", Severity: finding.SeverityCritical,
		LifecycleStatus: finding.LifecycleOngoing, Disposition: finding.DispositionActive,
		FirstSeen: time.Date(2026, 8, 30, 11, 0, 0, 0, time.UTC), LastSeen: time.Date(2026, 8, 30, 11, 5, 0, 0, time.UTC),
		Evidence: json.RawMessage(`{"pct":92}`), DatasetID: uuid.New(),
	}
	repo := &fakeFindingRepository{items: []finding.Finding{item}}
	h := findingsHandler(t, repo)
	req := authorizedRequest(http.MethodGet, "/api/v1/findings?host=serviceStore&check=disk_pressure&status=ongoing&severity=critical", "")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	if repo.query != (finding.Query{Host: "serviceStore", Check: finding.CheckDiskPressure, Status: "ongoing", Severity: finding.SeverityCritical}) {
		t.Fatalf("query = %#v", repo.query)
	}
	var response []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(response) != 1 || response[0]["finding_id"] != "finding-1" || response[0]["status"] != "ongoing" {
		t.Fatalf("response = %#v", response)
	}
}

func TestFindingActionsRejectMalformedBodiesAndForwardValidActions(t *testing.T) {
	repo := &fakeFindingRepository{}
	h := findingsHandler(t, repo)
	findingID := "finding-1"

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, authorizedRequest(http.MethodPost, "/api/v1/findings/"+findingID+"/ack", "{"))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("malformed ack status = %d, want 400", rec.Code)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, authorizedRequest(http.MethodPost, "/api/v1/findings/"+findingID+"/ack", `{"note":"checked"}`))
	if rec.Code != http.StatusNoContent || repo.ackID != findingID || repo.ackNote != "checked" {
		t.Fatalf("ack response=%d id=%q note=%q", rec.Code, repo.ackID, repo.ackNote)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, authorizedRequest(http.MethodPost, "/api/v1/findings/"+findingID+"/suppress", `{"until":"not-a-time","note":"maintenance"}`))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid timestamp status = %d, want 400", rec.Code)
	}

	until := "2026-08-30T13:00:00Z"
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, authorizedRequest(http.MethodPost, "/api/v1/findings/"+findingID+"/suppress", `{"until":"`+until+`","note":"maintenance"}`))
	if rec.Code != http.StatusNoContent || repo.suppressID != findingID || repo.suppressUntil == nil || repo.suppressNote != "maintenance" {
		t.Fatalf("suppress response=%d id=%q until=%v note=%q", rec.Code, repo.suppressID, repo.suppressUntil, repo.suppressNote)
	}
}

func TestSuppressionRoutesRequireAuthAndSupportCRUD(t *testing.T) {
	repo := &fakeFindingRepository{}
	h := findingsHandler(t, repo)

	req := authorizedRequest(http.MethodPost, "/api/v1/suppressions", `{"host":"service*","check":"disk_pressure","subject":"/","note":"maintenance"}`)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated || repo.createdSuppression.HostPattern != "service*" || repo.createdSuppression.CheckPattern != "disk_pressure" {
		t.Fatalf("create suppression status=%d input=%#v", rec.Code, repo.createdSuppression)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, authorizedRequest(http.MethodGet, "/api/v1/suppressions", ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("list suppressions status = %d", rec.Code)
	}

	id := repo.suppressions[0].ID
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, authorizedRequest(http.MethodDelete, "/api/v1/suppressions/"+id.String(), ""))
	if rec.Code != http.StatusNoContent || repo.deletedSuppression != id {
		t.Fatalf("delete suppression status=%d id=%v", rec.Code, repo.deletedSuppression)
	}
}
