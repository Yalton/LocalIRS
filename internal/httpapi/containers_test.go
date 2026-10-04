package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"

	"localirs/internal/auth"
	"localirs/internal/finding"
)

type fakeContainerLister struct{ items []finding.Container }

func (f fakeContainerLister) ListContainers(context.Context) ([]finding.Container, error) {
	return f.items, nil
}

func TestContainersListForOperatorAndReaderTokens(t *testing.T) {
	operator, err := auth.New("operator-token")
	if err != nil {
		t.Fatal(err)
	}
	reader, err := auth.New("reader-token")
	if err != nil {
		t.Fatal(err)
	}
	updated := time.Date(2026, 10, 4, 6, 0, 0, 0, time.UTC)
	lister := fakeContainerLister{items: []finding.Container{{
		HostID: uuid.New(), HostName: "databox", Name: "apps-postgres-1", State: "running", Image: "postgres:17-alpine",
		ImageID: "sha256:9d1e", ComposeProject: "apps", ComposeWorkingDir: "/opt/stacks/apps", ComposeService: "postgres",
		DatasetID: uuid.New(), UpdatedAt: updated,
	}}}
	h := NewHandler(Dependencies{Auth: operator, ReaderAuth: &reader, Containers: lister, Now: func() time.Time { return updated }})
	for token, want := range map[string]int{"reader-token": http.StatusOK, "operator-token": http.StatusOK, "wrong-token": http.StatusUnauthorized, "": http.StatusUnauthorized} {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/containers", nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("token %q: %d, want %d", token, rec.Code, want)
		}
		if want != http.StatusOK {
			continue
		}
		var body struct {
			Items []map[string]any `json:"items"`
			AsOf  time.Time        `json:"as_of"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if len(body.Items) != 1 || body.Items[0]["host"] != "databox" || body.Items[0]["compose_working_dir"] != "/opt/stacks/apps" ||
			body.Items[0]["compose_service"] != "postgres" || body.Items[0]["image"] != "postgres:17-alpine" || !body.AsOf.Equal(updated) {
			t.Fatalf("body = %s", rec.Body.String())
		}
	}
}

func TestContainersWithoutARepositoryIsAServerError(t *testing.T) {
	operator, err := auth.New("operator-token")
	if err != nil {
		t.Fatal(err)
	}
	h := NewHandler(Dependencies{Auth: operator})
	req := httptest.NewRequest(http.MethodGet, "/api/v1/containers", nil)
	req.Header.Set("Authorization", "Bearer operator-token")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
}
