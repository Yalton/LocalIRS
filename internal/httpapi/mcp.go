package httpapi

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// The MCP endpoint (POST /mcp) lets MCP clients -- Paperclip's morning scan,
// reached through Waygate -- read LocalIRS over the Model Context Protocol's
// streamable HTTP transport. It is deliberately a thin, read-only skin on the
// routes that already exist: every tool replays its GET through this handler's
// own mux with the caller's bearer token attached, so the data, the auth
// checks and the error behavior are exactly the HTTP API's. Nothing here can
// ack, suppress, create or delete: those routes are not reachable from a tool.
//
// The endpoint is stateless by design. It never hands out an Mcp-Session-Id
// and every request carries everything its call needs, so there is no session
// to lose; the GET stream and DELETE session-end of the transport therefore
// have nothing to serve, and the mux answers them with 405.

// mcpMaxRequestBytes bounds what POST /mcp reads. JSON-RPC messages here are
// small -- initialize parameters and tool arguments at most -- so this is
// generous headroom, not a tuning knob: no reader can make the process
// allocate an unbounded buffer.
const mcpMaxRequestBytes = 64 << 10

// mcpProtocolVersion is the protocol revision this server offers when a
// client does not name one it also knows. mcpKnownProtocols lists every
// revision initialize will echo back when asked for by name.
const mcpProtocolVersion = "2025-06-18"

var mcpKnownProtocols = map[string]bool{
	"2024-11-05":       true,
	"2025-03-26":       true,
	mcpProtocolVersion: true,
}

const (
	mcpServerName    = "localirs"
	mcpServerVersion = "1"
)

// JSON-RPC 2.0 error codes this endpoint uses. Protocol-level problems travel
// as these; a tool that ran but rejected its arguments reports isError in the
// result instead, which is what lets an agent read the complaint and retry.
const (
	jsonrpcParseError     = -32700
	jsonrpcInvalidRequest = -32600
	jsonrpcMethodNotFound = -32601
	jsonrpcInvalidParams  = -32602
)

type mcpRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

// isNotification reports whether the message expects no reply: JSON-RPC
// notifications carry either no id or an explicit null.
func (req mcpRequest) isNotification() bool {
	return len(req.ID) == 0 || string(req.ID) == "null"
}

type mcpResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	// Result is pre-encoded so an empty result -- ping's {} -- survives:
	// encoding/json would drop a plain empty map under omitempty.
	Result json.RawMessage `json:"result,omitempty"`
	Error  *mcpError       `json:"error,omitempty"`
}

type mcpError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type mcpInitializeParams struct {
	ProtocolVersion string `json:"protocolVersion"`
}

type mcpInitializeResult struct {
	ProtocolVersion string           `json:"protocolVersion"`
	Capabilities    mcpCapabilities  `json:"capabilities"`
	ServerInfo      mcpServerInfoRes `json:"serverInfo"`
}

type mcpCapabilities struct {
	Tools mcpToolCapabilities `json:"tools"`
}

// mcpToolCapabilities is empty on purpose: the tool list never changes at
// runtime, so no list-changed notifications are promised.
type mcpToolCapabilities struct{}

type mcpServerInfoRes struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

type mcpToolsListResult struct {
	Tools []mcpToolView `json:"tools"`
}

// mcpToolView is the wire shape of one tool in tools/list.
type mcpToolView struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema mcpInputSchema `json:"inputSchema"`
}

// mcpInputSchema is the JSON Schema of one tool's arguments. Every schema on
// this endpoint forbids additional properties: argument objects are decoded
// strictly, and the schema says so up front.
type mcpInputSchema struct {
	Type                 string         `json:"type"`
	Properties           map[string]any `json:"properties,omitempty"`
	Required             []string       `json:"required,omitempty"`
	AdditionalProperties bool           `json:"additionalProperties"`
}

type mcpCallParams struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

type mcpCallResult struct {
	Content []mcpContent `json:"content"`
	IsError bool         `json:"isError,omitempty"`
}

type mcpContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// mcpFindingsArguments are list_findings' optional filters. They spell the
// wrapped route's query parameters exactly as curl would, so status carries
// the same vocabulary and accepts the same comma-separated list.
type mcpFindingsArguments struct {
	Status   string `json:"status"`
	Host     string `json:"host"`
	Check    string `json:"check"`
	Severity string `json:"severity"`
}

// mcpToolDefs is the entire surface POST /mcp offers, and it is read-only by
// construction: every entry wraps a GET route, and no tool has any path to the
// ack, suppress, create-suppression or delete-suppression routes.
var mcpToolDefs = []mcpToolDef{
	{
		Name:        "list_findings",
		Description: "List the fleet's findings: what LocalIRS's sweeps have observed, with severity, state, first and last seen times and JSON evidence. Filters are optional and combine: status takes one or more of new, ongoing, resolved, acked, suppressed (comma-separated for several), host and check match exactly, severity is critical, warning or info. Findings about container images (vulnerabilities and outdated images) are not in the list unless check names them: image_cve or image_stale. For those, image_report is shorter. Returns the same JSON as GET /api/v1/findings without a limit.",
		Method:      http.MethodGet,
		Path:        "/api/v1/findings",
		Schema: mcpInputSchema{
			Type: "object",
			Properties: map[string]any{
				"status":   map[string]any{"type": "string", "description": "Only findings in this state: new, ongoing, resolved, acked or suppressed. Comma-separate several (new,ongoing)."},
				"host":     map[string]any{"type": "string", "description": "Only findings on this host, by name."},
				"check":    map[string]any{"type": "string", "description": "Only findings from this check, such as disk_pressure or oom_kill. The image checks, image_cve and image_stale, are only listed when named here."},
				"severity": map[string]any{"type": "string", "description": "Only findings at this severity: critical, warning or info."},
			},
		},
	},
	{
		Name:        "image_report",
		Description: "Report on the container images the fleet runs, one entry per image, worst first: how many known critical and high vulnerabilities it has, whether the registry has a newer build, which hosts run it and since when. not_checked lists what could not be looked at. For the single vulnerabilities, call list_findings with check image_cve and a host. Same JSON as GET /api/v1/reports/images.",
		Method:      http.MethodGet,
		Path:        "/api/v1/reports/images",
		Schema:      mcpInputSchema{Type: "object"},
	},
	{
		Name:        "list_containers",
		Description: "List the latest container inventory per host: state, image, and the Compose project, folder and service when Compose started it. Same JSON as GET /api/v1/containers.",
		Method:      http.MethodGet,
		Path:        "/api/v1/containers",
		Schema:      mcpInputSchema{Type: "object"},
	},
	{
		Name:        "list_suppressions",
		Description: "List the suppression rules that keep matching findings out of alerts: host, check and subject patterns with an optional expiry. Same JSON as GET /api/v1/suppressions.",
		Method:      http.MethodGet,
		Path:        "/api/v1/suppressions",
		Schema:      mcpInputSchema{Type: "object"},
	},
	{
		Name:        "health",
		Description: "Report per-sweep freshness so a reader can tell stale data from an all-clear: for each sweep, when data last arrived, whether it is stale now, and how its most recent run ended (ok, invalid, failed or timeout). A sweep that has never run reports stale. Same JSON as GET /healthz.",
		Method:      http.MethodGet,
		Path:        "/healthz",
		Schema:      mcpInputSchema{Type: "object"},
	},
}

type mcpToolDef struct {
	Name        string
	Description string
	// Method and Path name the wrapped route exactly as it is registered on
	// the mux; both are GET, which is what keeps this endpoint read-only.
	Method string
	Path   string
	Schema mcpInputSchema
}

func lookupMCPTool(name string) *mcpToolDef {
	for i := range mcpToolDefs {
		if mcpToolDefs[i].Name == name {
			return &mcpToolDefs[i]
		}
	}
	return nil
}

func mcpToolViews() []mcpToolView {
	views := make([]mcpToolView, 0, len(mcpToolDefs))
	for _, def := range mcpToolDefs {
		views = append(views, mcpToolView{Name: def.Name, Description: def.Description, InputSchema: def.Schema})
	}
	return views
}

// handleMCP serves POST /mcp: one JSON-RPC message in, one reply out.
func (h *handler) handleMCP(w http.ResponseWriter, r *http.Request) {
	// The door takes whichever bearer token the read routes take: the operator
	// token or the read-only one. GET /healthz on its own is open on purpose,
	// but the MCP endpoint is not -- a scan should hold a credential it can be
	// denied, and the reader token is all it needs.
	if !h.readerAuthorized(w, r) {
		return
	}

	raw, err := io.ReadAll(io.LimitReader(r.Body, mcpMaxRequestBytes+1))
	if err != nil {
		h.logger.Warn("mcp request could not be read", "error_class", "request_body", "error", err)
		http.Error(w, "could not read request body", http.StatusBadRequest)
		return
	}
	if len(raw) > mcpMaxRequestBytes {
		w.WriteHeader(http.StatusRequestEntityTooLarge)
		return
	}

	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) > 0 && trimmed[0] == '[' {
		// JSON-RPC batching was dropped from the protocol in its 2025-06-18
		// revision and none of these four tools needs it: say so plainly
		// rather than half-serving a batch.
		h.writeMCPError(w, nil, jsonrpcInvalidRequest, "batch requests are not supported")
		return
	}
	var request mcpRequest
	if err := json.Unmarshal(trimmed, &request); err != nil {
		h.writeMCPError(w, nil, jsonrpcParseError, "request body is not valid JSON")
		return
	}
	if request.JSONRPC != "2.0" || strings.TrimSpace(request.Method) == "" {
		h.writeMCPError(w, request.ID, jsonrpcInvalidRequest, "request must be a JSON-RPC 2.0 message with a method")
		return
	}
	if request.isNotification() {
		// A notification (initialized, cancelled, ...) is one-way by
		// definition: 202 with no body is the whole reply it allows.
		w.WriteHeader(http.StatusAccepted)
		return
	}

	switch request.Method {
	case "initialize":
		h.handleMCPInitialize(w, request)
	case "ping":
		h.writeMCPResult(w, request.ID, map[string]any{})
	case "tools/list":
		h.writeMCPResult(w, request.ID, mcpToolsListResult{Tools: mcpToolViews()})
	case "tools/call":
		h.handleMCPCall(w, r, request)
	default:
		h.writeMCPError(w, request.ID, jsonrpcMethodNotFound, fmt.Sprintf("unknown method %q", request.Method))
	}
}

func (h *handler) handleMCPInitialize(w http.ResponseWriter, request mcpRequest) {
	var params mcpInitializeParams
	if mcpFieldPresent(request.Params) {
		if err := json.Unmarshal(request.Params, &params); err != nil {
			h.writeMCPError(w, request.ID, jsonrpcInvalidParams, "initialize params must be an object")
			return
		}
	}
	// Echo a revision the client named and this server knows; anything else
	// gets the server's own latest, which is what the protocol asks for.
	version := mcpProtocolVersion
	if mcpKnownProtocols[params.ProtocolVersion] {
		version = params.ProtocolVersion
	}
	h.writeMCPResult(w, request.ID, mcpInitializeResult{
		ProtocolVersion: version,
		Capabilities:    mcpCapabilities{Tools: mcpToolCapabilities{}},
		ServerInfo:      mcpServerInfoRes{Name: mcpServerName, Version: mcpServerVersion},
	})
}

func (h *handler) handleMCPCall(w http.ResponseWriter, r *http.Request, request mcpRequest) {
	var params mcpCallParams
	if mcpFieldPresent(request.Params) {
		if err := json.Unmarshal(request.Params, &params); err != nil {
			h.writeMCPError(w, request.ID, jsonrpcInvalidParams, "tools/call params must be an object")
			return
		}
	}
	tool := lookupMCPTool(params.Name)
	if tool == nil {
		h.writeMCPError(w, request.ID, jsonrpcInvalidParams, fmt.Sprintf("unknown tool %q", params.Name))
		return
	}
	h.writeMCPResult(w, request.ID, h.runMCPTool(r, *tool, params.Arguments))
}

// runMCPTool serves one tools/call by replaying the wrapped GET route through
// this handler's own mux, carrying the caller's bearer token so the route's
// auth check runs exactly as it would for curl. The reply is the route's own
// body, byte for byte: an MCP reader cannot be shown data the HTTP API would
// not show it, and a route that refuses will refuse here too.
func (h *handler) runMCPTool(r *http.Request, tool mcpToolDef, arguments json.RawMessage) mcpCallResult {
	query, err := mcpArgumentsFor(tool.Name, arguments)
	if err != nil {
		return mcpToolFailure(err.Error())
	}
	target := tool.Path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(r.Context(), tool.Method, target, nil)
	if err != nil {
		h.logger.Error("mcp tool request could not be built", "error_class", "internal", "tool", tool.Name, "error", err)
		return mcpToolFailure("the tool call could not be dispatched")
	}
	if header := r.Header.Get("Authorization"); header != "" {
		req.Header.Set("Authorization", header)
	}
	rec := &mcpRecorder{}
	h.mux.ServeHTTP(rec, req)
	if rec.status != http.StatusOK {
		h.logger.Warn("mcp tool route reply was not ok", "tool", tool.Name, "status", rec.status)
		return mcpToolFailure(fmt.Sprintf("%s %s replied HTTP %d: %s", tool.Method, tool.Path, rec.status, strings.TrimSpace(rec.body.String())))
	}
	return mcpCallResult{Content: []mcpContent{{Type: "text", Text: rec.body.String()}}}
}

func mcpToolFailure(message string) mcpCallResult {
	return mcpCallResult{IsError: true, Content: []mcpContent{{Type: "text", Text: message}}}
}

// mcpArgumentsFor turns strictly-decoded tool arguments into the wrapped
// route's query. Arguments a tool does not document are errors rather than
// silently dropped fields -- the same posture the operator routes take toward
// unexpected body fields -- and tools that take no arguments reject any
// argument object that is not empty.
func mcpArgumentsFor(toolName string, raw json.RawMessage) (url.Values, error) {
	query := url.Values{}
	if toolName != "list_findings" {
		if err := decodeMCPArguments(toolName, raw, new(struct{})); err != nil {
			return nil, err
		}
		return query, nil
	}
	var args mcpFindingsArguments
	if err := decodeMCPArguments(toolName, raw, &args); err != nil {
		return nil, err
	}
	for _, filter := range []struct{ param, value string }{
		{"status", args.Status}, {"host", args.Host}, {"check", args.Check}, {"severity", args.Severity},
	} {
		if filter.value != "" {
			query.Set(filter.param, filter.value)
		}
	}
	return query, nil
}

// decodeMCPArguments decodes a tools/call arguments object: absent, null or
// {} all mean "no arguments"; anything else must be one JSON object whose
// fields the destination knows.
func decodeMCPArguments(toolName string, raw json.RawMessage, destination any) error {
	if !mcpFieldPresent(raw) {
		return nil
	}
	trimmed := bytes.TrimSpace(raw)
	decoder := json.NewDecoder(bytes.NewReader(trimmed))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(destination); err != nil {
		return fmt.Errorf("%s arguments must be an object of documented fields: %w", toolName, err)
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return fmt.Errorf("%s arguments must contain one JSON value", toolName)
	}
	return nil
}

// mcpFieldPresent reports whether a message field carries a value worth
// decoding: absent, null and empty all read as "not present".
func mcpFieldPresent(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null"))
}

// mcpRecorder captures one internal route reply so the MCP layer can hand the
// exact bytes to the caller. It implements only what the plain handlers use:
// Header, Write and WriteHeader.
type mcpRecorder struct {
	header http.Header
	status int
	body   strings.Builder
}

func (rec *mcpRecorder) Header() http.Header {
	if rec.header == nil {
		rec.header = http.Header{}
	}
	return rec.header
}

func (rec *mcpRecorder) Write(chunk []byte) (int, error) {
	if rec.status == 0 {
		rec.status = http.StatusOK
	}
	return rec.body.WriteString(string(chunk))
}

func (rec *mcpRecorder) WriteHeader(status int) {
	if rec.status == 0 {
		rec.status = status
	}
}

// writeMCPResult encodes one successful reply. The result types here are
// plain data, so an encode failure is a bug rather than a client error; it is
// logged and answered with an empty result instead of a broken envelope.
func (h *handler) writeMCPResult(w http.ResponseWriter, id json.RawMessage, result any) {
	encoded, err := json.Marshal(result)
	if err != nil {
		h.logger.Error("mcp result could not be encoded", "error_class", "internal", "error", err)
		encoded = []byte("{}")
	}
	h.writeMCP(w, mcpResponse{JSONRPC: "2.0", ID: id, Result: encoded})
}

func (h *handler) writeMCPError(w http.ResponseWriter, id json.RawMessage, code int, message string) {
	h.writeMCP(w, mcpResponse{JSONRPC: "2.0", ID: id, Error: &mcpError{Code: code, Message: message}})
}

// writeMCP sends one JSON-RPC reply. The HTTP status stays 200 for every
// in-protocol outcome -- errors travel in the body, per JSON-RPC -- because
// only transport-level problems (auth, size, method) speak in HTTP codes here.
func (h *handler) writeMCP(w http.ResponseWriter, response mcpResponse) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(response)
}
