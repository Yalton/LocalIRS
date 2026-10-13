package app

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"localirs/internal/auth"
	"localirs/internal/host"
	"localirs/internal/httpapi"
	"localirs/internal/paimon"
	"localirs/internal/rules"
	"localirs/internal/storage"
	"localirs/internal/sweep"
	localirssync "localirs/internal/sync"
)

// FastSweepInterval and SlowSweepInterval are the only two sweep cadences
// LocalIRS understands. They live here, in the one place both the health
// endpoint's staleness calculation and Paimon source registration (Task 9)
// read them from, so the schedule LocalIRS asks Paimon to run and the
// schedule LocalIRS expects to see cannot drift apart by one of them being
// edited without the other.
const (
	FastSweepInterval = 5 * time.Minute
	SlowSweepInterval = 24 * time.Hour
)

// SweepIntervals returns a fresh map on every call rather than exposing a
// shared package var: a caller mutating a returned map must not be able to
// change what a later caller -- possibly the health handler mid-request --
// sees.
func SweepIntervals() map[string]time.Duration {
	return map[string]time.Duration{
		"fast": FastSweepInterval,
		"slow": SlowSweepInterval,
	}
}

// Services exposes the assembled dependencies main needs beyond the HTTP
// handler: Hosts for the inventory reconcile and Paimon for bootstrap
// (Task 9), both the same instances the handler itself is wired to, so a
// reconcile or a bootstrap registration lands in the same registry and
// against the same Paimon client that requests will use.
type Services struct {
	Hosts  *host.Service
	Sweeps *sweep.Service
	Paimon *paimon.Client
	Sync   *localirssync.Service
}

type StartupSynchronizer interface {
	SetSourceIDs(map[string]uuid.UUID)
	CatchUp(context.Context) error
}

// PrepareStartupCatchUp binds the bootstrap source ids, runs startup
// recovery, and only then invokes startListener. main uses this seam so its
// ordering is unit-testable without spinning up a real listener.
func PrepareStartupCatchUp(ctx context.Context, sync StartupSynchronizer, sourceIDs map[string]uuid.UUID, startListener func() error) error {
	sync.SetSourceIDs(sourceIDs)
	if err := sync.CatchUp(ctx); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if startListener != nil {
		return startListener()
	}
	return nil
}

// NewHandlerAndServices assembles every LocalIRS dependency from config and a
// database pool: storage on the pool, the Paimon client, the host and sweep
// services on storage, and the HTTP handler on the services. main and tests
// both get one assembly path instead of two that could quietly diverge.
func NewHandlerAndServices(cfg Config, pool *pgxpool.Pool, logger *slog.Logger) (http.Handler, Services, error) {
	store := storage.NewPostgres(pool)
	paimonClient := paimon.NewClient(cfg.PaimonBaseURL, cfg.PaimonToken, nil)

	hostsSvc := host.NewService(store, nil, nil)
	rulesSvc := rules.NewService(store)
	sweepsSvc := sweep.NewService(paimonClient, store, store, nil, nil, logger).WithEvaluator(rulesSvc)
	syncSvc := localirssync.NewService(paimonClient, sweepsSvc, store, logger)

	// cfg.AuthToken is validated non-empty by LoadConfig, so this cannot fail
	// in practice; the error is still surfaced rather than ignored, since a
	// validator that silently no-ops would accept every request.
	validator, err := auth.New(cfg.AuthToken)
	if err != nil {
		return nil, Services{}, err
	}
	var reader *auth.Validator
	if cfg.ReadToken != "" {
		v, err := auth.New(cfg.ReadToken)
		if err != nil {
			return nil, Services{}, err
		}
		reader = &v
	}

	handler := httpapi.NewHandler(httpapi.Dependencies{
		Auth:           validator,
		ReaderAuth:     reader,
		Sweeps:         sweepsSvc,
		Findings:       store,
		Containers:     store,
		Deliverer:      syncSvc,
		WebhookSecret:  cfg.PaimonWebhookSecret,
		SweepIntervals: SweepIntervals(),
		StaleFactor:    cfg.SweepStaleFactor,
		SourceRuns:     paimonSourceRuns{client: paimonClient, sources: syncSvc},
		Logger:         logger,
	})

	return handler, Services{Hosts: hostsSvc, Sweeps: sweepsSvc, Paimon: paimonClient, Sync: syncSvc}, nil
}

// paimonSourceRuns answers /healthz's question "what did Paimon's last
// scheduled run of this sweep's source do?". The sweep-to-source binding is
// the one bootstrap gives sync.Service, set before the listener starts.
type paimonSourceRuns struct {
	client interface {
		GetSource(context.Context, uuid.UUID) (paimon.Source, error)
	}
	sources interface {
		SourceID(string) (uuid.UUID, bool)
	}
}

func (r paimonSourceRuns) LastSourceRun(ctx context.Context, sweepName string) (httpapi.SourceRun, bool, error) {
	id, ok := r.sources.SourceID(sweepName)
	if !ok {
		return httpapi.SourceRun{}, false, nil
	}
	source, err := r.client.GetSource(ctx, id)
	if err != nil {
		return httpapi.SourceRun{}, false, err
	}
	if source.LastRunAt == nil || source.LastStatus == nil {
		return httpapi.SourceRun{}, false, nil
	}
	return httpapi.SourceRun{At: *source.LastRunAt, Status: *source.LastStatus}, true, nil
}
