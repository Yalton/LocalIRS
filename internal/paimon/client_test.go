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
