package storage

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"localirs/internal/finding"
	"localirs/internal/maintenance"
	"localirs/internal/sweep"
)

// Postgres is the persistence surface for every LocalIRS aggregate. Methods
// for each live in their own file beside this one.
type Postgres struct {
	pool *pgxpool.Pool

	// maintenance is the declared maintenance windows, or nil when none are
	// configured. When set, ingest treats host_unreachable observations for
	// matching hosts inside an open window as suppressed, exactly like a
	// manual suppression row, so the finding is recorded but never pages.
	maintenance *maintenance.Set

	// applyBatchOverride is nil in production. Integration tests set it to
	// the original per-observation write path (findings_sequential_test.go)
	// to compare its results with the batched path's.
	applyBatchOverride func(context.Context, pgx.Tx, sweep.Record) error
}

func NewPostgres(pool *pgxpool.Pool) *Postgres { return &Postgres{pool: pool} }

// SetMaintenanceWindows declares the recurring maintenance windows ingest
// consults. An empty set clears the declaration.
func (p *Postgres) SetMaintenanceWindows(set maintenance.Set) {
	if set.Empty() {
		p.maintenance = nil
		return
	}
	p.maintenance = &set
}

// windowSuppressions returns the maintenance-window suppressions open at a
// moment: host_unreachable only, on the matching hosts, expiring with the
// window. They join the manual suppression rows for the ingest's matching
// pass, so windows and suppressions share one lifecycle.
func (p *Postgres) windowSuppressions(at time.Time) []finding.Suppression {
	if p.maintenance == nil {
		return nil
	}
	return p.maintenance.Suppressions(at)
}
