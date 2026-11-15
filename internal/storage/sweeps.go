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

// Batch sizes of PruneSweepHistory. Each batch is its own short transaction,
// so the first prune of a table that has grown for months never holds a
// lock, or one transaction's worth of dead rows, for the whole backlog. A
// sweeps batch also deletes its sweep_hosts rows, one per host per sweep.
const (
	PruneSweepBatch = 500
	PruneRunBatch   = 5000
)

// PruneSweepHistory deletes the sweeps rows received before `before`, with
// their sweep_hosts rows, and the sweep_runs rows started before it. For
// each sweep name it always keeps the newest sweeps row and the newest
// sweep_runs row, however old they are: LastReceivedAt and LastRun read
// exactly those rows, and /healthz and the scheduler's first-run decision
// depend on them.
//
// Nothing else is touched. findings, finding_events and container_inventory
// carry a run_id (or an older dataset_id) as a plain value with no foreign
// key, and no query looks a sweeps or sweep_runs row up by it, so those rows
// are unaffected by the deletes here.
//
// The deletes run in batches, oldest first, each committed on its own. On an
// error the result still counts what the batches before it deleted.
func (p *Postgres) PruneSweepHistory(ctx context.Context, before time.Time) (sweep.PruneResult, error) {
	var result sweep.PruneResult

	names, err := p.sweepNames(ctx, "sweeps")
	if err != nil {
		return result, err
	}
	for _, name := range names {
		for {
			sweeps, hosts, err := p.pruneSweepBatch(ctx, name, before)
			result.Sweeps += sweeps
			result.SweepHosts += hosts
			if err != nil {
				return result, err
			}
			if sweeps < PruneSweepBatch {
				break
			}
		}
	}

	names, err = p.sweepNames(ctx, "sweep_runs")
	if err != nil {
		return result, err
	}
	for _, name := range names {
		for {
			// started_at < max(started_at) spares the row LastRun reads.
			tag, err := p.pool.Exec(ctx, `
				DELETE FROM sweep_runs WHERE id IN (
					SELECT id FROM sweep_runs
					WHERE sweep = $1 AND started_at < $2
					  AND started_at < (SELECT max(started_at) FROM sweep_runs WHERE sweep = $1)
					ORDER BY started_at ASC
					LIMIT $3
				)
			`, name, before, PruneRunBatch)
			if err != nil {
				return result, err
			}
			result.SweepRuns += tag.RowsAffected()
			if tag.RowsAffected() < PruneRunBatch {
				break
			}
		}
	}
	return result, nil
}

// sweepNames lists the distinct sweep names in sweeps or sweep_runs. The
// prune works one name at a time so each batch is a range scan of the
// table's (sweep, time) index.
func (p *Postgres) sweepNames(ctx context.Context, table string) ([]string, error) {
	rows, err := p.pool.Query(ctx, `SELECT DISTINCT sweep FROM `+pgx.Identifier{table}.Sanitize()+` ORDER BY sweep`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// pruneSweepBatch deletes up to PruneSweepBatch of one sweep's oldest rows
// received before `before`, and their sweep_hosts rows, in one transaction.
// sweep_hosts would go by its ON DELETE CASCADE anyway; deleting it first
// is what lets the rows be counted.
func (p *Postgres) pruneSweepBatch(ctx context.Context, name string, before time.Time) (sweeps, hosts int64, err error) {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return 0, 0, err
	}
	defer tx.Rollback(ctx)

	// received_at < max(received_at) spares the row LastReceivedAt reads.
	rows, err := tx.Query(ctx, `
		SELECT id FROM sweeps
		WHERE sweep = $1 AND received_at < $2
		  AND received_at < (SELECT max(received_at) FROM sweeps WHERE sweep = $1)
		ORDER BY received_at ASC
		LIMIT $3
	`, name, before, PruneSweepBatch)
	if err != nil {
		return 0, 0, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return 0, 0, err
	}
	if len(ids) == 0 {
		return 0, 0, nil
	}
	hostTag, err := tx.Exec(ctx, `DELETE FROM sweep_hosts WHERE sweep_id = ANY($1)`, ids)
	if err != nil {
		return 0, 0, err
	}
	sweepTag, err := tx.Exec(ctx, `DELETE FROM sweeps WHERE id = ANY($1)`, ids)
	if err != nil {
		return 0, 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, 0, err
	}
	return sweepTag.RowsAffected(), hostTag.RowsAffected(), nil
}

var _ sweep.Repository = (*Postgres)(nil)
