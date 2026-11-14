package storage

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"localirs/internal/sweep"
)

// Record persists one sweep, its host rows and its findings in a single
// transaction.
//
// ON CONFLICT (run_id) DO NOTHING makes recording the same run twice a
// no-op: the second call writes no sweep, no host rows and no finding
// transitions.
func (p *Postgres) Record(ctx context.Context, record sweep.Record) error {
	if record.RunID == uuid.Nil {
		return errors.New("sweep record needs a run ID")
	}
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	var storedID string
	err = tx.QueryRow(ctx, `
		INSERT INTO sweeps (id, sweep, run_id, received_at, collected_at, host_count, outcome, error)
		VALUES ($1, $2, $3, $4, $5, $6, $7, NULLIF($8, ''))
		ON CONFLICT (run_id) DO NOTHING
		RETURNING id
	`, record.ID, record.Sweep, record.RunID, record.ReceivedAt, record.CollectedAt, record.HostCount, record.Outcome, record.Error).Scan(&storedID)
	if errors.Is(err, pgx.ErrNoRows) {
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
	if err := p.applyBatch(ctx, tx, record); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// RecordRun stores how one run of a sweep command ended.
func (p *Postgres) RecordRun(ctx context.Context, run sweep.RunRecord) error {
	_, err := p.pool.Exec(ctx, `
		INSERT INTO sweep_runs (id, sweep, started_at, finished_at, status, exit_code, output_bytes, error)
		VALUES ($1, $2, $3, $4, $5, $6, $7, NULLIF($8, ''))
		ON CONFLICT (id) DO NOTHING
	`, run.ID, run.Sweep, run.StartedAt, run.FinishedAt, run.Status, run.ExitCode, run.OutputBytes, run.Error)
	return err
}

// LastRun returns the most recently started run of a sweep command, and
// whether there is one. The scheduler uses it to decide when a sweep is next
// due after a restart, and /healthz to show how the last run ended.
func (p *Postgres) LastRun(ctx context.Context, sweepName string) (sweep.RunRecord, bool, error) {
	var run sweep.RunRecord
	var runError pgtype.Text
	err := p.pool.QueryRow(ctx, `
		SELECT id, sweep, started_at, finished_at, status, exit_code, output_bytes, error
		FROM sweep_runs
		WHERE sweep = $1
		ORDER BY started_at DESC
		LIMIT 1
	`, sweepName).Scan(&run.ID, &run.Sweep, &run.StartedAt, &run.FinishedAt, &run.Status, &run.ExitCode, &run.OutputBytes, &runError)
	if errors.Is(err, pgx.ErrNoRows) {
		return sweep.RunRecord{}, false, nil
	}
	if err != nil {
		return sweep.RunRecord{}, false, err
	}
	run.Error = runError.String
	return run, true, nil
}

// LastReceivedAt reports when a sweep last landed, and whether it ever has.
// The boolean matters: a sweep that has never run is the most important
// staleness there is, and returning a zero time indistinguishable from
// "1970" would let a caller report it as merely old.
//
// It reports collected_at (when the sweep document was produced), falling
// back to received_at (when it was ingested) where collected_at is null,
// which only rows from before migration 002 added the column have.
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
