//go:build integration

package storage_test

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"localirs/internal/storage"
)

const defaultTestDatabase = "postgres://localirs:localirs@127.0.0.1:55433/localirs?sslmode=disable"

// newTestPool opens a pool against an isolated schema and applies every
// migration to it, so tests never share tables and never truncate each other's
// rows.
func newTestPool(t *testing.T) (context.Context, *pgxpool.Pool) {
	t.Helper()
	ctx, pool := newBareTestPool(t)
	if err := storage.ApplyMigrations(ctx, pool); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}
	return ctx, pool
}

// newBareTestPool opens a pool against a new, empty schema with no
// migration applied, for tests that need to build an older schema first.
func newBareTestPool(t *testing.T) (context.Context, *pgxpool.Pool) {
	t.Helper()
	databaseURL := os.Getenv("LOCALIRS_TEST_DATABASE_URL")
	if databaseURL == "" {
		databaseURL = defaultTestDatabase
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	t.Cleanup(cancel)

	schema := "t" + uuid.NewString()[:8]
	admin, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		t.Fatalf("open admin pool: %v", err)
	}
	if _, err := admin.Exec(ctx, `CREATE SCHEMA "`+schema+`"`); err != nil {
		t.Fatalf("create schema: %v", err)
	}
	// Registered immediately after the schema exists, before the second pool
	// is opened: if ParseConfig or NewWithConfig below fails and calls
	// t.Fatalf, this cleanup still runs and the schema and admin connection
	// don't leak.
	t.Cleanup(func() {
		_, _ = admin.Exec(context.Background(), `DROP SCHEMA "`+schema+`" CASCADE`)
		admin.Close()
	})

	config, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		t.Fatalf("parse config: %v", err)
	}
	config.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatalf("open pool: %v", err)
	}
	t.Cleanup(pool.Close)
	return ctx, pool
}

func TestMigrationsAreIdempotent(t *testing.T) {
	ctx, pool := newTestPool(t)

	// newTestPool already applied them; a second pass must be a no-op rather
	// than an error, because every process start runs this.
	if err := storage.ApplyMigrations(ctx, pool); err != nil {
		t.Fatalf("second apply: %v", err)
	}

	var tables int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM information_schema.tables
		WHERE table_schema = current_schema() AND table_name IN ('hosts', 'sweeps', 'sweep_hosts', 'sweep_runs')
	`).Scan(&tables); err != nil {
		t.Fatalf("count tables: %v", err)
	}
	if tables != 4 {
		t.Fatalf("expected 4 tables, got %d", tables)
	}

	// Migration 007 drops the old external-collector checkpoint table.
	var dropped bool
	if err := pool.QueryRow(ctx, `SELECT to_regclass('dataset_processing') IS NULL`).Scan(&dropped); err != nil {
		t.Fatalf("look up dataset_processing: %v", err)
	}
	if !dropped {
		t.Fatalf("dataset_processing still exists after migration 007")
	}
}

func TestHostsKindIsConstrained(t *testing.T) {
	ctx, pool := newTestPool(t)

	_, err := pool.Exec(ctx, `
		INSERT INTO hosts (id, name, kind, first_seen_at, last_seen_at)
		VALUES ($1, 'nonsense', 'toaster', now(), now())
	`, uuid.New())
	if err == nil {
		t.Fatalf("an unknown host kind must be refused by the database, not just by Go")
	}
}
