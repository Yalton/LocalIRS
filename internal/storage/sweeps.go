package storage

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"localirs/internal/sweep"
)

// Record persists one sweep and its host rows in a single transaction.
//
// ON CONFLICT (dataset_id) DO NOTHING is the whole redelivery story: Paimon's
// subscription delivery is at-least-once by design, so the same notification
// legitimately arrives twice, and a second insert must be a no-op rather than
// a second sweep that never happened. The host rows are skipped along with it,
// since they belong to the sweep row that was not created.
func (p *Postgres) Record(ctx context.Context, record sweep.Record) error {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	var storedID string
	err = tx.QueryRow(ctx, `
		INSERT INTO sweeps (id, sweep, dataset_id, received_at, collected_at, host_count, outcome, error)
		VALUES ($1, $2, $3, $4, $5, $6, $7, NULLIF($8, ''))
		ON CONFLICT (dataset_id) DO NOTHING
		RETURNING id
	`, record.ID, record.Sweep, record.DatasetID, record.ReceivedAt, record.CollectedAt, record.HostCount, record.Outcome, record.Error).Scan(&storedID)
	if errors.Is(err, pgx.ErrNoRows) {
		// Already recorded. Committing an empty transaction keeps the caller's
		// path identical for a first delivery and a redelivery.
		return tx.Commit(ctx)
	}
	if err != nil {
		return err
	}

	for _, item := range record.Hosts {
		if _, err := tx.Exec(ctx, `
			INSERT INTO sweep_hosts (sweep_id, host_id, reachable, checks_sha256)
			VALUES ($1, $2, $3, $4)
		`, record.ID, item.HostID, item.Reachable, item.ChecksSHA256); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// LastReceivedAt reports when a sweep last landed, and whether it ever has.
// The boolean matters: a sweep that has never run is the most important
// staleness there is, and returning a zero time indistinguishable from
// "1970" would let a caller report it as merely old.
//
// It reports collected_at (Paimon's own collection time for the dataset),
// falling back to received_at (LocalIRS's ingest time) where collected_at is
// null -- a metadata fetch failure at ingest time, or a row from before
// migration 002 added the column. Reporting received_at alone would let a
// dataset collected a long time ago look fresh just because Paimon retried
// its delivery after a LocalIRS restart or database outage; that retry path
// is exactly the case /healthz's staleness check needs to see through.
func (p *Postgres) LastReceivedAt(ctx context.Context, sweepName string) (time.Time, bool, error) {
	var receivedAt time.Time
	err := p.pool.QueryRow(ctx, `
		SELECT COALESCE(collected_at, received_at) FROM sweeps
		WHERE sweep = $1
		ORDER BY received_at DESC
		LIMIT 1
	`, sweepName).Scan(&receivedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, err
	}
	return receivedAt, true, nil
}

var _ sweep.Repository = (*Postgres)(nil)
