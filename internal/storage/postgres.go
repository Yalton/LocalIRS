package storage

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"localirs/internal/sweep"
)

// Postgres is the persistence surface for every LocalIRS aggregate. Methods
// for each live in their own file beside this one.
type Postgres struct {
	pool *pgxpool.Pool

	// applyBatchOverride is nil in production. Integration tests set it to
	// the original per-observation write path (findings_sequential_test.go)
	// to compare its results with the batched path's.
	applyBatchOverride func(context.Context, pgx.Tx, sweep.Record) error
}

func NewPostgres(pool *pgxpool.Pool) *Postgres { return &Postgres{pool: pool} }
