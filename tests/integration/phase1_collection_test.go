//go:build integration

// Package integration proves the collection and findings path end to end.
// The sweep command is a fake (it prints a committed fixture); every other
// piece -- the scheduler, the command runner, the sweep service, the rule
// packs, the HTTP handler and Postgres itself -- is the real code, assembled
// by the same app.NewHandlerAndServices that cmd/localirs calls. No other
// service is involved: nothing here listens for a delivery or fetches a
// document from anywhere.
//
// What this test deliberately does NOT prove: report rendering, notification,
// or a Kuma trigger.
package integration

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"localirs/internal/app"
	"localirs/internal/collect"
	"localirs/internal/finding"
	"localirs/internal/host"
	"localirs/internal/inventory"
	"localirs/internal/storage"
	"localirs/internal/sweep"
)

const defaultTestDatabase = "postgres://localirs:localirs@127.0.0.1:55433/localirs?sslmode=disable"

// newTestPool opens a pool against an isolated schema and applies every
// migration to it. This mirrors internal/storage/migrations_test.go's helper
// of the same name -- that one is unexported in package storage_test and
// cannot be imported from here.
func newTestPool(t *testing.T) (context.Context, *pgxpool.Pool) {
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

	if err := storage.ApplyMigrations(ctx, pool); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}
	return ctx, pool
}

func seedFixtureHosts(t *testing.T, ctx context.Context, hostsSvc *host.Service, raw []byte) {
	t.Helper()

	payload, err := sweep.Parse(raw)
	if err != nil {
		t.Fatalf("parse fixture for host seeding: %v", err)
	}

	names := make([]string, 0, len(payload.Hosts))
	for name := range payload.Hosts {
		names = append(names, name)
	}
	sort.Strings(names)

	entries := make([]inventory.Entry, 0, len(names))
	for _, name := range names {
		entries = append(entries, inventory.Entry{Name: name, Kind: "guest"})
	}
	if _, err := hostsSvc.Reconcile(ctx, entries); err != nil {
		t.Fatalf("seed fixture hosts: %v", err)
	}
}

const testToken = "test-bearer-token"

// fixturePath returns the absolute path of a committed sweep fixture.
func fixturePath(t *testing.T, name string) string {
	t.Helper()
	path, err := filepath.Abs(filepath.Join("..", "..", "testdata", name))
	if err != nil {
		t.Fatalf("resolve fixture %s: %v", name, err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("fixture %s: %v", name, err)
	}
	return path
}

// testConfig is a configuration whose sweep commands print the committed
// fixtures. The intervals and timeouts are the defaults.
func testConfig(t *testing.T) app.Config {
	t.Helper()
	return app.Config{
		AuthToken:           testToken,
		FastSweep:           app.SweepConfig{Command: "cat '" + fixturePath(t, "sweep-fast-fixture.json") + "'", Interval: app.DefaultFastSweepInterval, Timeout: app.DefaultFastSweepTimeout},
		SlowSweep:           app.SweepConfig{Command: "cat '" + fixturePath(t, "sweep-slow-fixture.json") + "'", Interval: app.DefaultSlowSweepInterval, Timeout: app.DefaultSlowSweepTimeout},
		SweepMaxOutputBytes: app.DefaultSweepMaxOutputBytes,
		SweepStaleFactor:    app.DefaultSweepStaleFactor,
	}
}

func specFor(t *testing.T, cfg app.Config, name string) collect.Spec {
	t.Helper()
	for _, spec := range app.SweepSpecs(cfg, nil) {
		if spec.Sweep == name {
			return spec
		}
	}
	t.Fatalf("no %s sweep in the configuration", name)
	return collect.Spec{}
}

type healthSweep struct {
	Sweep          string  `json:"sweep"`
	LastReceivedAt *string `json:"last_received_at"`
	Stale          bool    `json:"stale"`
	LastRun        *struct {
		StartedAt  string `json:"started_at"`
		FinishedAt string `json:"finished_at"`
		Status     string `json:"status"`
	} `json:"last_run"`
}

// health reads /healthz, which answers without a token, and returns the
// sweeps it reports by name.
func health(t *testing.T, handler http.Handler) map[string]healthSweep {
	t.Helper()
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("healthz status = %d, want %d; body: %s", rec.Code, http.StatusOK, rec.Body.String())
	}
	var body struct {
		Status string        `json:"status"`
		Sweeps []healthSweep `json:"sweeps"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode healthz body: %v; body: %s", err, rec.Body.String())
	}
	byName := make(map[string]healthSweep, len(body.Sweeps))
	for _, item := range body.Sweeps {
		byName[item.Sweep] = item
	}
	return byName
}

func getJSON(t *testing.T, handler http.Handler, path string, into any) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("Authorization", "Bearer "+testToken)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s status = %d; body: %s", path, rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), into); err != nil {
		t.Fatalf("decode GET %s: %v; body: %s", path, err, rec.Body.String())
	}
}

func TestPhase1CollectionEndToEnd(t *testing.T) {
	ctx, pool := newTestPool(t)
	store := storage.NewPostgres(pool)
	cfg := testConfig(t)
	handler, services, err := app.NewHandlerAndServices(cfg, pool, nil)
	if err != nil {
		t.Fatalf("assemble services: %v", err)
	}

	// Seed the registry with every host name the fast fixture reports, so
	// its run resolves every host and lands as "ok". The partial path -- an
	// unknown host in a good document -- is internal/sweep's own test
	// suite's job, not this one's.
	if _, err := services.Hosts.Reconcile(ctx, []inventory.Entry{
		{Name: "serviceStore", Kind: "guest"},
		{Name: "mediabox", Kind: "standalone"},
		{Name: "botbox", Kind: "guest"},
	}); err != nil {
		t.Fatalf("seed registry: %v", err)
	}

	// --- Before any run, both sweeps are reported, stale and never run. ---
	for name, item := range health(t, handler) {
		if !item.Stale || item.LastReceivedAt != nil || item.LastRun != nil {
			t.Fatalf("%s sweep before any run = %+v, want stale with no document and no run", name, item)
		}
	}

	// --- One scheduled run of each sweep. ---
	fastRun := services.Scheduler.RunOnce(ctx, specFor(t, cfg, "fast"))
	if fastRun.Status != sweep.RunOK || fastRun.ExitCode == nil || *fastRun.ExitCode != 0 || fastRun.OutputBytes == 0 {
		t.Fatalf("fast run = %+v, want ok with exit code 0 and some output", fastRun)
	}
	slowRun := services.Scheduler.RunOnce(ctx, specFor(t, cfg, "slow"))
	if slowRun.Status != sweep.RunOK {
		t.Fatalf("slow run = %+v, want ok", slowRun)
	}

	findings, err := store.ListFindings(ctx, finding.Query{}, time.Now().UTC())
	if err != nil {
		t.Fatalf("list findings after both runs: %v", err)
	}
	if len(findings) != 6 {
		t.Fatalf("findings after both fixtures = %d, want 6 current findings after lifecycle collapse", len(findings))
	}
	runsSeen := map[uuid.UUID]bool{}
	for _, item := range findings {
		runsSeen[item.DatasetID] = true
	}
	if len(runsSeen) != 2 || !runsSeen[fastRun.ID] || !runsSeen[slowRun.ID] {
		t.Fatalf("findings cite runs %v, want exactly the fast run %s and the slow run %s", runsSeen, fastRun.ID, slowRun.ID)
	}

	// --- The API reports the run id in the dataset_id field. ---
	var listed []struct {
		FindingID string `json:"finding_id"`
		DatasetID string `json:"dataset_id"`
	}
	getJSON(t, handler, "/api/v1/findings", &listed)
	if len(listed) != 6 {
		t.Fatalf("the findings API returned %d findings after both runs, want 6", len(listed))
	}
	for _, item := range listed {
		if item.DatasetID != fastRun.ID.String() && item.DatasetID != slowRun.ID.String() {
			t.Fatalf("finding %s has dataset_id %q, want one of the two run ids", item.FindingID, item.DatasetID)
		}
	}

	// --- The fast fixture's Compose labels reach the container inventory. ---
	var containers struct {
		Items []struct {
			Host              string `json:"host"`
			Name              string `json:"name"`
			Image             string `json:"image"`
			ComposeWorkingDir string `json:"compose_working_dir"`
			ComposeService    string `json:"compose_service"`
			DatasetID         string `json:"dataset_id"`
		} `json:"items"`
	}
	getJSON(t, handler, "/api/v1/containers", &containers)
	if len(containers.Items) != 2 || containers.Items[0].Host != "serviceStore" || containers.Items[0].Name != "nginx" ||
		containers.Items[1].Image != "postgres:17-alpine" || containers.Items[1].ComposeWorkingDir != "/opt/stacks/web" ||
		containers.Items[1].ComposeService != "db" {
		t.Fatalf("container inventory = %+v, want serviceStore's two Compose containers", containers.Items)
	}

	// --- The fast run's sweep row. ---
	var sweepID uuid.UUID
	var outcome string
	var hostCount int
	var sweepErr *string
	var collectedAt *time.Time
	var datasetID *uuid.UUID
	if err := pool.QueryRow(ctx, `
		SELECT id, outcome, host_count, error, collected_at, dataset_id FROM sweeps WHERE run_id = $1
	`, fastRun.ID).Scan(&sweepID, &outcome, &hostCount, &sweepErr, &collectedAt, &datasetID); err != nil {
		t.Fatalf("query sweep row: %v", err)
	}
	if outcome != sweep.OutcomeOK {
		t.Errorf("outcome = %q, want %q (every fixture host is registered)", outcome, sweep.OutcomeOK)
	}
	if hostCount != 3 {
		t.Errorf("host_count = %d, want 3", hostCount)
	}
	if sweepErr != nil && *sweepErr != "" {
		t.Errorf("error = %q, want empty for an ok outcome", *sweepErr)
	}
	if collectedAt == nil || !collectedAt.Equal(fastRun.FinishedAt.Truncate(time.Microsecond)) {
		t.Errorf("collected_at = %v, want the time the command finished (%v)", collectedAt, fastRun.FinishedAt)
	}
	if datasetID != nil {
		t.Errorf("dataset_id = %v, want NULL for a run LocalIRS made itself", datasetID)
	}

	var sweepHostRows int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM sweep_hosts WHERE sweep_id = $1`, sweepID).Scan(&sweepHostRows); err != nil {
		t.Fatalf("count sweep_hosts: %v", err)
	}
	if sweepHostRows != 3 {
		t.Errorf("sweep_hosts rows = %d, want 3 (one per known fixture host)", sweepHostRows)
	}

	// --- A second run of the same sweep is a new run with its own row. ---
	secondFast := services.Scheduler.RunOnce(ctx, specFor(t, cfg, "fast"))
	if secondFast.Status != sweep.RunOK || secondFast.ID == fastRun.ID {
		t.Fatalf("second fast run = %+v, want ok with a new run id", secondFast)
	}
	var totalSweeps int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM sweeps`).Scan(&totalSweeps); err != nil {
		t.Fatalf("count sweeps: %v", err)
	}
	if totalSweeps != 3 {
		t.Fatalf("sweeps rows after three runs = %d, want 3", totalSweeps)
	}

	// --- A document that fails to parse is still recorded, durably. ---
	badPath := filepath.Join(t.TempDir(), "bad.json")
	const badPayload = `{"schema":"localirs.sweep.v0","sweep":"fast","hosts":{"botbox":{"reachable":false,"checks":{}}}}`
	if err := os.WriteFile(badPath, []byte(badPayload), 0o600); err != nil {
		t.Fatalf("write bad document: %v", err)
	}
	badSpec := specFor(t, cfg, "fast")
	badSpec.Command = "cat '" + badPath + "'"
	invalidRun := services.Scheduler.RunOnce(ctx, badSpec)
	if invalidRun.Status != sweep.RunInvalid || invalidRun.Error == "" {
		t.Fatalf("run with a bad document = %+v, want invalid with an explanation", invalidRun)
	}
	var invalidOutcome string
	var invalidErr *string
	if err := pool.QueryRow(ctx, `SELECT outcome, error FROM sweeps WHERE run_id = $1`, invalidRun.ID).Scan(&invalidOutcome, &invalidErr); err != nil {
		t.Fatalf("query invalid sweep row: %v", err)
	}
	if invalidOutcome != sweep.OutcomeInvalid {
		t.Errorf("invalid run outcome = %q, want %q", invalidOutcome, sweep.OutcomeInvalid)
	}
	if invalidErr == nil || *invalidErr == "" {
		t.Error("invalid run error column is empty, want a non-empty explanation")
	}

	// --- A command that fails stores no sweep, and the run says why. ---
	failSpec := specFor(t, cfg, "slow")
	failSpec.Command = "echo 'inventory unreachable' >&2; exit 3"
	failedRun := services.Scheduler.RunOnce(ctx, failSpec)
	if failedRun.Status != sweep.RunFailed || failedRun.ExitCode == nil || *failedRun.ExitCode != 3 {
		t.Fatalf("failed run = %+v, want failed with exit code 3", failedRun)
	}
	var failedSweeps int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM sweeps WHERE run_id = $1`, failedRun.ID).Scan(&failedSweeps); err != nil || failedSweeps != 0 {
		t.Fatalf("a failed command stored %d sweeps (err=%v), want 0", failedSweeps, err)
	}
	var storedStatus, storedError string
	if err := pool.QueryRow(ctx, `SELECT status, COALESCE(error, '') FROM sweep_runs WHERE id = $1`, failedRun.ID).Scan(&storedStatus, &storedError); err != nil {
		t.Fatalf("query failed run: %v", err)
	}
	if storedStatus != sweep.RunFailed || storedError == "" {
		t.Fatalf("stored failed run = %q %q, want failed with the command's stderr", storedStatus, storedError)
	}

	// --- /healthz: both sweeps have a document and are fresh; each reports
	// how its last run ended, which for slow is the failure just above. ---
	got := health(t, handler)
	fast, slow := got["fast"], got["slow"]
	if fast.Stale || fast.LastReceivedAt == nil {
		t.Errorf("fast sweep = %+v, want fresh with a timestamp", fast)
	}
	if fast.LastRun == nil || fast.LastRun.Status != sweep.RunInvalid {
		t.Errorf("fast last_run = %+v, want the invalid run", fast.LastRun)
	}
	if slow.Stale || slow.LastReceivedAt == nil {
		t.Errorf("slow sweep = %+v, want fresh with a timestamp", slow)
	}
	if slow.LastRun == nil || slow.LastRun.Status != sweep.RunFailed {
		t.Errorf("slow last_run = %+v, want the failed run", slow.LastRun)
	}
}

// TestTheSchedulerCollectsBothSweepsOnAFreshDatabase runs the scheduler's
// own loops, as cmd/localirs does: with nothing stored, both sweeps are due
// at once, and stopping the scheduler returns.
func TestTheSchedulerCollectsBothSweepsOnAFreshDatabase(t *testing.T) {
	ctx, pool := newTestPool(t)
	cfg := testConfig(t)
	handler, services, err := app.NewHandlerAndServices(cfg, pool, nil)
	if err != nil {
		t.Fatalf("assemble services: %v", err)
	}
	fastFixture, err := os.ReadFile(fixturePath(t, "sweep-fast-fixture.json"))
	if err != nil {
		t.Fatalf("read fast fixture: %v", err)
	}
	seedFixtureHosts(t, ctx, services.Hosts, fastFixture)

	runCtx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		services.Scheduler.Run(runCtx)
	}()

	deadline := time.Now().Add(20 * time.Second)
	for {
		var okRuns int
		if err := pool.QueryRow(ctx, `SELECT count(DISTINCT sweep) FROM sweep_runs WHERE status = 'ok'`).Scan(&okRuns); err != nil {
			t.Fatalf("count runs: %v", err)
		}
		if okRuns == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the scheduler finished %d of 2 sweeps within 20s of starting", okRuns)
		}
		time.Sleep(50 * time.Millisecond)
	}
	stop()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the scheduler did not stop within 10s of its context ending")
	}

	// Both were due once and are not due again for an interval: one run each.
	var runs, sweeps int
	if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM sweep_runs), (SELECT count(*) FROM sweeps)`).Scan(&runs, &sweeps); err != nil {
		t.Fatalf("count rows: %v", err)
	}
	if runs != 2 || sweeps != 2 {
		t.Fatalf("after one start: %d runs and %d sweeps, want 2 and 2", runs, sweeps)
	}
	for name, item := range health(t, handler) {
		if item.Stale || item.LastRun == nil || item.LastRun.Status != sweep.RunOK {
			t.Fatalf("%s sweep after the scheduler ran = %+v, want fresh with an ok run", name, item)
		}
	}
}

func TestPhase1CollectionSlowFixtureFindingsLinkToTheirRun(t *testing.T) {
	ctx, pool := newTestPool(t)
	store := storage.NewPostgres(pool)
	cfg := testConfig(t)
	_, services, err := app.NewHandlerAndServices(cfg, pool, nil)
	if err != nil {
		t.Fatalf("assemble services: %v", err)
	}
	// The fixture's backup times are judged against the time the sweep was
	// collected, so this scheduler runs on a fixed clock one day after them.
	collectedAt := time.Date(2026, time.August, 30, 0, 0, 0, 0, time.UTC)
	scheduler, err := collect.NewScheduler(app.SweepSpecs(cfg, nil), collect.ExecRunner{MaxOutputBytes: cfg.SweepMaxOutputBytes},
		services.Sweeps, store, collect.Options{Now: func() time.Time { return collectedAt }})
	if err != nil {
		t.Fatalf("build scheduler: %v", err)
	}

	slowFixture, err := os.ReadFile(fixturePath(t, "sweep-slow-fixture.json"))
	if err != nil {
		t.Fatalf("read slow fixture: %v", err)
	}
	seedFixtureHosts(t, ctx, services.Hosts, slowFixture)
	slowRun := scheduler.RunOnce(ctx, specFor(t, cfg, "slow"))
	if slowRun.Status != sweep.RunOK {
		t.Fatalf("slow run = %+v, want ok", slowRun)
	}

	findings, err := store.ListFindings(ctx, finding.Query{}, collectedAt.Add(time.Hour))
	if err != nil {
		t.Fatalf("list slow findings: %v", err)
	}

	for _, check := range finding.ImageChecks {
		images, err := store.ListFindings(ctx, finding.Query{Check: check}, collectedAt.Add(time.Hour))
		if err != nil {
			t.Fatalf("list %s findings: %v", check, err)
		}
		findings = append(findings, images...)
	}

	counts := map[string]int{}
	for _, item := range findings {
		if item.DatasetID != slowRun.ID {
			t.Fatalf("finding %s run = %s, want %s", item.FindingID, item.DatasetID, slowRun.ID)
		}
		counts[item.Check]++
	}

	wantCounts := map[string]int{
		finding.CheckOSEOL:           2,
		finding.CheckSecurityUpdates: 4,
		finding.CheckRebootRequired:  3,
		finding.CheckImageStale:      2,
		finding.CheckImageCVE:        2, // one image with two CVEs, one unavailable marker
		finding.CheckZpoolHealth:     1,
	}
	if len(counts) != len(wantCounts) {
		t.Fatalf("slow finding checks = %#v, want %#v", counts, wantCounts)
	}
	for check, want := range wantCounts {
		if counts[check] != want {
			t.Fatalf("slow finding count for %s = %d, want %d (len=%d counts=%#v)", check, counts[check], want, len(findings), counts)
		}
	}
	if len(findings) != 14 {
		t.Fatalf("slow fixture findings = %d, want 14 (counts %#v)", len(findings), counts)
	}

}
