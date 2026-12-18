package app

import (
	"log/slog"
	"net/http"

	"github.com/jackc/pgx/v5/pgxpool"

	"localirs/internal/auth"
	"localirs/internal/collect"
	"localirs/internal/host"
	"localirs/internal/httpapi"
	"localirs/internal/maintenance"
	"localirs/internal/notify"
	"localirs/internal/rules"
	"localirs/internal/storage"
	"localirs/internal/sweep"
)

// Services exposes the assembled dependencies main needs beyond the HTTP
// handler: Hosts for the inventory reconcile and Scheduler to run the
// sweeps, both wired to the same storage the handler reads.
type Services struct {
	Hosts     *host.Service
	Sweeps    *sweep.Service
	Scheduler *collect.Scheduler
	// Notifier is nil unless the ntfy settings are configured.
	Notifier *notify.Notifier
}

// SweepSpecs is the schedule the configuration asks for.
func SweepSpecs(cfg Config) []collect.Spec {
	return []collect.Spec{
		{Sweep: "fast", Command: cfg.FastSweep.Command, Interval: cfg.FastSweep.Interval, Timeout: cfg.FastSweep.Timeout},
		{Sweep: "slow", Command: cfg.SlowSweep.Command, Interval: cfg.SlowSweep.Interval, Timeout: cfg.SlowSweep.Timeout},
	}
}

// NewHandlerAndServices assembles every LocalIRS dependency from config and a
// database pool: storage on the pool, the host and sweep services on storage,
// the sweep scheduler on the sweep service, and the HTTP handler on the
// services. main and tests both get one assembly path instead of two that
// could quietly diverge.
func NewHandlerAndServices(cfg Config, pool *pgxpool.Pool, logger *slog.Logger) (http.Handler, Services, error) {
	store := storage.NewPostgres(pool)

	// Maintenance windows are read once at assembly: editing the file takes
	// effect on the next restart, the same as every other setting here.
	// A missing file keeps the feature off, and that verdict is logged so a
	// host that should suppress reboot noise cannot do so silently.
	windows, err := maintenance.LoadFile(cfg.MaintenancePath)
	if err != nil {
		return nil, Services{}, err
	}
	store.SetMaintenanceWindows(windows)
	if logger != nil {
		if windows.Empty() {
			logger.Warn("no maintenance windows configured", "path", cfg.MaintenancePath, "detail", "host_unreachable during scheduled maintenance reboots will page as critical")
		} else {
			logger.Info("maintenance windows configured", "path", cfg.MaintenancePath, "windows", windows.Count())
		}
	}

	hostsSvc := host.NewService(store, nil, nil)
	rulesSvc := rules.NewService(store)
	sweepsSvc := sweep.NewService(store, store, nil, nil, logger).WithEvaluator(rulesSvc)
	runner := collect.ExecRunner{MaxOutputBytes: cfg.SweepMaxOutputBytes}
	scheduler, err := collect.NewScheduler(SweepSpecs(cfg), runner, sweepsSvc, store, collect.Options{Logger: logger, Retention: cfg.SweepRetention})
	if err != nil {
		return nil, Services{}, err
	}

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
		Runs:           store,
		SweepIntervals: cfg.SweepIntervals(),
		StaleFactor:    cfg.SweepStaleFactor,
		Logger:         logger,
	})

	var notifier *notify.Notifier
	if cfg.Ntfy.Enabled() {
		notifier = notify.New(notify.Config{
			URL: cfg.Ntfy.URL, Topic: cfg.Ntfy.Topic, Token: cfg.Ntfy.Token,
			Checks: cfg.Ntfy.Checks, Interval: cfg.Ntfy.Interval, Cooldown: cfg.Ntfy.Cooldown,
		}, store, storage.NotifierWatermarkStore{P: store, Name: "ntfy"}, nil, logger)
	}
	return handler, Services{Hosts: hostsSvc, Sweeps: sweepsSvc, Scheduler: scheduler, Notifier: notifier}, nil
}
