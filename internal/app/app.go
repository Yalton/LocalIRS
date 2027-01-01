package app

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"localirs/internal/alerts"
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
	// Alerts is the alerts file as read at startup.
	Alerts alerts.Config
}

// WatchedUnitsEnv tells the fast sweep's command which systemd units to look
// at: a JSON object from machine to unit names.
const WatchedUnitsEnv = "LOCALIRS_WATCHED_UNITS"

// SweepSpecs is the schedule the configuration asks for. units are the
// systemd units the fast sweep looks at, by machine.
func SweepSpecs(cfg Config, units map[string][]string) []collect.Spec {
	var fastEnv []string
	if len(units) > 0 {
		// A map of strings always encodes.
		encoded, _ := json.Marshal(units)
		fastEnv = []string{WatchedUnitsEnv + "=" + string(encoded)}
	}
	return []collect.Spec{
		{Sweep: "fast", Command: cfg.FastSweep.Command, Interval: cfg.FastSweep.Interval, Timeout: cfg.FastSweep.Timeout, Env: fastEnv},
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

	alertsCfg, found, err := alerts.LoadFile(cfg.AlertsPath)
	if err != nil {
		return nil, Services{}, err
	}
	if logger != nil {
		if !found {
			logger.Warn("no alerts file", "path", cfg.AlertsPath, "detail", "no service is watched by name")
		} else {
			logger.Info("alerts file read", "path", cfg.AlertsPath, "services_on", len(alertsCfg.On()), "services_off", len(alertsCfg.Services)-len(alertsCfg.On()), "wait", alertsCfg.Wait)
		}
	}

	hostsSvc := host.NewService(store, nil, nil)
	rulesSvc := rules.NewService(store).WithServices(alertsCfg.On()).WithStopped(alertsCfg.Stopped)
	sweepsSvc := sweep.NewService(store, store, nil, nil, logger).WithEvaluator(rulesSvc)
	runner := collect.ExecRunner{MaxOutputBytes: cfg.SweepMaxOutputBytes}
	scheduler, err := collect.NewScheduler(SweepSpecs(cfg, alertsCfg.UnitsByMachine()), runner, sweepsSvc, store, collect.Options{Logger: logger, Retention: cfg.SweepRetention})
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

	var notifier *notify.Notifier
	var phoneLastOK func() time.Time
	if cfg.Ntfy.Enabled() {
		phone := notify.Channel{
			Sender: notify.Ntfy{URL: cfg.Ntfy.URL, Topic: cfg.Ntfy.Topic, Token: cfg.Ntfy.Token},
			Store:  storage.NotifierStore{P: store, Name: "ntfy"},
		}
		var agent *notify.Channel
		if cfg.Mail.Enabled() {
			agent = &notify.Channel{
				Sender: notify.VapulaMail{URL: cfg.Mail.URL, Mailbox: cfg.Mail.Mailbox, Token: cfg.Mail.Token},
				Store:  storage.NotifierStore{P: store, Name: "mail"},
			}
		}
		notifier = notify.New(notify.Config{
			Checks: cfg.Ntfy.Checks, Interval: cfg.Ntfy.Interval, Cooldown: cfg.Ntfy.Cooldown, Alerts: alertsCfg,
		}, phone, agent, logger)
		phoneLastOK = notifier.LastOK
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
		PhoneLastOK:    phoneLastOK,
		Logger:         logger,
	})

	return handler, Services{Hosts: hostsSvc, Sweeps: sweepsSvc, Scheduler: scheduler, Notifier: notifier, Alerts: alertsCfg}, nil
}
