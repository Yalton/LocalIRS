package storage

import (
	"context"
	"embed"
	"fmt"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed migrations/*.sql
var migrationFiles embed.FS

// migrationLockKey is an arbitrary but fixed advisory-lock key. Two LocalIRS
// processes starting at once must not apply the same migration twice, and a
// transaction-scoped advisory lock releases on commit or crash without any
// cleanup path of its own.
const migrationLockKey int64 = 0x10ca1125

// ApplyMigrations runs every embedded migration that has not run yet, in one
// transaction under an advisory lock.
//
// This is deliberately a sibling of Paimon's runner rather than a shared
// library: they are two small services, and a shared migration package would
// couple their release cycles to save perhaps eighty lines. If a third
// service appears, extract it then.
func ApplyMigrations(ctx context.Context, pool *pgxpool.Pool) error {
	entries, err := migrationFiles.ReadDir("migrations")
	if err != nil {
		return err
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	sort.Strings(names)

	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, migrationLockKey); err != nil {
		return err
	}

	// The localirs schema is created here -- before the bookkeeping table
	// below, and ONLY when this connection's own search_path actually names
	// it -- rather than inside migration 001. Ordering is load-bearing: the
	// bookkeeping table records which migrations have run, so it has to
	// exist before 001 can be skipped on a second start, and it cannot be
	// created in a schema that does not exist yet. Migration 001 used to
	// create the schema itself, which ran AFTER this table, so a fresh
	// database with search_path=localirs failed outright on first start.
	//
	// Gating on search_path (rather than creating it unconditionally, which
	// is what 001 did) is what keeps this from also creating a stray,
	// unused "localirs" schema every time the integration test harness
	// applies migrations against its own isolated, randomly named schema --
	// that harness never names "localirs" in its search_path, so this is
	// simply skipped there.
	if searchPathNamesLocalIRS(pool.Config().ConnConfig.RuntimeParams["search_path"]) {
		if _, err := tx.Exec(ctx, `CREATE SCHEMA IF NOT EXISTS localirs`); err != nil {
			return fmt.Errorf("create localirs schema: %w", err)
		}
	}

	// Named localirs_schema_migrations, not schema_migrations: this
	// database instance is shared with Paimon (see README), and Paimon's
	// own migration runner (internal/storage/migrations.go in that
	// repository) uses a bookkeeping table of exactly that name, with a
	// different column (version, not name). With no search_path configured
	// at all -- which is what .env.example shipped before this fix --
	// both services' migrations land in "public", and whichever one starts
	// second finds the other's table via this same CREATE TABLE IF NOT
	// EXISTS (a silent no-op, since the table already exists) and then
	// fails the very next statement on a column that isn't there. Prefixing
	// this table's name makes that collision impossible regardless of which
	// schema either service actually lands in.
	if _, err := tx.Exec(ctx, `
		CREATE TABLE IF NOT EXISTS localirs_schema_migrations (
			name        TEXT PRIMARY KEY,
			applied_at  TIMESTAMPTZ NOT NULL DEFAULT now()
		)
	`); err != nil {
		return fmt.Errorf("create localirs_schema_migrations: %w", err)
	}

	for _, name := range names {
		var applied bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM localirs_schema_migrations WHERE name = $1)`, name).Scan(&applied); err != nil {
			return fmt.Errorf("migration %s: check applied: %w", name, err)
		}
		if applied {
			continue
		}
		body, err := migrationFiles.ReadFile("migrations/" + name)
		if err != nil {
			return fmt.Errorf("migration %s: read embedded file: %w", name, err)
		}
		if _, err := tx.Exec(ctx, string(body)); err != nil {
			return fmt.Errorf("migration %s: %w", name, err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO localirs_schema_migrations (name) VALUES ($1)`, name); err != nil {
			return fmt.Errorf("migration %s: record applied: %w", name, err)
		}
	}
	return tx.Commit(ctx)
}

// searchPathNamesLocalIRS reports whether a Postgres search_path setting
// (a comma-separated list of schema names, optionally double-quoted)
// includes the literal schema "localirs". It is the only thing gating
// whether ApplyMigrations creates that schema -- see the comment above --
// so it errs toward the strict, literal reading of search_path rather than
// trying to be clever about it.
func searchPathNamesLocalIRS(searchPath string) bool {
	for _, entry := range strings.Split(searchPath, ",") {
		entry = strings.TrimSpace(entry)
		entry = strings.Trim(entry, `"`)
		if entry == "localirs" {
			return true
		}
	}
	return false
}
