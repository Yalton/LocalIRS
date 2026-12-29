package httpapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"localirs/internal/finding"
)

const (
	maxOperatorBodyBytes int64 = 16 * 1024
	maxFindingsPageLimit       = 1000
)

type findingResponse struct {
	FindingID         string          `json:"finding_id"`
	HostID            uuid.UUID       `json:"host_id"`
	Host              string          `json:"host"`
	Check             string          `json:"check"`
	Subject           string          `json:"subject"`
	Severity          string          `json:"severity"`
	Status            string          `json:"status"`
	FirstSeen         time.Time       `json:"first_seen"`
	EpisodeStartedAt  time.Time       `json:"episode_started_at"`
	AlertStateEventID int64           `json:"alert_state_event_id"`
	LastSeen          time.Time       `json:"last_seen"`
	ResolvedAt        *time.Time      `json:"resolved_at"`
	Evidence          json.RawMessage `json:"evidence"`
	DatasetID         uuid.UUID       `json:"dataset_id"`
	AckNote           string          `json:"ack_note,omitempty"`
	SuppressUntil     *time.Time      `json:"suppress_until,omitempty"`
}

// findingsPageResponse is the paged list shape, returned only when the client
// asks for a limit; without one the list stays a bare array for old clients.
type findingsPageResponse struct {
	Items      []findingResponse `json:"items"`
	Total      int               `json:"total"`
	NextCursor *string           `json:"next_cursor"`
	AsOf       time.Time         `json:"as_of"`
}

type ackRequest struct {
	Note string `json:"note"`
}

type suppressRequest struct {
	Until *time.Time `json:"until"`
	Note  string     `json:"note"`
}

type suppressionRequest struct {
	Host           string     `json:"host"`
	Check          string     `json:"check"`
	Subject        string     `json:"subject"`
	HostPattern    string     `json:"host_pattern"`
	CheckPattern   string     `json:"check_pattern"`
	SubjectPattern string     `json:"subject_pattern"`
	Until          *time.Time `json:"until"`
	Note           string     `json:"note"`
}

type suppressionResponse struct {
	ID             uuid.UUID  `json:"id"`
	HostPattern    string     `json:"host_pattern"`
	CheckPattern   string     `json:"check_pattern"`
	SubjectPattern string     `json:"subject_pattern"`
	ExpiresAt      *time.Time `json:"expires_at,omitempty"`
	Note           string     `json:"note"`
	CreatedAt      time.Time  `json:"created_at"`
}

func (h *handler) registerFindingRoutes() {
	h.mux.HandleFunc("GET /api/v1/findings", h.handleFindingsList)
	h.mux.HandleFunc("GET /api/v1/reports/images", h.handleImageReport)
	h.mux.HandleFunc("POST /api/v1/findings/{id}/ack", h.handleFindingAck)
	h.mux.HandleFunc("POST /api/v1/findings/{id}/suppress", h.handleFindingSuppress)
	h.mux.HandleFunc("GET /api/v1/suppressions", h.handleSuppressionsList)
	h.mux.HandleFunc("POST /api/v1/suppressions", h.handleSuppressionCreate)
	h.mux.HandleFunc("DELETE /api/v1/suppressions/{id}", h.handleSuppressionDelete)
}

func (h *handler) operatorAuthorized(w http.ResponseWriter, r *http.Request) bool {
	if h.deps.Auth.ValidAuthorizationHeader(r.Header.Get("Authorization")) {
		return true
	}
	h.logger.Warn("operator request rejected", "error_class", "unauthorized", "path", r.URL.Path)
	w.WriteHeader(http.StatusUnauthorized)
	return false
}

// readerAuthorized admits the operator token or the read-only reader token,
// answering 401 itself when neither matches.
func (h *handler) readerAuthorized(w http.ResponseWriter, r *http.Request) bool {
	header := r.Header.Get("Authorization")
	if h.deps.Auth.ValidAuthorizationHeader(header) ||
		(h.deps.ReaderAuth != nil && h.deps.ReaderAuth.ValidAuthorizationHeader(header)) {
		return true
	}
	w.WriteHeader(http.StatusUnauthorized)
	return false
}

func (h *handler) handleFindingsList(w http.ResponseWriter, r *http.Request) {
	if !h.readerAuthorized(w, r) {
		return
	}
	if h.deps.Findings == nil {
		h.writeRepositoryFailure(w, "findings repository is not configured", nil)
		return
	}
	values := r.URL.Query()
	limit, after, err := parsePagination(values.Get("limit"), values.Get("cursor"))
	if err != nil {
		h.writeInvalidOperatorInput(w, err)
		return
	}
	query := finding.Query{
		Host: values.Get("host"), Check: values.Get("check"),
		Status: values.Get("status"), Severity: values.Get("severity"),
	}
	now := h.deps.Now().UTC()
	items, err := h.deps.Findings.ListFindings(r.Context(), query, now)
	if err != nil {
		h.writeRepositoryFailure(w, "list findings", err)
		return
	}
	if limit == 0 {
		writeJSON(w, http.StatusOK, toFindingResponses(items, now))
		return
	}
	page, next := finding.Page(items, after, limit)
	response := findingsPageResponse{Items: toFindingResponses(page, now), Total: len(items), AsOf: now}
	if next != nil {
		encoded := next.Encode()
		response.NextCursor = &encoded
	}
	writeJSON(w, http.StatusOK, response)
}

// parsePagination reads the optional limit and cursor. A zero limit means
// the caller did not ask for pages; a cursor without a limit is an error.
func parsePagination(limitValue, cursorValue string) (int, *finding.Cursor, error) {
	if limitValue == "" {
		if cursorValue != "" {
			return 0, nil, errors.New("cursor requires limit")
		}
		return 0, nil, nil
	}
	limit, err := strconv.Atoi(limitValue)
	if err != nil || limit < 1 || limit > maxFindingsPageLimit {
		return 0, nil, fmt.Errorf("limit must be between 1 and %d", maxFindingsPageLimit)
	}
	if cursorValue == "" {
		return limit, nil, nil
	}
	cursor, err := finding.ParseCursor(cursorValue)
	if err != nil {
		return 0, nil, err
	}
	return limit, &cursor, nil
}

func toFindingResponses(items []finding.Finding, now time.Time) []findingResponse {
	response := make([]findingResponse, 0, len(items))
	for _, item := range items {
		response = append(response, toFindingResponse(item, now))
	}
	return response
}

func toFindingResponse(item finding.Finding, now time.Time) findingResponse {
	return findingResponse{
		FindingID: item.FindingID, HostID: item.HostID, Host: item.HostName,
		Check: item.Check, Subject: item.Subject, Severity: item.Severity,
		Status: item.EffectiveStatus(now), FirstSeen: item.FirstSeen, EpisodeStartedAt: item.EpisodeStartedAt, AlertStateEventID: item.AlertStateEventID, LastSeen: item.LastSeen,
		ResolvedAt: item.ResolvedAt, Evidence: item.Evidence, DatasetID: item.DatasetID,
		AckNote: item.AckNote, SuppressUntil: item.SuppressUntil,
	}
}

func (h *handler) handleFindingAck(w http.ResponseWriter, r *http.Request) {
	if !h.operatorAuthorized(w, r) {
		return
	}
	if h.deps.Findings == nil {
		h.writeRepositoryFailure(w, "findings repository is not configured", nil)
		return
	}
	var request ackRequest
	if err := decodeOperatorJSON(w, r, &request); err != nil {
		h.writeMalformedOperatorBody(w, err)
		return
	}
	if err := h.deps.Findings.Ack(r.Context(), r.PathValue("id"), request.Note, h.deps.Now().UTC()); err != nil {
		h.writeRepositoryFailure(w, "ack finding", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *handler) handleFindingSuppress(w http.ResponseWriter, r *http.Request) {
	if !h.operatorAuthorized(w, r) {
		return
	}
	if h.deps.Findings == nil {
		h.writeRepositoryFailure(w, "findings repository is not configured", nil)
		return
	}
	var request suppressRequest
	if err := decodeOperatorJSON(w, r, &request); err != nil {
		h.writeMalformedOperatorBody(w, err)
		return
	}
	now := h.deps.Now().UTC()
	if request.Until == nil {
		until := now.Add(24 * time.Hour)
		request.Until = &until
	}
	if err := h.deps.Findings.Suppress(r.Context(), r.PathValue("id"), request.Until, request.Note, now); err != nil {
		h.writeRepositoryFailure(w, "suppress finding", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleSuppressionsList serves the suppression rules. Like the findings and
// containers lists it accepts the reader token: knowing what is suppressed is
// reading, and only the mutating routes stay operator-only.
func (h *handler) handleSuppressionsList(w http.ResponseWriter, r *http.Request) {
	if !h.readerAuthorized(w, r) {
		return
	}
	if h.deps.Findings == nil {
		h.writeRepositoryFailure(w, "findings repository is not configured", nil)
		return
	}
	items, err := h.deps.Findings.ListSuppressions(r.Context())
	if err != nil {
		h.writeRepositoryFailure(w, "list suppressions", err)
		return
	}
	response := make([]suppressionResponse, 0, len(items))
	for _, item := range items {
		response = append(response, toSuppressionResponse(item))
	}
	writeJSON(w, http.StatusOK, response)
}

func (h *handler) handleSuppressionCreate(w http.ResponseWriter, r *http.Request) {
	if !h.operatorAuthorized(w, r) {
		return
	}
	if h.deps.Findings == nil {
		h.writeRepositoryFailure(w, "findings repository is not configured", nil)
		return
	}
	var request suppressionRequest
	if err := decodeOperatorJSON(w, r, &request); err != nil {
		h.writeMalformedOperatorBody(w, err)
		return
	}
	hostPattern, err := selectPattern(request.Host, request.HostPattern, "host")
	if err != nil {
		h.writeInvalidOperatorInput(w, err)
		return
	}
	checkPattern, err := selectPattern(request.Check, request.CheckPattern, "check")
	if err != nil {
		h.writeInvalidOperatorInput(w, err)
		return
	}
	subjectPattern, err := selectPattern(request.Subject, request.SubjectPattern, "subject")
	if err != nil {
		h.writeInvalidOperatorInput(w, err)
		return
	}
	item, err := h.deps.Findings.CreateSuppression(r.Context(), finding.SuppressionInput{
		HostPattern: hostPattern, CheckPattern: checkPattern, SubjectPattern: subjectPattern,
		ExpiresAt: request.Until, Note: request.Note,
	}, h.deps.Now().UTC())
	if err != nil {
		h.writeRepositoryFailure(w, "create suppression", err)
		return
	}
	writeJSON(w, http.StatusCreated, toSuppressionResponse(item))
}

func selectPattern(short, long, name string) (string, error) {
	short, long = strings.TrimSpace(short), strings.TrimSpace(long)
	if short != "" && long != "" && short != long {
		return "", fmt.Errorf("%s and %s_pattern disagree", name, name)
	}
	if short != "" {
		return short, nil
	}
	return long, nil
}

func toSuppressionResponse(item finding.Suppression) suppressionResponse {
	return suppressionResponse{
		ID: item.ID, HostPattern: item.HostPattern, CheckPattern: item.CheckPattern,
		SubjectPattern: item.SubjectPattern, ExpiresAt: item.ExpiresAt, Note: item.Note, CreatedAt: item.CreatedAt,
	}
}

func (h *handler) handleSuppressionDelete(w http.ResponseWriter, r *http.Request) {
	if !h.operatorAuthorized(w, r) {
		return
	}
	if h.deps.Findings == nil {
		h.writeRepositoryFailure(w, "findings repository is not configured", nil)
		return
	}
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		h.writeInvalidOperatorInput(w, errors.New("suppression id must be a UUID"))
		return
	}
	if err := h.deps.Findings.DeleteSuppression(r.Context(), id); err != nil {
		h.writeRepositoryFailure(w, "delete suppression", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func decodeOperatorJSON(w http.ResponseWriter, r *http.Request, destination any) error {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxOperatorBodyBytes))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(destination); err != nil {
		return err
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return errors.New("request body must contain one JSON value")
		}
		return err
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func (h *handler) writeMalformedOperatorBody(w http.ResponseWriter, err error) {
	h.logger.Warn("operator request rejected", "error_class", "malformed_body", "error", err)
	h.writeError(w, http.StatusBadRequest, "malformed request body")
}

func (h *handler) writeInvalidOperatorInput(w http.ResponseWriter, err error) {
	h.logger.Warn("operator request rejected", "error_class", "invalid_input", "error", err)
	h.writeError(w, http.StatusBadRequest, "invalid request")
}

func (h *handler) writeRepositoryFailure(w http.ResponseWriter, operation string, err error) {
	if errors.Is(err, finding.ErrNotFound) {
		h.writeError(w, http.StatusNotFound, "not found")
		return
	}
	if errors.Is(err, finding.ErrInvalidInput) {
		h.writeError(w, http.StatusBadRequest, "invalid request")
		return
	}
	if err == nil {
		h.logger.Error(operation, "error_class", "configuration")
	} else {
		h.logger.Error(operation, "error_class", "persistence", "error", err)
	}
	h.writeError(w, http.StatusInternalServerError, "internal server error")
}

func (h *handler) writeError(w http.ResponseWriter, status int, message string) {
	http.Error(w, message, status)
}
