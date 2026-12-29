package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"localirs/internal/auth"
	"localirs/internal/finding"
)

// mcpTestSetup wires a handler the way the MCP tests need it: both tokens, a
// fixed clock, and one seeded finding, suppression, container and sweep each,
// so every tool has real data to return and the staleness verdicts differ.
func mcpTestSetup(t *testing.T) (http.Handler, *fakeFindingRepository) {
	t.Helper()
	operator, err := auth.New("operator-token")
	if err != nil {
		t.Fatal(err)
	}
	reader, err := auth.New("reader-token")
	if err != nil {
		t.Fatal(err)
	}
	fixed := time.Date(2026, 8, 30, 12, 0, 0, 0, time.UTC)
	repo := &fakeFindingRepository{
		items: []finding.Finding{{
			FindingID: "finding-1", HostID: uuid.New(), HostName: "serviceStore",
			Check: finding.CheckDiskPressure, Subject: "/", Severity: finding.SeverityCritical,
			LifecycleStatus: finding.LifecycleOngoing, Disposition: finding.DispositionActive,
			FirstSeen: fixed.Add(-time.Hour), EpisodeStartedAt: fixed.Add(-time.Hour), LastSeen: fixed.Add(-time.Minute),
			Evidence: json.RawMessage(`{"pct":92}`), DatasetID: uuid.New(),
		}},
		suppressions: []finding.Suppression{{
			ID: uuid.New(), HostPattern: "service*", CheckPattern: finding.CheckDiskPressure, SubjectPattern: "/",
			Note: "maintenance window", CreatedAt: fixed.Add(-48 * time.Hour),
		}},
	}
	lister := fakeContainerLister{items: []finding.Container{{
		HostID: repo.items[0].HostID, HostName: "serviceStore", Name: "apps-postgres-1", State: "running",
		Image: "postgres:17-alpine", ImageID: "sha256:9d1e", ComposeProject: "apps",
		ComposeWorkingDir: "/opt/stacks/apps", ComposeService: "postgres", DatasetID: uuid.New(), UpdatedAt: fixed,
	}}}
	sweeps := &fakeSweepRepo{lastReceived: map[string]time.Time{"fast": fixed.Add(-time.Minute)}}
	h := newTestHandler(t, fakeHostRepo{}, sweeps, Dependencies{
		Auth: operator, ReaderAuth: &reader, Findings: repo, Containers: lister,
		SweepIntervals: map[string]time.Duration{"fast": time.Minute, "slow": time.Hour},
		StaleFactor:    2,
		Now:            func() time.Time { return fixed },
	})
	return h, repo
}

func postMCP(t *testing.T, h http.Handler, token, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// mcpEnvelope decodes one JSON-RPC reply far enough for the assertions below.
type mcpEnvelope struct {
	ID     json.RawMessage `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *mcpError       `json:"error"`
}

func decodeMCPEnvelope(t *testing.T, rec *httptest.ResponseRecorder) mcpEnvelope {
	t.Helper()
	var envelope mcpEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode MCP reply: %v (body=%s)", err, rec.Body.String())
	}
	return envelope
}

func callMCPTool(t *testing.T, h http.Handler, token, tool, arguments string) mcpEnvelope {
	t.Helper()
	params := fmt.Sprintf(`{"name":%q`, tool)
	if arguments != "" {
		params += `,"arguments":` + arguments
	}
	params += `}`
	rec := postMCP(t, h, token, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":`+params+`}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("tools/call %s: HTTP %d (body=%s)", tool, rec.Code, rec.Body.String())
	}
	envelope := decodeMCPEnvelope(t, rec)
	if envelope.Error != nil {
		t.Fatalf("tools/call %s: JSON-RPC error %+v", tool, envelope.Error)
	}
	return envelope
}

// mcpToolText pulls the single text content out of a tools/call result.
func mcpToolText(t *testing.T, envelope mcpEnvelope) string {
	t.Helper()
	var result mcpCallResult
	if err := json.Unmarshal(envelope.Result, &result); err != nil {
		t.Fatalf("decode call result: %v (result=%s)", err, envelope.Result)
	}
	if result.IsError {
		t.Fatalf("tool reported an error: %+v", result)
	}
	if len(result.Content) != 1 || result.Content[0].Type != "text" {
		t.Fatalf("call result content = %+v, want one text item", result.Content)
	}
	return result.Content[0].Text
}

func getRouteBody(t *testing.T, h http.Handler, token, path string) string {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s: HTTP %d (body=%s)", path, rec.Code, rec.Body.String())
	}
	return rec.Body.String()
}

// TestMCPListsTheFourReadOnlyTools pins the tool surface: exactly the four
// read tools, in the bead's order, each with a schema that describes itself.
func TestMCPListsTheFourReadOnlyTools(t *testing.T) {
	h, _ := mcpTestSetup(t)

	rec := postMCP(t, h, "operator-token", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"test","version":"0"}}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("initialize: HTTP %d (body=%s)", rec.Code, rec.Body.String())
	}
	var initialized mcpInitializeResult
	if err := json.Unmarshal(decodeMCPEnvelope(t, rec).Result, &initialized); err != nil {
		t.Fatal(err)
	}
	if initialized.ProtocolVersion != "2025-03-26" {
		t.Fatalf("protocolVersion = %q, want the client's known revision echoed back", initialized.ProtocolVersion)
	}
	if initialized.ServerInfo.Name != mcpServerName {
		t.Fatalf("serverInfo.name = %q, want %q", initialized.ServerInfo.Name, mcpServerName)
	}

	rec = postMCP(t, h, "operator-token", `{"jsonrpc":"2.0","id":2,"method":"initialize"}`)
	var bare mcpInitializeResult
	if err := json.Unmarshal(decodeMCPEnvelope(t, rec).Result, &bare); err != nil {
		t.Fatal(err)
	}
	if bare.ProtocolVersion != mcpProtocolVersion {
		t.Fatalf("protocolVersion = %q, want the server default %q", bare.ProtocolVersion, mcpProtocolVersion)
	}

	rec = postMCP(t, h, "reader-token", `{"jsonrpc":"2.0","id":3,"method":"tools/list"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("tools/list: HTTP %d (body=%s)", rec.Code, rec.Body.String())
	}
	var listed mcpToolsListResult
	if err := json.Unmarshal(decodeMCPEnvelope(t, rec).Result, &listed); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range listed.Tools {
		names = append(names, tool.Name)
		if tool.Description == "" {
			t.Errorf("tool %s has no description", tool.Name)
		}
		if tool.InputSchema.Type != "object" || tool.InputSchema.AdditionalProperties {
			t.Errorf("tool %s schema = %+v, want a strict object schema", tool.Name, tool.InputSchema)
		}
	}
	want := []string{"list_findings", "image_report", "list_containers", "list_suppressions", "health"}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("tools = %v, want exactly %v -- anything else is a write route wearing a read tool's name", names, want)
	}
	for _, filter := range []string{"status", "host", "check", "severity"} {
		if _, ok := listed.Tools[0].InputSchema.Properties[filter]; !ok {
			t.Fatalf("list_findings schema is missing the %q filter", filter)
		}
	}
}

// TestMCPReturnsTheSameDataAsTheHTTPRoutes is the parity guarantee: each tool
// hands back, byte for byte, what the route it wraps returns to an operator.
func TestMCPReturnsTheSameDataAsTheHTTPRoutes(t *testing.T) {
	h, repo := mcpTestSetup(t)

	for _, tc := range []struct{ tool, path string }{
		{"list_findings", "/api/v1/findings"},
		{"image_report", "/api/v1/reports/images"},
		{"list_containers", "/api/v1/containers"},
		{"list_suppressions", "/api/v1/suppressions"},
		{"health", "/healthz"},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			text := mcpToolText(t, callMCPTool(t, h, "operator-token", tc.tool, ""))
			if want := getRouteBody(t, h, "operator-token", tc.path); text != want {
				t.Fatalf("tool %s returned\n%s\nbut the route returned\n%s", tc.tool, text, want)
			}
		})
	}

	// The findings filters reach the repository spelled the way the route
	// spells them, including the comma-separated status list.
	callMCPTool(t, h, "reader-token", "list_findings", `{"status":"new,ongoing","host":"serviceStore","check":"disk_pressure","severity":"critical"}`)
	if repo.query != (finding.Query{Status: "new,ongoing", Host: "serviceStore", Check: finding.CheckDiskPressure, Severity: finding.SeverityCritical}) {
		t.Fatalf("repository query = %#v, want every filter passed through", repo.query)
	}
	text := mcpToolText(t, callMCPTool(t, h, "reader-token", "list_findings", `{"status":"ongoing"}`))
	if want := getRouteBody(t, h, "reader-token", "/api/v1/findings?status=ongoing"); text != want {
		t.Fatalf("filtered tool returned\n%s\nbut the filtered route returned\n%s", text, want)
	}

	// health separates stale from all-clear: fast arrived a minute ago, slow
	// has never run.
	var health healthResponse
	if err := json.Unmarshal([]byte(mcpToolText(t, callMCPTool(t, h, "reader-token", "health", ""))), &health); err != nil {
		t.Fatal(err)
	}
	if len(health.Sweeps) != 2 || health.Status != "degraded" {
		t.Fatalf("health = %+v, want a degraded verdict over both sweeps", health)
	}
	byName := map[string]sweepHealth{}
	for _, item := range health.Sweeps {
		byName[item.Sweep] = item
	}
	if byName["fast"].Stale || !byName["slow"].Stale || byName["slow"].LastReceivedAt != nil {
		t.Fatalf("health sweeps = %+v, want fast fresh and slow stale with no last receipt", health.Sweeps)
	}
}

// TestMCPRefusesMissingOrWrongToken: the endpoint answers 401 to anyone whose
// bearer is absent, wrong, or not even a Bearer scheme -- before it parses or
// runs anything.
func TestMCPRefusesMissingOrWrongToken(t *testing.T) {
	h, _ := mcpTestSetup(t)
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`

	for _, header := range []string{"", "Bearer wrong-token", "Basic operator-token", "bearer reader-token"} {
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
		if header != "" {
			req.Header.Set("Authorization", header)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("header %q: HTTP %d, want 401", header, rec.Code)
		}
	}

	for _, token := range []string{"operator-token", "reader-token"} {
		rec := postMCP(t, h, token, body)
		if rec.Code != http.StatusOK || decodeMCPEnvelope(t, rec).Error != nil {
			t.Fatalf("token %q: HTTP %d (body=%s), want a reply", token, rec.Code, rec.Body.String())
		}
	}
}

// TestReaderTokenReachesMCPButNotWriteRoutes is the bead's boundary check:
// the read-only token drives every tool, and the write routes still turn
// it away with 401 or 403 while touching no state.
func TestReaderTokenReachesMCPButNotWriteRoutes(t *testing.T) {
	h, repo := mcpTestSetup(t)

	for _, tool := range []string{"list_findings", "image_report", "list_containers", "list_suppressions", "health"} {
		if text := mcpToolText(t, callMCPTool(t, h, "reader-token", tool, "")); text == "" {
			t.Fatalf("reader token got empty data from %s", tool)
		}
	}

	req := httptest.NewRequest(http.MethodPost, "/api/v1/findings/finding-1/ack", strings.NewReader(`{"note":"x"}`))
	req.Header.Set("Authorization", "Bearer reader-token")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized && rec.Code != http.StatusForbidden {
		t.Fatalf("reader ack: HTTP %d, want 401 or 403", rec.Code)
	}
	if repo.ackID != "" {
		t.Fatal("the reader token acked a finding")
	}
}

// TestMCPRejectsBadRequests covers the JSON-RPC layer: malformed envelopes,
// batches and unknown methods get protocol errors; notifications get 202.
func TestMCPRejectsBadRequests(t *testing.T) {
	h, _ := mcpTestSetup(t)

	for _, tc := range []struct {
		name, body string
		code       int
	}{
		{"not JSON", `{`, jsonrpcParseError},
		{"batch", `[{"jsonrpc":"2.0","id":1,"method":"tools/list"}]`, jsonrpcInvalidRequest},
		{"no method", `{"jsonrpc":"2.0","id":1}`, jsonrpcInvalidRequest},
		{"wrong version", `{"jsonrpc":"1.0","id":1,"method":"ping"}`, jsonrpcInvalidRequest},
		{"unknown method", `{"jsonrpc":"2.0","id":1,"method":"resources/list"}`, jsonrpcMethodNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := postMCP(t, h, "operator-token", tc.body)
			if rec.Code != http.StatusOK {
				t.Fatalf("HTTP %d, want 200 with a JSON-RPC error in the body", rec.Code)
			}
			envelope := decodeMCPEnvelope(t, rec)
			if envelope.Error == nil || envelope.Error.Code != tc.code {
				t.Fatalf("error = %+v, want code %d", envelope.Error, tc.code)
			}
		})
	}

	rec := postMCP(t, h, "operator-token", `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	if rec.Code != http.StatusAccepted || rec.Body.Len() != 0 {
		t.Fatalf("notification: HTTP %d body=%q, want 202 with no body", rec.Code, rec.Body.String())
	}

	rec = postMCP(t, h, "operator-token", `{"jsonrpc":"2.0","id":9,"method":"ping"}`)
	envelope := decodeMCPEnvelope(t, rec)
	if envelope.Error != nil || string(envelope.Result) != "{}" {
		t.Fatalf("ping: envelope = %+v (result=%s), want an empty result", envelope, envelope.Result)
	}
}

// TestMCPCallValidatesArguments pins the two error shapes apart: a tool that
// does not exist is a protocol error, while arguments a known tool rejects
// come back as isError results an agent can read and correct.
func TestMCPCallValidatesArguments(t *testing.T) {
	h, _ := mcpTestSetup(t)

	rec := postMCP(t, h, "operator-token", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"ack_finding"}}`)
	if envelope := decodeMCPEnvelope(t, rec); envelope.Error == nil || envelope.Error.Code != jsonrpcInvalidParams {
		t.Fatalf("unknown tool: envelope = %+v, want an invalid-params error", envelope)
	}

	for _, tc := range []struct{ tool, arguments, wantIn string }{
		{"list_findings", `{"statuz":"ongoing"}`, "statuz"},
		{"list_findings", `{"host":5}`, "host"},
		{"list_containers", `{"limit":10}`, "limit"},
		{"health", `{"anything":true}`, "anything"},
	} {
		var result mcpCallResult
		if err := json.Unmarshal(callMCPTool(t, h, "operator-token", tc.tool, tc.arguments).Result, &result); err != nil {
			t.Fatal(err)
		}
		if !result.IsError || len(result.Content) != 1 || !strings.Contains(result.Content[0].Text, tc.wantIn) {
			t.Fatalf("%s %s: result = %+v, want an isError naming %q", tc.tool, tc.arguments, result, tc.wantIn)
		}
	}

	// No arguments at all is the normal shape for the argument-free
	// tools, and {} is the normal shape everywhere.
	for _, tool := range []string{"image_report", "list_containers", "list_suppressions", "health"} {
		callMCPTool(t, h, "operator-token", tool, "")
	}
	callMCPTool(t, h, "operator-token", "list_findings", `{}`)
}
