package httpapi

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"time"

	"localirs/internal/auth"
	"localirs/internal/finding"
	"localirs/internal/sweep"
)

type Dependencies struct {
	// Auth is reserved for operator-facing routes and is not used by /healthz.
	Auth       auth.Validator
	ReaderAuth *auth.Validator // accepted by the read routes -- GET /api/v1/findings, GET /api/v1/containers, GET /api/v1/suppressions -- and by POST /mcp
	Sweeps     *sweep.Service
	Findings   finding.Repository
	// Containers serves GET /api/v1/containers; nil answers 500.
	Containers ContainerLister
	// SweepIntervals maps a sweep name to how often it should land. It drives
	// the staleness calculation, and its keys are the sweeps /healthz reports
	// on -- including ones that have never run.
	SweepIntervals map[string]time.Duration
	StaleFactor    int
	// Runs reads how each sweep's last command run ended, for /healthz. Nil
	// leaves that out of the reply.
	Runs RunReader
	// PhoneLastOK is when phone alerts last worked, for /healthz/watch. Nil
	// means they are not configured.
	PhoneLastOK func() time.Time
	Now         func() time.Time
	Logger      *slog.Logger
}

// RunReader is the part of storage /healthz uses to show a sweep's last run.
type RunReader interface {
	LastRun(ctx context.Context, sweepName string) (sweep.RunRecord, bool, error)
}

type handler struct {
	deps   Dependencies
	logger *slog.Logger
	mux    *http.ServeMux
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
	h.mux.HandleFunc("GET /healthz", h.handleHealthz)
	h.mux.HandleFunc("GET "+WatchPath, h.handleWatch)
	h.registerFindingRoutes()
	h.mux.HandleFunc("GET /api/v1/containers", h.handleContainersList)
	// The MCP endpoint is the read-only skin on the routes above; see mcp.go.
	h.mux.HandleFunc("POST /mcp", h.handleMCP)
	return h
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.mux.ServeHTTP(w, r)
}

// sweepRun is how a sweep's last command run ended. It carries no error
// text: /healthz is unauthenticated, and a failed command's stderr is not
// something to hand to anyone who can reach the port. The text is in the
// service log and in sweep_runs.error.
type sweepRun struct {
	StartedAt  time.Time `json:"started_at"`
	FinishedAt time.Time `json:"finished_at"`
	Status     string    `json:"status"`
}

type sweepHealth struct {
	Sweep          string     `json:"sweep"`
	LastReceivedAt *time.Time `json:"last_received_at"`
	// LastRun is the sweep command's most recent run: ok, invalid, failed or
	// timeout. A sweep that is stale because its command keeps failing shows
	// that here.
	LastRun *sweepRun `json:"last_run,omitempty"`
	Stale   bool      `json:"stale"`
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
	response := healthResponse{Status: "ok"}
	var err error
	if response.Sweeps, err = h.sweepHealth(r.Context()); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	for _, item := range response.Sweeps {
		if item.Stale {
			response.Status = "degraded"
		}
	}

	// 200 even when degraded: the body carries the verdict, and a non-200
	// would make a supervisor restart a service whose only problem is that
	// its sweep command is failing.
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(response)
}

// sweepHealth reads how fresh each configured sweep is.
func (h *handler) sweepHealth(ctx context.Context) ([]sweepHealth, error) {
	now := h.deps.Now().UTC()
	items := make([]sweepHealth, 0, len(h.deps.SweepIntervals))
	names := make([]string, 0, len(h.deps.SweepIntervals))
	for name := range h.deps.SweepIntervals {
		names = append(names, name)
	}
	sort.Strings(names)

	for _, name := range names {
		item := sweepHealth{Sweep: name}
		receivedAt, ever, err := h.deps.Sweeps.LastReceivedAt(ctx, name)
		if err != nil {
			h.logger.Error("health check failed", "error_class", "persistence", "sweep", name, "error", err)
			return nil, err
		}
		if ever {
			stamp := receivedAt
			item.LastReceivedAt = &stamp
			window := h.deps.SweepIntervals[name] * time.Duration(h.deps.StaleFactor)
			item.Stale = now.After(receivedAt.Add(window))
		} else {
			// Never having run is the most important staleness there is.
			// Reporting it as healthy would be precisely the silent failure
			// this service exists to prevent.
			item.Stale = true
		}
		item.LastRun = h.lastRun(ctx, name)
		items = append(items, item)
	}
	return items, nil
}

// lastRun reads the sweep's last command run. A read failure is logged and
// the field left out: the staleness verdict above does not depend on it.
func (h *handler) lastRun(ctx context.Context, name string) *sweepRun {
	if h.deps.Runs == nil {
		return nil
	}
	run, ok, err := h.deps.Runs.LastRun(ctx, name)
	if err != nil {
		h.logger.Warn("health check could not read the last sweep run", "error_class", "persistence", "sweep", name, "error", err)
		return nil
	}
	if !ok {
		return nil
	}
	return &sweepRun{StartedAt: run.StartedAt.UTC(), FinishedAt: run.FinishedAt.UTC(), Status: run.Status}
}
