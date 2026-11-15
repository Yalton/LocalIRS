//go:build integration

package storage_test

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"localirs/internal/finding"
	"localirs/internal/storage"
	"localirs/internal/sweep"
)

func TestRunsAreRecordedAndTheLatestIsRead(t *testing.T) {
	ctx, pool := newTestPool(t)
	store := storage.NewPostgres(pool)

	if _, ok, err := store.LastRun(ctx, "fast"); err != nil || ok {
		t.Fatalf("a sweep that never ran must report no run, got ok=%v err=%v", ok, err)
	}

	base := time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC)
	exit := 1
	first := sweep.RunRecord{ID: uuid.New(), Sweep: "fast", StartedAt: base, FinishedAt: base.Add(40 * time.Second), Status: sweep.RunOK, ExitCode: new(int), OutputBytes: 2102}
	failed := sweep.RunRecord{ID: uuid.New(), Sweep: "fast", StartedAt: base.Add(5 * time.Minute), FinishedAt: base.Add(5*time.Minute + time.Second),
		Status: sweep.RunFailed, ExitCode: &exit, Error: "sweep command failed: exit status 1: ansible-playbook failed for the fast sweep"}
	timedOut := sweep.RunRecord{ID: uuid.New(), Sweep: "slow", StartedAt: base, FinishedAt: base.Add(30 * time.Minute), Status: sweep.RunTimeout, Error: "stopped after the 30m0s timeout"}
	for _, run := range []sweep.RunRecord{first, failed, timedOut} {
		if err := store.RecordRun(ctx, run); err != nil {
			t.Fatalf("record run: %v", err)
		}
	}
	// Recording a run a second time changes nothing.
	if err := store.RecordRun(ctx, first); err != nil {
		t.Fatalf("record the same run again: %v", err)
	}

	got, ok, err := store.LastRun(ctx, "fast")
	if err != nil || !ok {
		t.Fatalf("last fast run: ok=%v err=%v", ok, err)
	}
	if got.ID != failed.ID || got.Status != sweep.RunFailed || got.ExitCode == nil || *got.ExitCode != 1 || got.Error != failed.Error ||
		!got.StartedAt.Equal(failed.StartedAt) || !got.FinishedAt.Equal(failed.FinishedAt) {
		t.Fatalf("last fast run = %#v, want the failed one", got)
	}
	got, ok, err = store.LastRun(ctx, "slow")
	if err != nil || !ok || got.Status != sweep.RunTimeout || got.ExitCode != nil {
		t.Fatalf("last slow run = %#v ok=%v err=%v, want the timeout with no exit code", got, ok, err)
	}
	var rows int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM sweep_runs`).Scan(&rows); err != nil || rows != 3 {
		t.Fatalf("sweep_runs has %d rows (err=%v), want 3", rows, err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO sweep_runs (id, sweep, started_at, finished_at, status) VALUES ($1, 'fast', now(), now(), 'interrupted')`, uuid.New()); err == nil {
		t.Fatalf("an unknown run status must be refused by the database")
	}
}

func TestRecordRefusesASweepWithNoRunID(t *testing.T) {
	ctx, pool := newTestPool(t)
	store := storage.NewPostgres(pool)
	if err := store.Record(ctx, sweep.Record{ID: uuid.New(), Sweep: "fast", ReceivedAt: time.Now().UTC(), Outcome: sweep.OutcomeOK}); err == nil {
		t.Fatalf("a sweep with no run ID must be refused")
	}
}

// TestPruneSweepHistoryKeepsTheLatestOfEachSweepAndTouchesNothingElse seeds
// more old rows than one batch holds, so it also covers the batching.
func TestPruneSweepHistoryKeepsTheLatestOfEachSweepAndTouchesNothingElse(t *testing.T) {
	ctx, pool := newTestPool(t)
	store := storage.NewPostgres(pool)

	// Nothing stored yet: a prune is a no-op, not an error.
	now := time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC)
	cutoff := now.Add(-30 * 24 * time.Hour)
	if got, err := store.PruneSweepHistory(ctx, cutoff); err != nil || got != (sweep.PruneResult{}) {
		t.Fatalf("prune of empty tables = %+v, %v", got, err)
	}

	hostA := seedHost(t, ctx, store, "mediabox")
	hostB := seedHost(t, ctx, store, "gamebox")
	exec := func(what, query string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, query, args...); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	count := func(query string, args ...any) int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, query, args...).Scan(&n); err != nil {
			t.Fatalf("count %q: %v", query, err)
		}
		return n
	}

	// Fast sweeps: oldFast rows past the cutoff (more than two batches), one
	// second apart ending one second before it; 10 rows inside the
	// retention, the first exactly at the cutoff.
	const oldFast, recentFast = 2*storage.PruneSweepBatch + 200, 10
	exec("seed old fast sweeps", `
		INSERT INTO sweeps (id, sweep, run_id, received_at, collected_at, host_count, outcome)
		SELECT gen_random_uuid(), 'fast', gen_random_uuid(), $1::timestamptz - make_interval(secs => n), $1::timestamptz - make_interval(secs => n), 2, 'ok'
		FROM generate_series(1, $2::int) AS n`, cutoff, oldFast)
	exec("seed recent fast sweeps", `
		INSERT INTO sweeps (id, sweep, run_id, received_at, collected_at, host_count, outcome)
		SELECT gen_random_uuid(), 'fast', gen_random_uuid(), $1::timestamptz + make_interval(mins => 5 * n), $1::timestamptz + make_interval(mins => 5 * n), 2, 'ok'
		FROM generate_series(0, $2::int - 1) AS n`, cutoff, recentFast)
	// A row an external store wrote before migration 006: dataset_id, no
	// run_id. It is as old as any and goes the same way.
	exec("seed a pre-006 fast sweep", `
		INSERT INTO sweeps (id, sweep, dataset_id, received_at, host_count, outcome) VALUES (gen_random_uuid(), 'fast', gen_random_uuid(), $1, 2, 'ok')`,
		cutoff.Add(-90*24*time.Hour))
	// Slow sweeps: two, both far past the cutoff. The newer one is the last
	// slow sweep on record and must survive.
	slowKept, slowGone := uuid.New(), uuid.New()
	slowKeptAt := cutoff.Add(-60 * 24 * time.Hour)
	exec("seed slow sweeps", `
		INSERT INTO sweeps (id, sweep, run_id, received_at, collected_at, host_count, outcome) VALUES
		($1, 'slow', $2, $3, $3, 2, 'ok'), ($4, 'slow', $5, $6, $6, 2, 'ok')`,
		uuid.New(), slowKept, slowKeptAt, uuid.New(), slowGone, slowKeptAt.Add(-24*time.Hour))
	exec("seed sweep hosts", `
		INSERT INTO sweep_hosts (sweep_id, host_id, reachable, checks_sha256)
		SELECT s.id, h.id, TRUE, repeat('a', 64) FROM sweeps s CROSS JOIN hosts h`)

	// Runs: oldRuns fast runs past the cutoff (more than one batch), 10
	// inside it, and two old slow runs of which the newer, a failure, is the
	// last slow run on record.
	const oldRuns, recentRuns = storage.PruneRunBatch + 300, 10
	exec("seed old fast runs", `
		INSERT INTO sweep_runs (id, sweep, started_at, finished_at, status)
		SELECT gen_random_uuid(), 'fast', $1::timestamptz - make_interval(secs => n), $1::timestamptz - make_interval(secs => n), 'ok'
		FROM generate_series(1, $2::int) AS n`, cutoff, oldRuns)
	exec("seed recent fast runs", `
		INSERT INTO sweep_runs (id, sweep, started_at, finished_at, status)
		SELECT gen_random_uuid(), 'fast', $1::timestamptz + make_interval(mins => 5 * n), $1::timestamptz + make_interval(mins => 5 * n), 'ok'
		FROM generate_series(0, $2::int - 1) AS n`, cutoff, recentRuns)
	slowRunKept := uuid.New()
	exec("seed slow runs", `
		INSERT INTO sweep_runs (id, sweep, started_at, finished_at, status, error) VALUES
		($1, 'slow', $2, $2, 'failed', 'exit status 1'), ($3, 'slow', $4, $4, 'ok', NULL)`,
		slowRunKept, slowKeptAt.Add(time.Hour), slowGone, slowKeptAt.Add(-24*time.Hour))

	// Rows that carry the id of a sweep about to be pruned. They hold it as
	// a value, not a foreign key, and must be left exactly as they are.
	findingID := finding.IDFor(hostA.ID, finding.CheckDiskPressure, "/var")
	exec("seed a finding", `
		INSERT INTO findings (finding_id, host_id, check_name, subject, severity, lifecycle_status, first_seen, last_seen, evidence, run_id)
		VALUES ($1, $2, $3, '/var', 'warning', 'ongoing', $4, $4, '{}', $5)`,
		findingID, hostA.ID, finding.CheckDiskPressure, slowKeptAt, slowGone)
	exec("seed a finding event", `
		INSERT INTO finding_events (finding_id, event_type, to_status, occurred_at, run_id) VALUES ($1, 'opened', 'new', $2, $3)`,
		findingID, slowKeptAt, slowGone)
	exec("seed a container", `
		INSERT INTO container_inventory (host_id, name, run_id, updated_at) VALUES ($1, 'nginx', $2, $3)`, hostB.ID, slowGone, slowKeptAt)

	lastFastRun, _, err := store.LastRun(ctx, "fast")
	if err != nil {
		t.Fatalf("last fast run: %v", err)
	}
	lastFastAt, _, err := store.LastReceivedAt(ctx, "fast")
	if err != nil {
		t.Fatalf("last fast sweep: %v", err)
	}

	got, err := store.PruneSweepHistory(ctx, cutoff)
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	want := sweep.PruneResult{Sweeps: oldFast + 1 + 1, SweepHosts: 2 * (oldFast + 1 + 1), SweepRuns: oldRuns + 1}
	if got != want {
		t.Fatalf("prune deleted %+v, want %+v", got, want)
	}

	if n := count(`SELECT count(*) FROM sweeps WHERE sweep = 'fast'`); n != recentFast {
		t.Fatalf("%d fast sweeps left, want the %d inside the retention", n, recentFast)
	}
	if n := count(`SELECT count(*) FROM sweeps WHERE received_at < $1 AND run_id IS DISTINCT FROM $2`, cutoff, slowKept); n != 0 {
		t.Fatalf("%d sweeps older than the retention are left besides the last slow one", n)
	}
	if n := count(`SELECT count(*) FROM sweep_hosts`); n != 2*(recentFast+1) {
		t.Fatalf("%d sweep_hosts rows left, want %d", n, 2*(recentFast+1))
	}
	if n := count(`SELECT count(*) FROM sweep_hosts sh WHERE NOT EXISTS (SELECT 1 FROM sweeps s WHERE s.id = sh.sweep_id)`); n != 0 {
		t.Fatalf("%d sweep_hosts rows have no sweep", n)
	}
	if n := count(`SELECT count(*) FROM sweep_runs WHERE sweep = 'fast'`); n != recentRuns {
		t.Fatalf("%d fast runs left, want the %d inside the retention", n, recentRuns)
	}

	// The newest of each sweep is still what the readers see, including the
	// slow sweep and slow run that are both older than the retention.
	if at, ok, err := store.LastReceivedAt(ctx, "slow"); err != nil || !ok || !at.Equal(slowKeptAt) {
		t.Fatalf("last slow sweep = %v ok=%v err=%v, want %v", at, ok, err, slowKeptAt)
	}
	if run, ok, err := store.LastRun(ctx, "slow"); err != nil || !ok || run.ID != slowRunKept || run.Status != sweep.RunFailed {
		t.Fatalf("last slow run = %+v ok=%v err=%v, want the failed run %s", run, ok, err, slowRunKept)
	}
	if run, ok, err := store.LastRun(ctx, "fast"); err != nil || !ok || run.ID != lastFastRun.ID {
		t.Fatalf("last fast run = %+v ok=%v err=%v, want %s", run, ok, err, lastFastRun.ID)
	}
	if at, ok, err := store.LastReceivedAt(ctx, "fast"); err != nil || !ok || !at.Equal(lastFastAt) {
		t.Fatalf("last fast sweep = %v ok=%v err=%v, want %v", at, ok, err, lastFastAt)
	}

	// Findings, their events and the container inventory are as they were,
	// still reporting the id of the pruned run.
	if n := count(`SELECT (SELECT count(*) FROM findings WHERE run_id = $1) + (SELECT count(*) FROM finding_events WHERE run_id = $1)
		+ (SELECT count(*) FROM container_inventory WHERE run_id = $1)`, slowGone); n != 3 {
		t.Fatalf("%d rows still carry the pruned run id, want 3", n)
	}
	items, err := store.ListFindings(ctx, finding.Query{}, now)
	if err != nil || len(items) != 1 || items[0].DatasetID != slowGone {
		t.Fatalf("findings after the prune = %+v err=%v, want the one finding with id %s", items, err, slowGone)
	}
	containers, err := store.ListContainers(ctx)
	if err != nil || len(containers) != 1 || containers[0].DatasetID != slowGone {
		t.Fatalf("containers after the prune = %+v err=%v, want the one container with id %s", containers, err, slowGone)
	}
	if n := count(`SELECT count(*) FROM hosts`); n != 2 {
		t.Fatalf("%d hosts left, want 2", n)
	}

	// A second prune finds nothing more to delete.
	if got, err := store.PruneSweepHistory(ctx, cutoff); err != nil || got != (sweep.PruneResult{}) {
		t.Fatalf("second prune = %+v, %v, want nothing deleted", got, err)
	}

	// A cutoff in the future (a retention shorter than the newest row's age
	// would do the same) still leaves the newest of each sweep.
	if _, err := store.PruneSweepHistory(ctx, now.Add(24*time.Hour)); err != nil {
		t.Fatalf("prune everything: %v", err)
	}
	if sweeps, runs := count(`SELECT count(*) FROM sweeps`), count(`SELECT count(*) FROM sweep_runs`); sweeps != 2 || runs != 2 {
		t.Fatalf("after pruning everything %d sweeps and %d runs are left, want the newest of fast and slow: 2 and 2", sweeps, runs)
	}
	if at, ok, err := store.LastReceivedAt(ctx, "fast"); err != nil || !ok || !at.Equal(lastFastAt) {
		t.Fatalf("last fast sweep after pruning everything = %v ok=%v err=%v, want %v", at, ok, err, lastFastAt)
	}
}

// applyMigrationsBefore006 builds the schema as the last build that
// collected through an external dataset store left it: migrations 001 to
// 005 applied and recorded, 006 not.
func applyMigrationsBefore006(t *testing.T, ctx context.Context, pool *pgxpool.Pool) {
	t.Helper()
	if _, err := pool.Exec(ctx, `CREATE TABLE localirs_schema_migrations (name TEXT PRIMARY KEY, applied_at TIMESTAMPTZ NOT NULL DEFAULT now())`); err != nil {
		t.Fatalf("create bookkeeping table: %v", err)
	}
	for _, name := range []string{
		"001_initial_schema.sql", "002_sweeps_collected_at.sql", "003_dataset_processing.sql",
		"004_findings.sql", "005_container_inventory.sql",
	} {
		body, err := os.ReadFile("migrations/" + name)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		if _, err := pool.Exec(ctx, string(body)); err != nil {
			t.Fatalf("apply %s: %v", name, err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO localirs_schema_migrations (name) VALUES ($1)`, name); err != nil {
			t.Fatalf("record %s: %v", name, err)
		}
	}
}

// The statements below are the previous build's own, copied from it: they
// are how rows carrying an external dataset id were written, and how that
// build reads findings and containers. The rollback test runs them against
// the migrated schema.
const (
	previousBuildInsertSweep = `
		INSERT INTO sweeps (id, sweep, dataset_id, received_at, collected_at, host_count, outcome, error)
		VALUES ($1, $2, $3, $4, $5, $6, $7, NULLIF($8, ''))
		ON CONFLICT (dataset_id) DO NOTHING
		RETURNING id`
	previousBuildInsertFinding = `
		INSERT INTO findings (
			finding_id, host_id, check_name, subject, severity, lifecycle_status,
			disposition, first_seen, last_seen, resolved_at, evidence, dataset_id
		) VALUES ($1, $2, 'disk_pressure', $3, 'warning', $4, 'active', $5, $5, $6, '{"pct":91}'::jsonb, $7)`
	previousBuildInsertEvent = `
		INSERT INTO finding_events (finding_id, event_type, from_status, to_status, occurred_at, dataset_id, note)
		VALUES ($1, 'new', NULL, 'new', $2, $3, NULL)`
	previousBuildInsertContainer = `
		INSERT INTO container_inventory
		    (host_id, name, state, image, image_id, compose_project, compose_working_dir, compose_service, dataset_id, updated_at)
		VALUES ($1, $2, 'running', 'nginx:1.27-alpine', 'sha256:4f3a', 'web', '/opt/stacks/web', 'nginx', $3, $4)`
	previousBuildUpdateFinding  = `UPDATE findings SET last_seen = $2, dataset_id = $3 WHERE finding_id = $1`
	previousBuildReadFindings   = `SELECT f.finding_id, f.dataset_id FROM findings f ORDER BY f.finding_id`
	previousBuildReadContainers = `SELECT c.name, c.dataset_id FROM container_inventory c ORDER BY c.name`
)

// readWithPreviousBuild scans dataset_id the way the previous build does,
// into a non-nullable UUID.
func readWithPreviousBuild(ctx context.Context, pool *pgxpool.Pool, query string) (map[string]uuid.UUID, error) {
	rows, err := pool.Query(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]uuid.UUID{}
	for rows.Next() {
		var key string
		var datasetID uuid.UUID
		if err := rows.Scan(&key, &datasetID); err != nil {
			return nil, err
		}
		out[key] = datasetID
	}
	return out, rows.Err()
}

// TestMigration006KeepsExistingRowsAndRollsBack walks the upgrade and the
// rollback on a database that already holds data written by the previous
// build:
//
//  1. Rows written before the migration are unchanged by it, and the API
//     still reports each one's dataset id.
//  2. A sweep run after it rewrites the findings it observes under the run
//     id; a finding it does not touch keeps its dataset id.
//  3. The previous build's statements still work on the migrated schema.
//     Its reads report the all-zero UUID for a row a local run wrote, until
//     the optional rollback UPDATEs copy the run id into dataset_id.
func TestMigration006KeepsExistingRowsAndRollsBack(t *testing.T) {
	ctx, pool := newBareTestPool(t)
	applyMigrationsBefore006(t, ctx, pool)
	store := storage.NewPostgres(pool)
	seeded := seedHost(t, ctx, store, "mediabox")

	before := time.Date(2026, 11, 13, 9, 0, 0, 0, time.UTC)
	oldDataset := uuid.New()
	var sweepID string
	if err := pool.QueryRow(ctx, previousBuildInsertSweep, uuid.New(), "fast", oldDataset, before, before, 1, "ok", "").Scan(&sweepID); err != nil {
		t.Fatalf("seed sweep: %v", err)
	}
	ongoingID := finding.IDFor(seeded.ID, finding.CheckDiskPressure, "/mnt/media")
	resolvedID := finding.IDFor(seeded.ID, finding.CheckDiskPressure, "/var")
	if _, err := pool.Exec(ctx, previousBuildInsertFinding, ongoingID, seeded.ID, "/mnt/media", "ongoing", before, nil, oldDataset); err != nil {
		t.Fatalf("seed ongoing finding: %v", err)
	}
	if _, err := pool.Exec(ctx, previousBuildInsertFinding, resolvedID, seeded.ID, "/var", "resolved", before, before, oldDataset); err != nil {
		t.Fatalf("seed resolved finding: %v", err)
	}
	for _, id := range []string{ongoingID, resolvedID} {
		if _, err := pool.Exec(ctx, previousBuildInsertEvent, id, before, oldDataset); err != nil {
			t.Fatalf("seed event: %v", err)
		}
	}
	if _, err := pool.Exec(ctx, previousBuildInsertContainer, seeded.ID, "nginx", oldDataset, before); err != nil {
		t.Fatalf("seed container: %v", err)
	}

	// 1. Upgrade.
	if err := storage.ApplyMigrations(ctx, pool); err != nil {
		t.Fatalf("apply migration 006 on existing data: %v", err)
	}
	var withDataset, withRun int
	if err := pool.QueryRow(ctx, `
		SELECT (SELECT count(*) FROM sweeps WHERE dataset_id = $1) + (SELECT count(*) FROM findings WHERE dataset_id = $1)
		     + (SELECT count(*) FROM finding_events WHERE dataset_id = $1) + (SELECT count(*) FROM container_inventory WHERE dataset_id = $1),
		       (SELECT count(*) FROM sweeps WHERE run_id IS NOT NULL) + (SELECT count(*) FROM findings WHERE run_id IS NOT NULL)
		     + (SELECT count(*) FROM finding_events WHERE run_id IS NOT NULL) + (SELECT count(*) FROM container_inventory WHERE run_id IS NOT NULL)
	`, oldDataset).Scan(&withDataset, &withRun); err != nil {
		t.Fatalf("count migrated rows: %v", err)
	}
	if withDataset != 6 || withRun != 0 {
		t.Fatalf("after the migration %d rows keep the dataset id and %d have a run id, want 6 and 0", withDataset, withRun)
	}
	items, err := store.ListFindings(ctx, finding.Query{}, before.Add(time.Minute))
	if err != nil || len(items) != 2 || items[0].DatasetID != oldDataset || items[1].DatasetID != oldDataset {
		t.Fatalf("findings after the migration = %#v err=%v, want both with the old dataset id", items, err)
	}
	containers, err := store.ListContainers(ctx)
	if err != nil || len(containers) != 1 || containers[0].DatasetID != oldDataset {
		t.Fatalf("containers after the migration = %#v err=%v", containers, err)
	}
	if at, ok, err := store.LastReceivedAt(ctx, "fast"); err != nil || !ok || !at.Equal(before) {
		t.Fatalf("last fast sweep = %v ok=%v err=%v, want the pre-migration sweep", at, ok, err)
	}

	// 2. A local sweep run after the upgrade observes /mnt/media again and
	// lists a different container. /var is not covered, so it is untouched.
	after := before.Add(24 * time.Hour)
	runID := uuid.New()
	batch := finding.Batch{
		Observations: []finding.Observation{diskObservation(seeded.ID, "/mnt/media")},
		Inventories: []finding.ContainerInventory{{HostID: seeded.ID, Containers: []finding.Container{
			{HostID: seeded.ID, Name: "postgres", State: "running", Image: "postgres:17-alpine"},
		}}},
	}
	if err := store.Record(ctx, findingRecord(seeded, uuid.Nil, runID, after, batch)); err != nil {
		t.Fatalf("record a local run: %v", err)
	}
	items, err = store.ListFindings(ctx, finding.Query{}, after.Add(time.Minute))
	if err != nil || len(items) != 2 {
		t.Fatalf("findings after the run = %#v err=%v", items, err)
	}
	byID := map[string]finding.Finding{}
	for _, item := range items {
		byID[item.FindingID] = item
	}
	if byID[ongoingID].DatasetID != runID || !byID[ongoingID].LastSeen.Equal(after) {
		t.Fatalf("the re-observed finding reports %v, want the run id %v", byID[ongoingID].DatasetID, runID)
	}
	if byID[resolvedID].DatasetID != oldDataset || !byID[resolvedID].LastSeen.Equal(before) {
		t.Fatalf("the untouched finding reports %v, want its old dataset id %v", byID[resolvedID].DatasetID, oldDataset)
	}
	containers, err = store.ListContainers(ctx)
	if err != nil || len(containers) != 1 || containers[0].Name != "postgres" || containers[0].DatasetID != runID {
		t.Fatalf("containers after the run = %#v err=%v", containers, err)
	}
	var keptEvents int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM finding_events WHERE dataset_id = $1 AND run_id IS NULL`, oldDataset).Scan(&keptEvents); err != nil || keptEvents != 2 {
		t.Fatalf("%d pre-migration events keep their dataset id (err=%v), want 2", keptEvents, err)
	}

	// 3. Roll back to the previous build. Its reads work as they are, but a
	// row the local run wrote has no dataset id, which that build reports as
	// the all-zero UUID...
	gotFindings, err := readWithPreviousBuild(ctx, pool, previousBuildReadFindings)
	if err != nil || gotFindings[ongoingID] != uuid.Nil || gotFindings[resolvedID] != oldDataset {
		t.Fatalf("previous build's findings read before the rollback statements = %v err=%v", gotFindings, err)
	}
	// ...until the optional rollback statements have copied the run id over.
	for _, statement := range []string{
		`UPDATE findings            SET dataset_id = run_id WHERE dataset_id IS NULL`,
		`UPDATE container_inventory SET dataset_id = run_id WHERE dataset_id IS NULL`,
	} {
		if _, err := pool.Exec(ctx, statement); err != nil {
			t.Fatalf("rollback statement %q: %v", statement, err)
		}
	}
	gotFindings, err = readWithPreviousBuild(ctx, pool, previousBuildReadFindings)
	if err != nil || gotFindings[ongoingID] != runID || gotFindings[resolvedID] != oldDataset {
		t.Fatalf("previous build's findings read = %v err=%v", gotFindings, err)
	}
	gotContainers, err := readWithPreviousBuild(ctx, pool, previousBuildReadContainers)
	if err != nil || gotContainers["postgres"] != runID {
		t.Fatalf("previous build's containers read = %v err=%v", gotContainers, err)
	}
	// Its writes are accepted by the migrated schema as they are.
	newDataset := uuid.New()
	later := after.Add(5 * time.Minute)
	if err := pool.QueryRow(ctx, previousBuildInsertSweep, uuid.New(), "fast", newDataset, later, later, 1, "ok", "").Scan(&sweepID); err != nil {
		t.Fatalf("previous build's sweep insert: %v", err)
	}
	if _, err := pool.Exec(ctx, previousBuildUpdateFinding, ongoingID, later, newDataset); err != nil {
		t.Fatalf("previous build's finding update: %v", err)
	}
	if _, err := pool.Exec(ctx, previousBuildInsertFinding, finding.IDFor(seeded.ID, finding.CheckDiskPressure, "/home"), seeded.ID, "/home", "new", later, nil, newDataset); err != nil {
		t.Fatalf("previous build's finding insert: %v", err)
	}
	if _, err := pool.Exec(ctx, previousBuildInsertEvent, ongoingID, later, newDataset); err != nil {
		t.Fatalf("previous build's event insert: %v", err)
	}
	if _, err := pool.Exec(ctx, previousBuildInsertContainer, seeded.ID, "redis", newDataset, later); err != nil {
		t.Fatalf("previous build's container insert: %v", err)
	}
	// And this build reads what the previous one wrote: the dataset id wins
	// over the run id the row carried before the rollback.
	items, err = store.ListFindings(ctx, finding.Query{}, later.Add(time.Minute))
	if err != nil {
		t.Fatalf("list findings after the rollback writes: %v", err)
	}
	for _, item := range items {
		if item.FindingID == ongoingID && item.DatasetID != newDataset {
			t.Fatalf("finding rewritten by the previous build reports %v, want %v", item.DatasetID, newDataset)
		}
	}
}
