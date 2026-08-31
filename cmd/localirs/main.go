// Command localirs runs the fleet audit service: it serves the Paimon
// webhook and a health endpoint, keeping the host registry in step with the
// Ansible inventory it is deployed alongside.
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
	"localirs/internal/bootstrap"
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

	// Inventory drift is an event an operator should see once, at the moment
	// it takes effect, not something they have to discover by diffing the
	// hosts table later.
	result, err := services.Hosts.Reconcile(ctx, entries)
	if err != nil {
		return fmt.Errorf("reconcile hosts: %w", err)
	}
	logger.Info("host registry reconciled", "added", result.Added, "seen", result.Seen, "removed", result.Removed)

	// A bootstrap failure is fatal, not logged-and-continued: a service that
	// started having failed to register its own collection would sit there
	// looking healthy while receiving nothing, forever. Run before the
	// listener starts so that failure mode can never happen.
	bootstrapResult, err := bootstrap.Ensure(ctx, services.Paimon, bootstrap.Options{
		WebhookURL: cfg.PaimonWebhookURL,
		SecretEnv:  cfg.PaimonWebhookSecretEnv,
	})
	if err != nil {
		return fmt.Errorf("bootstrap paimon: %w", err)
	}
	logger.Info("paimon bootstrap complete",
		"sources", bootstrapResult.Sources,
		"subscriptions", bootstrapResult.Subscriptions,
	)

	// Armed before the listener starts, not after: a signal delivered in the
	// gap between starting the server and registering the handler would
	// otherwise be missed entirely, turning a requested shutdown into a hang.
	stop, cancelStop := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
	defer cancelStop()

	// LOCALIRS_PAIMON_WEBHOOK_URL exists precisely because Paimon reaches
	// this server across the network, so "it's loopback only" is not a
	// reason to skip these -- that framing does not survive deployment.
	// /webhooks/paimon accepts unauthenticated POSTs when no webhook secret
	// is configured, and with no timeouts at all an idle or slow-writing
	// connection to it holds a goroutine and a listener slot open
	// indefinitely: ReadHeaderTimeout bounds how long a client gets to
	// finish sending headers, ReadTimeout bounds the whole request
	// (headers plus the webhook body), and WriteTimeout bounds how long
	// writing the response may take.
	const (
		readHeaderTimeout = 5 * time.Second
		readTimeout       = 10 * time.Second
		writeTimeout      = 10 * time.Second
	)
	var server *http.Server
	serveErrors := make(chan error, 1)
	if err := app.PrepareStartupCatchUp(stop, services.Sync, bootstrapResult.Sources, func() error {
		logger.Info("paimon dataset catch-up complete", "sources", bootstrapResult.Sources)
		server = &http.Server{
			Addr:              cfg.HTTPAddr,
			Handler:           handler,
			ReadHeaderTimeout: readHeaderTimeout,
			ReadTimeout:       readTimeout,
			WriteTimeout:      writeTimeout,
		}
		go func() {
			logger.Info("localirs listening", "addr", cfg.HTTPAddr)
			if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				serveErrors <- err
				return
			}
			serveErrors <- nil
		}()
		return nil
	}); err != nil {
		if errors.Is(err, context.Canceled) {
			logger.Info("localirs shutting down during startup")
			return nil
		}
		return fmt.Errorf("catch up missed paimon datasets: %w", err)
	}

	select {
	case err := <-serveErrors:
		if err != nil {
			return fmt.Errorf("serve: %w", err)
		}
		return nil
	case <-stop.Done():
		logger.Info("localirs shutting down")
	}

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
