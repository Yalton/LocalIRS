// Command localirs runs the fleet audit service: it runs the Ansible sweeps
// on their schedules, stores what they report, and serves the findings API
// and a health endpoint, keeping the host registry in step with the Ansible
// inventory it is deployed alongside.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"localirs/internal/app"
	"localirs/internal/collect"
	"localirs/internal/httpapi"
	"localirs/internal/inventory"
	"localirs/internal/storage"
)

// shutdownTimeout bounds how long a drain waits for in-flight requests
// before the process exits anyway. An unbounded shutdown would let one stuck
// request -- most plausibly a slow database round trip -- turn an orderly
// restart into a hang a process supervisor eventually kills the hard way.
const shutdownTimeout = 10 * time.Second

func main() {
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))
	if err := run(logger); err != nil {
		// Nothing in this service is allowed to fail into silence, startup
		// included: an operator staring at a process that exited with no
		// explanation is the exact failure mode this codebase exists to
		// prevent in the fleet it audits.
		logger.Error("localirs exited", "error", err)
		os.Exit(1)
	}
}

func run(logger *slog.Logger) error {
	ctx := context.Background()

	cfg, err := app.LoadConfig()
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}

	pool, err := pgxpool.New(ctx, cfg.DatabaseURL)
	if err != nil {
		return fmt.Errorf("open database pool: %w", err)
	}
	defer pool.Close()

	if err := storage.ApplyMigrations(ctx, pool); err != nil {
		return fmt.Errorf("apply migrations: %w", err)
	}

	handler, services, err := app.NewHandlerAndServices(cfg, pool, logger)
	if err != nil {
		return fmt.Errorf("assemble services: %w", err)
	}

	inventoryData, err := os.ReadFile(cfg.InventoryPath)
	if err != nil {
		return fmt.Errorf("read inventory %s: %w", cfg.InventoryPath, err)
	}
	entries, err := inventory.Parse(inventoryData)
	if err != nil {
		return fmt.Errorf("parse inventory %s: %w", cfg.InventoryPath, err)
	}

	machines := make([]string, 0, len(entries))
	for _, entry := range entries {
		machines = append(machines, entry.Name)
	}
	// A service on a machine LocalIRS never looks at would be silently
	// unwatched, so it stops the start (and the installer rolls back).
	if err := services.Alerts.CheckMachines(machines); err != nil {
		return fmt.Errorf("alerts file %s: %w", cfg.AlertsPath, err)
	}

	// Inventory drift is an event an operator should see once, at the moment
	// it takes effect, not something they have to discover by diffing the
	// hosts table later.
	result, err := services.Hosts.Reconcile(ctx, entries)
	if err != nil {
		return fmt.Errorf("reconcile hosts: %w", err)
	}
	logger.Info("host registry reconciled", "added", result.Added, "seen", result.Seen, "removed", result.Removed)

	// Armed before the listener starts, not after: a signal delivered in the
	// gap between starting the server and registering the handler would
	// otherwise be missed entirely, turning a requested shutdown into a hang.
	stop, cancelStop := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
	defer cancelStop()

	// With no timeouts at all an idle or slow-writing connection holds a
	// goroutine and a listener slot open indefinitely: ReadHeaderTimeout
	// bounds how long a client gets to finish sending headers, ReadTimeout
	// bounds the whole request, and WriteTimeout bounds how long writing the
	// response may take.
	const (
		readHeaderTimeout = 5 * time.Second
		readTimeout       = 10 * time.Second
		writeTimeout      = 10 * time.Second
	)
	server := &http.Server{
		Addr:              cfg.HTTPAddr,
		Handler:           handler,
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       readTimeout,
		WriteTimeout:      writeTimeout,
	}
	serveErrors := make(chan error, 1)
	go func() {
		logger.Info("localirs listening", "addr", cfg.HTTPAddr)
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serveErrors <- err
			return
		}
		serveErrors <- nil
	}()

	// The watch route is also served on its own address, alone, so a watcher
	// on another machine can reach it while the findings stay on this one. A
	// port that cannot be opened is logged and does not stop the service: the
	// watcher then reports LocalIRS as unreachable, which is what it is.
	if services.Alerts.WatchAddress != "" {
		watchMux := http.NewServeMux()
		watchMux.Handle("GET "+httpapi.WatchPath, handler)
		watchServer := &http.Server{
			Addr: services.Alerts.WatchAddress, Handler: watchMux,
			ReadHeaderTimeout: readHeaderTimeout, ReadTimeout: readTimeout, WriteTimeout: writeTimeout,
		}
		defer watchServer.Close()
		go func() {
			logger.Info("watch route listening", "addr", services.Alerts.WatchAddress, "path", httpapi.WatchPath)
			if err := watchServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				logger.Error("watch route is not served", "addr", services.Alerts.WatchAddress, "error", err)
			}
		}()
	}

	// The sweeps run beside the listener, not before it: a slow sweep takes
	// up to half an hour, and the findings already stored are readable the
	// whole time. A sweep that fails is recorded and retried at its next
	// interval; it never stops the service.
	for _, spec := range app.SweepSpecs(cfg, services.Alerts.UnitsByMachine()) {
		logger.Info("sweep configured", "sweep", spec.Sweep, "interval", spec.Interval, "timeout", spec.Timeout)
	}
	if cfg.SweepRetention > 0 {
		logger.Info("sweep history retention configured", "retention", cfg.SweepRetention, "prune_interval", collect.DefaultPruneInterval)
	} else {
		logger.Info("sweep history pruning is off; sweeps, sweep_hosts and sweep_runs rows are kept for good")
	}
	schedulerCtx, cancelScheduler := context.WithCancel(stop)
	defer cancelScheduler()
	schedulerDone := make(chan struct{})
	go func() {
		defer close(schedulerDone)
		services.Scheduler.Run(schedulerCtx)
	}()
	// stopScheduler stops a running sweep command (SIGTERM, then SIGKILL
	// after the grace period) and waits for it, so no ansible-playbook
	// outlives the service. The pool is still open while it waits.
	stopScheduler := func() {
		cancelScheduler()
		<-schedulerDone
	}

	if cfg.Ntfy.Partial() {
		logger.Warn("ntfy notifier is off: LOCALIRS_NTFY_URL and LOCALIRS_NTFY_TOPIC must both be set")
	}
	if names := services.Alerts.ToAgent(); len(names) > 0 && !(cfg.Ntfy.Enabled() && cfg.Mail.Enabled()) {
		logger.Warn("messages to an agent are off: LOCALIRS_MAIL_URL, LOCALIRS_MAIL_MAILBOX and LOCALIRS_MAIL_TOKEN must be set, and the ntfy notifier must be on; the phone is told instead", "services", names)
	} else if cfg.Mail.Partial() {
		logger.Warn("messages to an agent are off: LOCALIRS_MAIL_URL, LOCALIRS_MAIL_MAILBOX and LOCALIRS_MAIL_TOKEN must all be set")
	}
	stopNotifier := func() {}
	if services.Notifier != nil {
		logger.Info("ntfy notifier configured", "url", cfg.Ntfy.URL, "topic", cfg.Ntfy.Topic, "checks", cfg.Ntfy.Checks, "interval", cfg.Ntfy.Interval, "cooldown", cfg.Ntfy.Cooldown)
		if cfg.Mail.Enabled() {
			logger.Info("messages to an agent configured", "url", cfg.Mail.URL, "mailbox", cfg.Mail.Mailbox, "services", services.Alerts.ToAgent())
		}
		notifierCtx, cancelNotifier := context.WithCancel(stop)
		notifierDone := make(chan struct{})
		go func() {
			defer close(notifierDone)
			services.Notifier.Run(notifierCtx)
		}()
		stopNotifier = func() {
			cancelNotifier()
			<-notifierDone
		}
	}
	defer stopNotifier()

	select {
	case err := <-serveErrors:
		stopScheduler()
		if err != nil {
			return fmt.Errorf("serve: %w", err)
		}
		return nil
	case <-stop.Done():
		logger.Info("localirs shutting down")
	}
	stopScheduler()

	shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancelShutdown()
	if err := server.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("shut down: %w", err)
	}

	// The listener goroutine's ListenAndServe returns http.ErrServerClosed
	// once Shutdown completes, which the goroutine already translated to a
	// nil send above; draining it here just avoids leaking the goroutine.
	<-serveErrors
	return nil
}
