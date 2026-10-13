package paimon

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestCreateSourceSendsTheDocumentedShape(t *testing.T) {
	var gotPath, gotAuth, gotMethod string
	var gotBody map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotAuth, gotMethod = r.URL.Path, r.Header.Get("Authorization"), r.Method
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &gotBody)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":"6f1b0c62-0f1f-4a5d-9a4a-3f0a1c2b3d4e","name":"localirs-fast","connector_type":"shell","labels":{"localirs":"sweep"}}`))
	}))
	defer server.Close()

	client := NewClient(server.URL, "paimon-token", server.Client())
	source, err := client.CreateSource(context.Background(), CreateSourceInput{
		Name:            "localirs-fast",
		ConnectorType:   "shell",
		Configuration:   json.RawMessage(`{"command":"sh","args":["-c","true"],"timeout_seconds":60}`),
		IntervalSeconds: 300,
		Labels:          map[string]string{"localirs": "sweep"},
	})
	if err != nil {
		t.Fatalf("create source: %v", err)
	}

	if gotMethod != http.MethodPost || gotPath != "/api/v1/sources" {
		t.Fatalf("request was %s %s", gotMethod, gotPath)
	}
	if gotAuth != "Bearer paimon-token" {
		t.Fatalf("Authorization = %q", gotAuth)
	}
	if gotBody["connector_type"] != "shell" {
		t.Fatalf("body did not carry connector_type: %#v", gotBody)
	}
	if source.Name != "localirs-fast" {
		t.Fatalf("decoded source = %#v", source)
	}
}

func TestListSourcesSendsRepeatableLabelFilters(t *testing.T) {
	var gotQuery []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.Query()["label"]
		// Paimon returns a BARE array, not an envelope.
		_, _ = w.Write([]byte(`[{"id":"6f1b0c62-0f1f-4a5d-9a4a-3f0a1c2b3d4e","name":"localirs-fast","connector_type":"shell","labels":{"localirs":"sweep","sweep":"fast"}}]`))
	}))
	defer server.Close()

	client := NewClient(server.URL, "paimon-token", server.Client())
	sources, err := client.ListSources(context.Background(), map[string]string{"localirs": "sweep", "sweep": "fast"})
	if err != nil {
		t.Fatalf("list sources: %v", err)
	}
	if len(sources) != 1 {
		t.Fatalf("expected 1 source, got %d", len(sources))
	}
	if len(gotQuery) != 2 {
		t.Fatalf("expected two repeated label parameters, got %#v", gotQuery)
	}
	for _, value := range gotQuery {
		if value != "localirs=sweep" && value != "sweep=fast" {
			t.Fatalf("unexpected label filter %q", value)
		}
	}
}

func TestDatasetRawReturnsTheBytesUnchanged(t *testing.T) {
	const payload = `{"schema":"localirs.sweep.v1"}`
	id := uuid.New()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/datasets/"+id.String()+"/raw" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(payload))
	}))
	defer server.Close()

	client := NewClient(server.URL, "paimon-token", server.Client())
	raw, err := client.DatasetRaw(context.Background(), id)
	if err != nil {
		t.Fatalf("dataset raw: %v", err)
	}
	if string(raw) != payload {
		t.Fatalf("bytes were altered in transit: %q", raw)
	}
}

func TestDatasetMetadataDecodesTheDocumentedFields(t *testing.T) {
	id := uuid.New()
	sourceID := uuid.New()
	receivedAt := time.Date(2026, 8, 30, 8, 0, 0, 0, time.UTC)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/datasets/"+id.String() {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		// Mirrors Paimon's real datasetResponse shape (internal/httpapi/server.go),
		// including fields LocalIRS does not decode, to prove extra fields on
		// the wire are ignored rather than causing a decode failure.
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id": "` + id.String() + `",
			"source_id": "` + sourceID.String() + `",
			"received_at": "` + receivedAt.Format(time.RFC3339) + `",
			"media_type": "application/json",
			"byte_length": 42,
			"sha256": "deadbeef",
			"discovery_status": "complete"
		}`))
	}))
	defer server.Close()

	client := NewClient(server.URL, "paimon-token", server.Client())
	metadata, err := client.DatasetMetadata(context.Background(), id)
	if err != nil {
		t.Fatalf("dataset metadata: %v", err)
	}
	if metadata.ID != id {
		t.Errorf("ID = %v, want %v", metadata.ID, id)
	}
	if metadata.SourceID != sourceID {
		t.Errorf("SourceID = %v, want %v", metadata.SourceID, sourceID)
	}
	if !metadata.ReceivedAt.Equal(receivedAt) {
		t.Errorf("ReceivedAt = %v, want %v", metadata.ReceivedAt, receivedAt)
	}
}

func TestListDatasetsSendsSourceCursorAndLimit(t *testing.T) {
	sourceID := uuid.New()
	datasetID := uuid.New()
	cursor := "opaque-next-cursor"
	var gotQuery map[string]string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/datasets" {
			t.Fatalf("request = %s %s, want GET /api/v1/datasets", r.Method, r.URL.Path)
		}
		gotQuery = map[string]string{
			"source_id": r.URL.Query().Get("source_id"),
			"cursor":    r.URL.Query().Get("cursor"),
			"limit":     r.URL.Query().Get("limit"),
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"items": [{
				"id": "` + datasetID.String() + `",
				"source_id": "` + sourceID.String() + `",
				"received_at": "2026-08-30T08:00:00Z",
				"media_type": "application/json",
				"discovery_status": "complete"
			}],
			"next_cursor": "` + cursor + `"
		}`))
	}))
	defer server.Close()

	client := NewClient(server.URL, "paimon-token", server.Client())
	page, err := client.ListDatasets(context.Background(), sourceID, cursor, 37)
	if err != nil {
		t.Fatalf("list datasets: %v", err)
	}
	if gotQuery["source_id"] != sourceID.String() || gotQuery["cursor"] != cursor || gotQuery["limit"] != "37" {
		t.Fatalf("query = %#v", gotQuery)
	}
	if len(page.Items) != 1 || page.Items[0].ID != datasetID || page.Items[0].SourceID != sourceID {
		t.Fatalf("items = %#v", page.Items)
	}
	if page.NextCursor != cursor {
		t.Fatalf("NextCursor = %q, want %q", page.NextCursor, cursor)
	}
}

func TestListDatasetsRejectsInvalidArguments(t *testing.T) {
	client := NewClient("http://example.test", "paimon-token", nil)
	if _, err := client.ListDatasets(context.Background(), uuid.Nil, "", 10); err == nil {
		t.Fatalf("a nil source ID must be rejected before making a request")
	}
	if _, err := client.ListDatasets(context.Background(), uuid.New(), "", 0); err == nil {
		t.Fatalf("a non-positive limit must be rejected before making a request")
	}
}

func TestListDatasetsAcceptsAnEmptyFinalPage(t *testing.T) {
	sourceID := uuid.New()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("cursor") != "" {
			t.Fatalf("final-page request unexpectedly carried a cursor: %q", r.URL.Query().Get("cursor"))
		}
		_, _ = w.Write([]byte(`{"items":[]}`))
	}))
	defer server.Close()

	client := NewClient(server.URL, "paimon-token", server.Client())
	page, err := client.ListDatasets(context.Background(), sourceID, "", 100)
	if err != nil {
		t.Fatalf("list final page: %v", err)
	}
	if len(page.Items) != 0 || page.NextCursor != "" {
		t.Fatalf("final page = %#v", page)
	}
}

func TestAnUnexpectedStatusIsReportedWithItsCode(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte("nope"))
	}))
	defer server.Close()

	client := NewClient(server.URL, "paimon-token", server.Client())
	_, err := client.ListSources(context.Background(), nil)
	if err == nil {
		t.Fatalf("expected an error")
	}
	if !errors.Is(err, ErrUnexpectedStatus) {
		t.Fatalf("expected ErrUnexpectedStatus, got %v", err)
	}
	if !strings.Contains(err.Error(), "403") {
		t.Fatalf("the status code must appear in the error: %v", err)
	}
}

func TestTheTokenNeverAppearsInAnError(t *testing.T) {
	// Errors from this client are logged and, later, persisted. A token that
	// leaked into one would end up in exactly the places the whole
	// credentials-are-named rule exists to keep it out of.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	client := NewClient(server.URL, "super-secret-token", server.Client())
	_, err := client.ListSources(context.Background(), nil)
	if err == nil {
		t.Fatalf("expected an error")
	}
	if strings.Contains(err.Error(), "super-secret-token") {
		t.Fatalf("the token must never reach an error string: %v", err)
	}
}

func TestGetSourceDecodesTheLastScheduledRun(t *testing.T) {
	id := uuid.MustParse("11bb0f9d-e0ef-486c-8549-339404baaccc")
	var gotPath string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.Method + " " + r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"` + id.String() + `","name":"localirs-fast-sweep","connector_type":"shell","labels":{},"interval_seconds":300,"last_run_at":"2026-10-06T18:05:00Z","last_status":"unchanged"}`))
	}))
	defer server.Close()

	source, err := NewClient(server.URL, "t", server.Client()).GetSource(context.Background(), id)
	if err != nil {
		t.Fatalf("get source: %v", err)
	}
	if gotPath != "GET /api/v1/sources/"+id.String() {
		t.Fatalf("request was %s", gotPath)
	}
	want := time.Date(2026, 10, 6, 18, 5, 0, 0, time.UTC)
	if source.LastRunAt == nil || !source.LastRunAt.Equal(want) || source.LastStatus == nil || *source.LastStatus != "unchanged" {
		t.Fatalf("decoded source = %#v", source)
	}
}
