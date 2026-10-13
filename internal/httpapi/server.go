package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"sync"
	"time"

	"github.com/google/uuid"

	"localirs/internal/auth"
	"localirs/internal/finding"
	"localirs/internal/sweep"
)

const maxWebhookBytes int64 = 64 * 1024

const (
	// defaultIngestTimeout bounds one webhook-triggered ingest. It is
	// deliberately independent of the HTTP request: Paimon's webhook client
	// gives up after 10s, and a large slow sweep can take longer than that to
	// persist. Cancelling the ingest when the client hangs up only guaranteed
	// that the same work was thrown away and redone on every retry.
	defaultIngestTimeout = 10 * time.Minute
	// defaultAckAfter is how long the handler waits for the ingest before
	// answering 202 and letting it finish in the background. It must stay
	// well under Paimon's 10s client timeout and the server's 10s
	// WriteTimeout. Ingests that finish inside it (every fast sweep) still
	// answer with their real outcome, so a quick failure such as the
	// database being down still returns 500 and Paimon still retries.
	defaultAckAfter = 3 * time.Second
)

type Dependencies struct {
	// Auth is reserved for operator-facing routes. It is deliberately separate
	// from the Paimon webhook credential and is not used by /healthz.
	Auth       auth.Validator
	ReaderAuth *auth.Validator // accepted only by GET /api/v1/findings and GET /api/v1/containers
	Sweeps     *sweep.Service
	Findings   finding.Repository
	// Containers serves GET /api/v1/containers; nil answers 500.
	Containers ContainerLister
	// Deliverer is the ordered synchronization path used in production. The
	// direct Sweeps fallback keeps this handler usable by phase-1a callers and
	// tests that do not need Paimon-wide recovery.
	Deliverer Deliverer
	// WebhookSecret is what an inbound Paimon delivery must present. Empty
	// means unauthenticated delivery is accepted, which Paimon supports on a
	// trusted network and which config validation already forced the operator
	// to choose deliberately rather than fall into.
	WebhookSecret string
	// SweepIntervals maps a sweep name to how often it should land. It drives
	// the staleness calculation, and its keys are the sweeps /healthz reports
	// on -- including ones that have never run.
	SweepIntervals map[string]time.Duration
	StaleFactor    int
	// SourceRuns reads Paimon's last scheduled run per sweep. When a sweep's
	// last dataset is past its stale deadline but Paimon's last run of it
	// ended "unchanged" (the payload equalled the last stored dataset, so no
	// new dataset was stored), the sweep is fresh as of that run. Nil, or an
	// error, leaves the verdict on the last dataset alone.
	SourceRuns SourceRunReader
	// IngestTimeout bounds a webhook-triggered ingest; zero means
	// defaultIngestTimeout. AckAfter is how long the handler waits for that
	// ingest before answering 202; zero means defaultAckAfter.
	IngestTimeout time.Duration
	AckAfter      time.Duration
	Now           func() time.Time
	Logger        *slog.Logger
}

// SourceRun is Paimon's last scheduled collection of a sweep's source.
type SourceRun struct {
	At     time.Time
	Status string
}

type SourceRunReader interface {
	// LastSourceRun returns false when the sweep has no bound source or the
	// source has not run yet.
	LastSourceRun(ctx context.Context, sweepName string) (SourceRun, bool, error)
}

// sourceRunTimeout bounds the Paimon lookup /healthz makes for a sweep that
// looks stale, so a slow Paimon cannot hang the health check.
const sourceRunTimeout = 2 * time.Second

type Deliverer interface {
	Deliver(context.Context, uuid.UUID) (sweep.Record, error)
}

type handler struct {
	deps   Dependencies
	logger *slog.Logger
	mux    *http.ServeMux
	// webhookAuth is built once at construction rather than per request.
	// present is false when no secret is configured, which is the supported
	// unauthenticated mode rather than an unset field to test for.
	webhookAuth    auth.Validator
	webhookAuthSet bool

	// inFlight holds the datasets whose ingest is still running. A
	// redelivery of one of them (Paimon retrying after its client timed out)
	// is acknowledged without starting a second ingest. Ingests of different
	// datasets are serialized by the Deliverer itself, which also skips a
	// dataset whose processing marker is already committed.
	inFlightMu sync.Mutex
	inFlight   map[uuid.UUID]struct{}
}

func NewHandler(deps Dependencies) http.Handler {
	logger := deps.Logger
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if deps.Now == nil {
		deps.Now = time.Now
	}

	if deps.IngestTimeout <= 0 {
		deps.IngestTimeout = defaultIngestTimeout
	}
	if deps.AckAfter <= 0 {
		deps.AckAfter = defaultAckAfter
	}

	h := &handler{deps: deps, logger: logger, mux: http.NewServeMux(), inFlight: make(map[uuid.UUID]struct{})}
	if deps.WebhookSecret != "" {
		// A configured secret that cannot build a validator is a startup
		// problem, not a per-request one; config validation already rejected
		// a blank secret, so this cannot fail in practice.
		validator, err := auth.New(deps.WebhookSecret)
		if err == nil {
			h.webhookAuth, h.webhookAuthSet = validator, true
		}
	}
	h.mux.HandleFunc("POST /webhooks/paimon", h.handlePaimonWebhook)
	h.mux.HandleFunc("GET /healthz", h.handleHealthz)
	h.registerFindingRoutes()
	h.mux.HandleFunc("GET /api/v1/containers", h.handleContainersList)
	return h
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.mux.ServeHTTP(w, r)
}

type paimonDelivery struct {
	Event     string `json:"event"`
	DatasetID string `json:"dataset_id"`
	Status    string `json:"status"`
}

// handlePaimonWebhook receives a subscription delivery and ingests the dataset
// it names.
//
// It is authenticated by the webhook secret rather than the service's own
// bearer token: Paimon holds only the secret, and the two credentials answer
// different questions -- one is "is this Paimon", the other is "is this the
// operator".
func (h *handler) handlePaimonWebhook(w http.ResponseWriter, r *http.Request) {
	if h.webhookAuthSet && !h.webhookAuth.ValidAuthorizationHeader(r.Header.Get("Authorization")) {
		h.logger.Warn("webhook rejected", "error_class", "unauthorized")
		w.WriteHeader(http.StatusUnauthorized)
		return
	}

	var delivery paimonDelivery
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxWebhookBytes)).Decode(&delivery); err != nil {
		h.logger.Warn("webhook rejected", "error_class", "malformed_body", "error", err)
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	// Paimon's event vocabulary is closed today but may grow. An unrecognized
	// event is not an error -- refusing it would make a future Paimon look
	// broken -- but it must not be silently treated as one we understand
	// either, so it is logged and acknowledged without ingesting.
	if delivery.Event != "dataset.discovered" {
		h.logger.Info("webhook ignored", "error_class", "unknown_event", "event", delivery.Event)
		w.WriteHeader(http.StatusAccepted)
		return
	}

	datasetID, err := uuid.Parse(delivery.DatasetID)
	if err != nil {
		h.logger.Warn("webhook rejected", "error_class", "malformed_dataset_id")
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	// A "failed" status is ingested exactly like "complete". LocalIRS parses
	// the raw bytes itself and never reads Paimon's discovered structure, so a
	// discovery failure says nothing about whether the sweep document is
	// readable -- skipping it would blind the audit for no reason.
	done, started := h.startIngest(r.Context(), datasetID)
	if !started {
		h.logger.Info("webhook duplicate", "dataset_id", datasetID, "detail", "ingest already in progress")
		w.WriteHeader(http.StatusAccepted)
		return
	}

	timer := time.NewTimer(h.deps.AckAfter)
	defer timer.Stop()
	select {
	case result := <-done:
		w.WriteHeader(ingestStatus(result.err))
	case <-timer.C:
		// The ingest keeps running on its own context. Its outcome is logged
		// when it finishes; a failure is recovered by the next delivery for
		// the same source or by startup catch-up, because the processing
		// marker commits in the same transaction as the findings.
		h.logger.Info("webhook acknowledged", "dataset_id", datasetID, "detail", "ingest continuing in background")
		w.WriteHeader(http.StatusAccepted)
	}
}

type ingestResult struct {
	record sweep.Record
	err    error
}

// startIngest runs one dataset's ingest on a context detached from the
// request, so a client that hangs up cannot cancel it. It reports false when
// that dataset's ingest is already running.
func (h *handler) startIngest(requestCtx context.Context, datasetID uuid.UUID) (<-chan ingestResult, bool) {
	h.inFlightMu.Lock()
	if _, busy := h.inFlight[datasetID]; busy {
		h.inFlightMu.Unlock()
		return nil, false
	}
	h.inFlight[datasetID] = struct{}{}
	h.inFlightMu.Unlock()

	ctx, cancel := context.WithTimeout(context.WithoutCancel(requestCtx), h.deps.IngestTimeout)
	done := make(chan ingestResult, 1)
	go func() {
		defer cancel()
		defer func() {
			h.inFlightMu.Lock()
			delete(h.inFlight, datasetID)
			h.inFlightMu.Unlock()
		}()
		started := h.deps.Now()
		var result ingestResult
		if h.deps.Deliverer != nil {
			result.record, result.err = h.deps.Deliverer.Deliver(ctx, datasetID)
		} else {
			result.record, result.err = h.deps.Sweeps.Ingest(ctx, datasetID)
		}
		h.logIngest(datasetID, result, h.deps.Now().Sub(started))
		done <- result
	}()
	return done, true
}

func (h *handler) logIngest(datasetID uuid.UUID, result ingestResult, took time.Duration) {
	switch {
	case result.err == nil:
		h.logger.Info("sweep ingested", "dataset_id", datasetID, "sweep", result.record.Sweep, "outcome", result.record.Outcome, "hosts", len(result.record.Hosts), "duration", took)
	case errors.Is(result.err, sweep.ErrInvalidPayload):
		h.logger.Error("sweep invalid", "error_class", "invalid_payload", "dataset_id", datasetID, "error", result.err)
	default:
		h.logger.Error("sweep ingestion failed", "error_class", "ingestion", "dataset_id", datasetID, "duration", took, "error", result.err)
	}
}

func ingestStatus(err error) int {
	switch {
	case err == nil:
		return http.StatusNoContent
	case errors.Is(err, sweep.ErrInvalidPayload):
		// The sweep was recorded as invalid, so the failure is durable. 204
		// rather than 500: Paimon did its job, and retrying the delivery would
		// not make an unparseable payload parse.
		return http.StatusNoContent
	default:
		return http.StatusInternalServerError
	}
}

type sweepHealth struct {
	Sweep          string     `json:"sweep"`
	LastReceivedAt *time.Time `json:"last_received_at"`
	// LastUnchangedRunAt is set when the sweep is fresh only because Paimon's
	// last run of it was "unchanged" (deduplicated, no new dataset).
	LastUnchangedRunAt *time.Time `json:"last_unchanged_run_at,omitempty"`
	Stale              bool       `json:"stale"`
}

type healthResponse struct {
	Status string        `json:"status"`
	Sweeps []sweepHealth `json:"sweeps"`
}

// handleHealthz reports per-sweep staleness.
//
// It requires no bearer token on purpose. This is the endpoint an operator or
// a process supervisor reaches for when something is already wrong, and gating
// it behind a credential that may itself be the thing misconfigured would make
// it useless exactly when it is needed. It exposes no fleet data -- only
// whether sweeps are arriving.
func (h *handler) handleHealthz(w http.ResponseWriter, r *http.Request) {
	now := h.deps.Now().UTC()
	response := healthResponse{Status: "ok", Sweeps: make([]sweepHealth, 0, len(h.deps.SweepIntervals))}

	names := make([]string, 0, len(h.deps.SweepIntervals))
	for name := range h.deps.SweepIntervals {
		names = append(names, name)
	}
	sort.Strings(names)

	for _, name := range names {
		item := sweepHealth{Sweep: name}
		receivedAt, ever, err := h.deps.Sweeps.LastReceivedAt(r.Context(), name)
		if err != nil {
			h.logger.Error("health check failed", "error_class", "persistence", "sweep", name, "error", err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if ever {
			stamp := receivedAt
			item.LastReceivedAt = &stamp
			window := h.deps.SweepIntervals[name] * time.Duration(h.deps.StaleFactor)
			item.Stale = now.After(receivedAt.Add(window))
			if item.Stale {
				if runAt, ok := h.lastUnchangedRun(r.Context(), name, receivedAt); ok && !now.After(runAt.Add(window)) {
					stamp := runAt
					item.LastUnchangedRunAt = &stamp
					item.Stale = false
				}
			}
		} else {
			// Never having run is the most important staleness there is.
			// Reporting it as healthy would be precisely the silent failure
			// this service exists to prevent.
			item.Stale = true
		}
		if item.Stale {
			response.Status = "degraded"
		}
		response.Sweeps = append(response.Sweeps, item)
	}

	// 200 even when degraded: the body carries the verdict, and a non-200
	// would make a supervisor restart a service whose only problem is that
	// something upstream stopped feeding it.
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(response)
}

// lastUnchangedRun returns when Paimon last ran the sweep's source, if that
// run ended "unchanged" after the last dataset LocalIRS received. Only
// "unchanged" counts: an "ok" run stored a dataset, and LocalIRS is fresh for
// it only once it has ingested that dataset, which receivedAt already shows.
func (h *handler) lastUnchangedRun(ctx context.Context, name string, receivedAt time.Time) (time.Time, bool) {
	if h.deps.SourceRuns == nil {
		return time.Time{}, false
	}
	ctx, cancel := context.WithTimeout(ctx, sourceRunTimeout)
	defer cancel()
	run, ok, err := h.deps.SourceRuns.LastSourceRun(ctx, name)
	if err != nil {
		h.logger.Warn("health check could not read Paimon source run", "error_class", "upstream", "sweep", name, "error", err)
		return time.Time{}, false
	}
	if !ok || run.Status != "unchanged" || !run.At.After(receivedAt) {
		return time.Time{}, false
	}
	return run.At.UTC(), true
}
