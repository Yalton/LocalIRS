package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"time"

	"github.com/google/uuid"

	"localirs/internal/auth"
	"localirs/internal/finding"
	"localirs/internal/sweep"
)

const maxWebhookBytes int64 = 64 * 1024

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
	Now            func() time.Time
	Logger         *slog.Logger
}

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
}

func NewHandler(deps Dependencies) http.Handler {
	logger := deps.Logger
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if deps.Now == nil {
		deps.Now = time.Now
	}

	h := &handler{deps: deps, logger: logger, mux: http.NewServeMux()}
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
	var record sweep.Record
	if h.deps.Deliverer != nil {
		record, err = h.deps.Deliverer.Deliver(r.Context(), datasetID)
	} else {
		record, err = h.deps.Sweeps.Ingest(r.Context(), datasetID)
	}
	switch {
	case err == nil:
		h.logger.Info("sweep ingested", "sweep", record.Sweep, "outcome", record.Outcome, "hosts", len(record.Hosts))
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, sweep.ErrInvalidPayload):
		// The sweep was recorded as invalid, so the failure is durable. 204
		// rather than 500: Paimon did its job, and retrying the delivery would
		// not make an unparseable payload parse.
		h.logger.Error("sweep invalid", "error_class", "invalid_payload", "dataset_id", datasetID, "error", err)
		w.WriteHeader(http.StatusNoContent)
	default:
		h.logger.Error("sweep ingestion failed", "error_class", "ingestion", "dataset_id", datasetID, "error", err)
		w.WriteHeader(http.StatusInternalServerError)
	}
}

type sweepHealth struct {
	Sweep          string     `json:"sweep"`
	LastReceivedAt *time.Time `json:"last_received_at"`
	Stale          bool       `json:"stale"`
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
			deadline := receivedAt.Add(h.deps.SweepIntervals[name] * time.Duration(h.deps.StaleFactor))
			item.Stale = now.After(deadline)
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
