package storage

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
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
		// Already recorded. A legacy Phase 1a row may not have a processing
		// marker yet, so add one on this first post-Phase-1a replay. Later
		// findings work uses the same branch to apply its batch exactly once.
		claimed, err := claimProcessingMarker(ctx, tx, record)
		if err != nil {
			return err
		}
		if claimed {
			if err := p.applyBatch(ctx, tx, record); err != nil {
				return err
			}
		}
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
	if record.SourceID == uuid.Nil {
		if err := p.applyBatch(ctx, tx, record); err != nil {
			return err
		}
	} else {
		claimed, err := claimProcessingMarker(ctx, tx, record)
		if err != nil {
			return err
		}
		if claimed {
			if err := p.applyBatch(ctx, tx, record); err != nil {
				return err
			}
		}
	}
	return tx.Commit(ctx)
}

// claimProcessingMarker atomically claims the right to apply a dataset's
// findings. The INSERT is intentionally before applyBatch: concurrent
// redeliveries block on the dataset primary key, and the loser observes the
// committed marker and skips the lifecycle transition. If applyBatch fails,
// the surrounding transaction rolls the claim back so a later retry can try
// again.
func claimProcessingMarker(ctx context.Context, tx pgx.Tx, record sweep.Record) (bool, error) {
	if record.SourceID == uuid.Nil {
		// Unit-test fakes and old callers do not have Paimon's source identity.
		// They still exercise collection persistence; only real Paimon records
		// participate in the source checkpoint.
		return false, nil
	}
	receivedAt := record.ReceivedAt
	if record.CollectedAt != nil {
		receivedAt = *record.CollectedAt
	}
	var claimedDatasetID uuid.UUID
	err := tx.QueryRow(ctx, `
		INSERT INTO dataset_processing (source_id, dataset_id, received_at, processed_at)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (dataset_id) DO NOTHING
		RETURNING dataset_id
	`, record.SourceID, record.DatasetID, receivedAt, record.ReceivedAt).Scan(&claimedDatasetID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return claimedDatasetID == record.DatasetID, nil
}

// IsDatasetProcessed reports whether the dataset has completed LocalIRS's
// durable processing path. It is separate from the sweeps table because
// Phase 1a rows exist without this marker and need a one-time backfill.
func (p *Postgres) IsDatasetProcessed(ctx context.Context, datasetID uuid.UUID) (bool, error) {
	var processed bool
	err := p.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM dataset_processing WHERE dataset_id = $1)`, datasetID).Scan(&processed)
	return processed, err
}

// LastProcessed returns the newest processed dataset using the same tuple
// ordering Paimon's cursor uses. Dataset IDs break ties when two collections
// share a timestamp, so a catch-up cannot skip one of them.
func (p *Postgres) LastProcessed(ctx context.Context, sourceID uuid.UUID) (sweep.Checkpoint, bool, error) {
	var checkpoint sweep.Checkpoint
	err := p.pool.QueryRow(ctx, `
		SELECT source_id, dataset_id, received_at
		FROM dataset_processing
		WHERE source_id = $1
		ORDER BY received_at DESC, dataset_id DESC
		LIMIT 1
	`, sourceID).Scan(&checkpoint.SourceID, &checkpoint.DatasetID, &checkpoint.ReceivedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return sweep.Checkpoint{}, false, nil
	}
	if err != nil {
		return sweep.Checkpoint{}, false, err
	}
	return checkpoint, true, nil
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
