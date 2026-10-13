//go:build integration

// Package integration proves the collection and findings path end to end: a
// fake Paimon stands in for the real service, and every other piece --
// bootstrap, the sweep service, the fast rule pack, the HTTP handler, and
// Postgres itself -- is the real code from Phase 1b, wired the same way
// cmd/localirs wires it.
//
// What this test deliberately does NOT prove: report rendering, notification,
// or a Kuma trigger. Those remain later slices; this test proves collection,
// catch-up, finding evaluation, and idempotent delivery together.
package integration

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"localirs/internal/app"
	"localirs/internal/auth"
	"localirs/internal/bootstrap"
	"localirs/internal/finding"
	"localirs/internal/host"
	"localirs/internal/httpapi"
	"localirs/internal/inventory"
	"localirs/internal/paimon"
	"localirs/internal/rules"
	"localirs/internal/storage"
	"localirs/internal/sweep"
	localirssync "localirs/internal/sync"
)

const defaultTestDatabase = "postgres://localirs:localirs@127.0.0.1:55433/localirs?sslmode=disable"

// newTestPool opens a pool against an isolated schema and applies every
// migration to it. This mirrors internal/storage/migrations_test.go's helper
// of the same name exactly -- that one is unexported in package storage_test
// and cannot be imported from here, and Task 11 does not get to change
// production code to expose it, so the pattern is duplicated rather than
// invented anew.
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

// fakePaimon is a minimal Paimon stand-in serving exactly the routes
// internal/paimon.Client calls: source and subscription creation and
// listing, and raw dataset fetch. It uses the real wire structs from
// internal/paimon so a shape mismatch between the client's request and this
// server's expectation is a compile error, not a silent pass.
//
// Unlike bootstrap's own tests, which fake the SourceAndSubscriptionAPI
// interface directly, this stands up an httptest.Server: the point of this
// test is to prove the whole chain, wire format included, not just the
// matching logic Task 6 and Task 9 already cover in isolation.
type fakePaimon struct {
	mu            sync.Mutex
	sources       []paimon.Source
	subscriptions []paimon.Subscription
	datasets      map[uuid.UUID][]byte
	sourceIDs     map[uuid.UUID]uuid.UUID
	// receivedAt holds each dataset's own collection timestamp, served back
	// by GET /api/v1/datasets/{id} the way real Paimon would -- this is what
	// proves internal/sweep.Service's collected_at comes from Paimon's
	// metadata rather than always falling back to the ingest clock.
	receivedAt map[uuid.UUID]time.Time
}

func newFakePaimon() *fakePaimon {
	return &fakePaimon{
		datasets:   make(map[uuid.UUID][]byte),
		sourceIDs:  make(map[uuid.UUID]uuid.UUID),
		receivedAt: make(map[uuid.UUID]time.Time),
	}
}

// putDataset registers a document's raw bytes under a fresh dataset id and
// returns it, the way a real sweep run landing in Paimon would. Its
// metadata reports receivedAt as its collection time, matching a real,
// promptly delivered sweep.
func (f *fakePaimon) putDataset(raw []byte) uuid.UUID {
	return f.putDatasetCollectedAt(raw, time.Now().UTC())
}

// putDatasetCollectedAt is putDataset with an explicit collection time, for
// a test that needs to prove collected_at is read from Paimon rather than
// stamped at ingest.
func (f *fakePaimon) putDatasetCollectedAt(raw []byte, collectedAt time.Time) uuid.UUID {
	f.mu.Lock()
	defer f.mu.Unlock()
	id := uuid.New()
	f.datasets[id] = append([]byte(nil), raw...)
	var sourceID uuid.UUID
	if len(f.sources) > 0 {
		sourceID = f.sources[0].ID
	}
	f.sourceIDs[id] = sourceID
	f.receivedAt[id] = collectedAt
	return id
}

func (f *fakePaimon) putDatasetForSourceCollectedAt(raw []byte, sourceID uuid.UUID, collectedAt time.Time) uuid.UUID {
	f.mu.Lock()
	defer f.mu.Unlock()
	id := uuid.New()
	f.datasets[id] = append([]byte(nil), raw...)
	f.sourceIDs[id] = sourceID
	f.receivedAt[id] = collectedAt
	return id
}

func (f *fakePaimon) sourceForSweep(sweep string) (paimon.Source, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, source := range f.sources {
		if source.Labels["sweep"] == sweep {
			return source, true
		}
	}
	return paimon.Source{}, false
}

func (f *fakePaimon) subscriptionsForSource(sourceID uuid.UUID) []paimon.Subscription {
	f.mu.Lock()
	defer f.mu.Unlock()
	matched := make([]paimon.Subscription, 0, 1)
	for _, subscription := range f.subscriptions {
		if subscription.SourceID != nil && *subscription.SourceID == sourceID {
			matched = append(matched, subscription)
		}
	}
	return matched
}

func (f *fakePaimon) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/sources", f.createSource)
	mux.HandleFunc("GET /api/v1/sources", f.listSources)
	mux.HandleFunc("POST /api/v1/subscriptions", f.createSubscription)
	mux.HandleFunc("GET /api/v1/subscriptions", f.listSubscriptions)
	mux.HandleFunc("GET /api/v1/datasets", f.listDatasets)
	mux.HandleFunc("GET /api/v1/datasets/{id}", f.datasetMetadata)
	mux.HandleFunc("GET /api/v1/datasets/{id}/raw", f.datasetRaw)
	return mux
}

func (f *fakePaimon) createSource(w http.ResponseWriter, r *http.Request) {
	var input paimon.CreateSourceInput
	if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	source := paimon.Source{
		ID:            uuid.New(),
		Name:          input.Name,
		ConnectorType: input.ConnectorType,
		Labels:        input.Labels,
	}
	f.mu.Lock()
	f.sources = append(f.sources, source)
	f.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(source)
}

// listSources filters by every "label" query parameter, matching the real
// Paimon contract that internal/paimon.Client.ListSources and bootstrap's
// own doc comments describe: a returned row carries every requested label.
// A fake that ignored the filter and always returned everything would let
// the "nothing on the second run" assertion pass for the wrong reason.
func (f *fakePaimon) listSources(w http.ResponseWriter, r *http.Request) {
	labels := map[string]string{}
	for _, raw := range r.URL.Query()["label"] {
		key, value, ok := strings.Cut(raw, "=")
		if ok {
			labels[key] = value
		}
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	matched := make([]paimon.Source, 0)
	for _, source := range f.sources {
		match := true
		for key, value := range labels {
			if source.Labels[key] != value {
				match = false
				break
			}
		}
		if match {
			matched = append(matched, source)
		}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(matched)
}

func (f *fakePaimon) createSubscription(w http.ResponseWriter, r *http.Request) {
	var input paimon.CreateSubscriptionInput
	if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	var sourceID *uuid.UUID
	if input.SourceID != nil {
		parsed, err := uuid.Parse(*input.SourceID)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		sourceID = &parsed
	}
	subscription := paimon.Subscription{
		ID:       uuid.New(),
		URL:      input.URL,
		Events:   input.Events,
		SourceID: sourceID,
	}
	f.mu.Lock()
	f.subscriptions = append(f.subscriptions, subscription)
	f.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(subscription)
}

// listSubscriptions returns every subscription, unfiltered -- matching
// internal/paimon.Client.ListSubscriptions's own doc comment that Paimon
// takes no filter here, and bootstrap.ensureSubscription does the URL-plus-
// event match client-side.
func (f *fakePaimon) listSubscriptions(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(f.subscriptions)
}

func (f *fakePaimon) listDatasets(w http.ResponseWriter, r *http.Request) {
	sourceID, err := uuid.Parse(r.URL.Query().Get("source_id"))
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	limit := 100
	if raw := r.URL.Query().Get("limit"); raw != "" {
		limit, err = strconv.Atoi(raw)
		if err != nil || limit < 1 {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
	}
	offset := 0
	if raw := r.URL.Query().Get("cursor"); raw != "" {
		offset, err = strconv.Atoi(raw)
		if err != nil || offset < 0 {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
	}

	f.mu.Lock()
	items := make([]paimon.DatasetMetadata, 0)
	for id, collectedAt := range f.receivedAt {
		if f.sourceIDs[id] == sourceID {
			items = append(items, paimon.DatasetMetadata{ID: id, SourceID: sourceID, ReceivedAt: collectedAt})
		}
	}
	f.mu.Unlock()
	sort.Slice(items, func(i, j int) bool {
		if !items[i].ReceivedAt.Equal(items[j].ReceivedAt) {
			return items[i].ReceivedAt.After(items[j].ReceivedAt)
		}
		return string(items[i].ID[:]) > string(items[j].ID[:])
	})
	if offset > len(items) {
		offset = len(items)
	}
	end := offset + limit
	if end > len(items) {
		end = len(items)
	}
	next := ""
	if end < len(items) {
		next = strconv.Itoa(end)
	}
	response := struct {
		Items      []paimon.DatasetMetadata `json:"items"`
		NextCursor string                   `json:"next_cursor"`
	}{Items: items[offset:end], NextCursor: next}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(response)
}

// datasetMetadata serves GET /api/v1/datasets/{id}, the route
// internal/paimon.Client.DatasetMetadata calls. It answers with the real
// paimon.DatasetMetadata wire shape so a mismatch between what the client
// sends and what this fake returns is a compile error, matching this file's
// own stated goal of proving the wire format, not just the matching logic.
func (f *fakePaimon) datasetMetadata(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	receivedAt, ok := f.receivedAt[id]
	sourceID := f.sourceIDs[id]
	f.mu.Unlock()
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(paimon.DatasetMetadata{
		ID:         id,
		SourceID:   sourceID,
		ReceivedAt: receivedAt,
	})
}

func (f *fakePaimon) datasetRaw(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	raw, ok := f.datasets[id]
	f.mu.Unlock()
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	_, _ = w.Write(raw)
}

// postWebhook drives a delivery through the real handler exactly as Paimon
// would: a POST to /webhooks/paimon carrying the dataset id and status.
func postWebhook(t *testing.T, handler http.Handler, datasetID uuid.UUID, status string) *httptest.ResponseRecorder {
	t.Helper()
	body := `{"event":"dataset.discovered","dataset_id":"` + datasetID.String() + `","status":"` + status + `"}`
	req := httptest.NewRequest(http.MethodPost, "/webhooks/paimon", strings.NewReader(body))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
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

func TestPhase1CollectionEndToEnd(t *testing.T) {
	ctx, pool := newTestPool(t)
	store := storage.NewPostgres(pool)

	// Seed the registry with every host name the fixture reports, so a
	// delivery for it resolves every host and lands as "ok". Task 11's brief
	// asks to be deliberate about ok vs. partial rather than accidental about
	// it: this test proves the ok path, and the partial path -- an unknown
	// host in a good payload -- is internal/sweep.Service's own test suite's
	// job, not this one's.
	hostsSvc := host.NewService(store, nil, nil)
	if _, err := hostsSvc.Reconcile(ctx, []inventory.Entry{
		{Name: "serviceStore", Kind: "guest"},
		{Name: "mediabox", Kind: "standalone"},
		{Name: "botbox", Kind: "guest"},
	}); err != nil {
		t.Fatalf("seed registry: %v", err)
	}

	fake := newFakePaimon()
	server := httptest.NewServer(fake.handler())
	t.Cleanup(server.Close)

	paimonClient := paimon.NewClient(server.URL, "test-paimon-token", server.Client())
	const webhookURL = "http://localirs.test/webhooks/paimon"

	// --- Bootstrap: first run registers, second run finds. ---
	first, err := bootstrap.Ensure(ctx, paimonClient, bootstrap.Options{WebhookURL: webhookURL})
	if err != nil {
		t.Fatalf("first Ensure: %v", err)
	}
	if len(first.Sources) != 2 {
		t.Fatalf("first Ensure sources = %d, want 2", len(first.Sources))
	}
	if len(first.Subscriptions) != 2 {
		t.Fatalf("first Ensure subscriptions = %d, want 2", len(first.Subscriptions))
	}
	for _, sweepName := range []string{"fast", "slow"} {
		source, ok := fake.sourceForSweep(sweepName)
		if !ok {
			t.Fatalf("first Ensure did not create the %s source", sweepName)
		}
		if first.Sources[sweepName] != source.ID {
			t.Fatalf("first Ensure source %q = %s, want %s", sweepName, first.Sources[sweepName], source.ID)
		}
		subscriptions := fake.subscriptionsForSource(source.ID)
		if len(subscriptions) != 1 {
			t.Fatalf("first Ensure subscriptions for %s source = %d, want 1", sweepName, len(subscriptions))
		}
		if first.Subscriptions[sweepName] != subscriptions[0].ID {
			t.Fatalf("first Ensure subscription %q = %s, want %s", sweepName, first.Subscriptions[sweepName], subscriptions[0].ID)
		}
	}

	// The second run is the point: a fake whose list endpoints return
	// exactly what the first run created is what proves the label-and-URL
	// matching works, rather than a fake that always answers empty.
	second, err := bootstrap.Ensure(ctx, paimonClient, bootstrap.Options{WebhookURL: webhookURL})
	if err != nil {
		t.Fatalf("second Ensure: %v", err)
	}
	for _, sweepName := range []string{"fast", "slow"} {
		if second.Sources[sweepName] != first.Sources[sweepName] {
			t.Errorf("second Ensure matched %s source %s, want %s", sweepName, second.Sources[sweepName], first.Sources[sweepName])
		}
		if second.Subscriptions[sweepName] != first.Subscriptions[sweepName] {
			t.Errorf("second Ensure matched %s subscription %s, want %s", sweepName, second.Subscriptions[sweepName], first.Subscriptions[sweepName])
		}
	}

	// --- Assemble the real HTTP handler on the real services. ---
	sweepsSvc := sweep.NewService(paimonClient, store, store, nil, nil, nil).WithEvaluator(rules.NewService(store))
	syncSvc := localirssync.NewService(paimonClient, sweepsSvc, store, nil)
	syncSvc.SetSourceIDs(first.Sources)
	validator, err := auth.New("test-bearer-token")
	if err != nil {
		t.Fatalf("auth.New: %v", err)
	}
	handler := httpapi.NewHandler(httpapi.Dependencies{
		Auth:           validator,
		Sweeps:         sweepsSvc,
		Findings:       store,
		Containers:     store,
		Deliverer:      syncSvc,
		WebhookSecret:  "", // unauthenticated delivery, the supported trusted-network mode
		SweepIntervals: app.SweepIntervals(),
		StaleFactor:    app.DefaultSweepStaleFactor,
	})

	// --- A webhook delivery for the committed fixture. ---
	fixture, err := os.ReadFile("../../testdata/sweep-fast-fixture.json")
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	fastDatasetID := fake.putDatasetForSourceCollectedAt(fixture, first.Sources["fast"], time.Now().UTC().Add(-2*time.Minute))
	slowFixture, err := os.ReadFile("../../testdata/sweep-slow-fixture.json")
	if err != nil {
		t.Fatalf("read slow fixture: %v", err)
	}
	slowDatasetID := fake.putDatasetForSourceCollectedAt(slowFixture, first.Sources["slow"], time.Now().UTC().Add(-time.Minute))
	if err := syncSvc.CatchUp(ctx); err != nil {
		t.Fatalf("startup catch-up: %v", err)
	}
	findings, err := store.ListFindings(ctx, finding.Query{}, time.Now().UTC())
	if err != nil {
		t.Fatalf("list findings after catch-up: %v", err)
	}
	if len(findings) != 8 {
		t.Fatalf("findings after fixture catch-up = %d, want 8 current findings after lifecycle collapse", len(findings))
	}
	datasetsSeen := map[uuid.UUID]bool{}
	for _, item := range findings {
		datasetsSeen[item.DatasetID] = true
	}
	if len(datasetsSeen) != 2 {
		t.Fatalf("findings cite %d datasets, want 2 current datasets after lifecycle collapse", len(datasetsSeen))
	}

	var caughtUpSweeps int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM sweeps WHERE dataset_id = ANY($1)`, []uuid.UUID{fastDatasetID, slowDatasetID}).Scan(&caughtUpSweeps); err != nil {
		t.Fatalf("count catch-up sweeps: %v", err)
	}
	if caughtUpSweeps != 2 {
		t.Fatalf("catch-up sweep rows = %d, want 2", caughtUpSweeps)
	}

	// --- The fast fixture's Compose labels reach the container inventory. ---
	containersReq := httptest.NewRequest(http.MethodGet, "/api/v1/containers", nil)
	containersReq.Header.Set("Authorization", "Bearer test-bearer-token")
	containersRec := httptest.NewRecorder()
	handler.ServeHTTP(containersRec, containersReq)
	var inventory struct {
		Items []struct {
			Host              string `json:"host"`
			Name              string `json:"name"`
			Image             string `json:"image"`
			ComposeWorkingDir string `json:"compose_working_dir"`
			ComposeService    string `json:"compose_service"`
		} `json:"items"`
	}
	if containersRec.Code != http.StatusOK {
		t.Fatalf("containers status = %d; body: %s", containersRec.Code, containersRec.Body.String())
	}
	if err := json.Unmarshal(containersRec.Body.Bytes(), &inventory); err != nil {
		t.Fatalf("decode containers: %v", err)
	}
	if len(inventory.Items) != 2 || inventory.Items[0].Host != "serviceStore" || inventory.Items[0].Name != "nginx" ||
		inventory.Items[1].Image != "postgres:17-alpine" || inventory.Items[1].ComposeWorkingDir != "/opt/stacks/web" ||
		inventory.Items[1].ComposeService != "db" {
		t.Fatalf("container inventory = %+v, want serviceStore's two Compose containers", inventory.Items)
	}

	rec := postWebhook(t, handler, fastDatasetID, "complete")
	if rec.Code != http.StatusNoContent {
		t.Fatalf("first delivery status = %d, want %d; body: %s", rec.Code, http.StatusNoContent, rec.Body.String())
	}

	var sweepID uuid.UUID
	var outcome string
	var hostCount int
	var sweepErr *string
	if err := pool.QueryRow(ctx, `
		SELECT id, outcome, host_count, error FROM sweeps WHERE dataset_id = $1
	`, fastDatasetID).Scan(&sweepID, &outcome, &hostCount, &sweepErr); err != nil {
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

	// collected_at must be populated from the fake Paimon's own
	// DatasetMetadata, proving the real wire path (GET
	// /api/v1/datasets/{id}), not just that some fallback filled it in.
	var collectedAt *time.Time
	if err := pool.QueryRow(ctx, `SELECT collected_at FROM sweeps WHERE dataset_id = $1`, fastDatasetID).Scan(&collectedAt); err != nil {
		t.Fatalf("query collected_at: %v", err)
	}
	if collectedAt == nil {
		t.Fatal("collected_at is null, want it populated from Paimon's dataset metadata")
	}

	var sweepHostRows int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM sweep_hosts WHERE sweep_id = $1`, sweepID).Scan(&sweepHostRows); err != nil {
		t.Fatalf("count sweep_hosts: %v", err)
	}
	if sweepHostRows != 3 {
		t.Errorf("sweep_hosts rows = %d, want 3 (one per known fixture host)", sweepHostRows)
	}

	var totalSweeps int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM sweeps`).Scan(&totalSweeps); err != nil {
		t.Fatalf("count sweeps: %v", err)
	}
	if totalSweeps != 2 {
		t.Fatalf("sweeps rows after one delivery = %d, want 2", totalSweeps)
	}

	// --- The same delivery twice must produce exactly one sweep row. ---
	// This is Paimon's documented at-least-once redelivery contract,
	// exercised here rather than assumed: a second identical delivery is a
	// legitimate, expected event, not a bug in Paimon.
	redeliver := postWebhook(t, handler, fastDatasetID, "complete")
	if redeliver.Code != http.StatusNoContent {
		t.Fatalf("redelivery status = %d, want %d; body: %s", redeliver.Code, http.StatusNoContent, redeliver.Body.String())
	}
	slowRedelivery := postWebhook(t, handler, slowDatasetID, "complete")
	if slowRedelivery.Code != http.StatusNoContent {
		t.Fatalf("slow redelivery status = %d, want %d; body: %s", slowRedelivery.Code, http.StatusNoContent, slowRedelivery.Body.String())
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM sweeps`).Scan(&totalSweeps); err != nil {
		t.Fatalf("count sweeps after redelivery: %v", err)
	}
	if totalSweeps != 2 {
		t.Fatalf("sweeps rows after redelivery = %d, want 2 -- redelivery for either source must be a no-op", totalSweeps)
	}

	// --- A payload that fails to parse is still recorded, durably. ---
	const badPayload = `{"schema":"localirs.sweep.v0","sweep":"fast","hosts":{"botbox":{"reachable":false,"checks":{}}}}`
	invalidDatasetID := fake.putDataset([]byte(badPayload))

	invalid := postWebhook(t, handler, invalidDatasetID, "complete")
	if invalid.Code != http.StatusNoContent {
		t.Fatalf("invalid delivery status = %d, want %d (recorded, not a 500); body: %s", invalid.Code, http.StatusNoContent, invalid.Body.String())
	}

	var invalidOutcome string
	var invalidErr *string
	if err := pool.QueryRow(ctx, `
		SELECT outcome, error FROM sweeps WHERE dataset_id = $1
	`, invalidDatasetID).Scan(&invalidOutcome, &invalidErr); err != nil {
		t.Fatalf("query invalid sweep row: %v", err)
	}
	if invalidOutcome != sweep.OutcomeInvalid {
		t.Errorf("invalid delivery outcome = %q, want %q", invalidOutcome, sweep.OutcomeInvalid)
	}
	if invalidErr == nil || *invalidErr == "" {
		t.Error("invalid delivery error column is empty, want a non-empty explanation")
	}

	// --- /healthz: both fast and slow landed during catch-up and are fresh. ---
	healthReq := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	healthRec := httptest.NewRecorder()
	handler.ServeHTTP(healthRec, healthReq)
	if healthRec.Code != http.StatusOK {
		t.Fatalf("healthz status = %d, want %d; body: %s", healthRec.Code, http.StatusOK, healthRec.Body.String())
	}

	var health struct {
		Status string `json:"status"`
		Sweeps []struct {
			Sweep          string  `json:"sweep"`
			LastReceivedAt *string `json:"last_received_at"`
			Stale          bool    `json:"stale"`
		} `json:"sweeps"`
	}
	if err := json.Unmarshal(healthRec.Body.Bytes(), &health); err != nil {
		t.Fatalf("decode healthz body: %v; body: %s", err, healthRec.Body.String())
	}

	byName := make(map[string]struct {
		Stale          bool
		LastReceivedAt *string
	})
	for _, item := range health.Sweeps {
		byName[item.Sweep] = struct {
			Stale          bool
			LastReceivedAt *string
		}{Stale: item.Stale, LastReceivedAt: item.LastReceivedAt}
	}

	fast, ok := byName["fast"]
	if !ok {
		t.Fatal("healthz did not report the fast sweep")
	}
	if fast.Stale {
		t.Error("fast sweep reported stale right after ingestion, want fresh")
	}
	if fast.LastReceivedAt == nil {
		t.Error("fast sweep last_received_at = nil, want a timestamp")
	}

	slow, ok := byName["slow"]
	if !ok {
		t.Fatal("healthz did not report the slow sweep")
	}
	if slow.Stale {
		t.Error("slow sweep reported stale after catch-up, want fresh")
	}
	if slow.LastReceivedAt == nil {
		t.Error("slow sweep last_received_at = nil, want a timestamp")
	}
}

func TestPhase1CollectionSlowFixtureFindingsLinkToTheirDataset(t *testing.T) {
	ctx, pool := newTestPool(t)
	store := storage.NewPostgres(pool)
	collectedAt := time.Date(2026, time.August, 30, 0, 0, 0, 0, time.UTC)
	now := collectedAt.Add(time.Hour)

	fake := newFakePaimon()
	server := httptest.NewServer(fake.handler())
	t.Cleanup(server.Close)

	paimonClient := paimon.NewClient(server.URL, "test-paimon-token", server.Client())
	const webhookURL = "http://localirs.test/webhooks/paimon"

	first, err := bootstrap.Ensure(ctx, paimonClient, bootstrap.Options{WebhookURL: webhookURL})
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}

	sweepsSvc := sweep.NewService(paimonClient, store, store, nil, nil, nil).WithEvaluator(rules.NewService(store))
	syncSvc := localirssync.NewService(paimonClient, sweepsSvc, store, nil)
	syncSvc.SetSourceIDs(first.Sources)
	validator, err := auth.New("test-bearer-token")
	if err != nil {
		t.Fatalf("auth.New: %v", err)
	}
	handler := httpapi.NewHandler(httpapi.Dependencies{
		Auth:           validator,
		Sweeps:         sweepsSvc,
		Findings:       store,
		Deliverer:      syncSvc,
		WebhookSecret:  "",
		Now:            func() time.Time { return now },
		SweepIntervals: app.SweepIntervals(),
		StaleFactor:    app.DefaultSweepStaleFactor,
	})

	slowFixture, err := os.ReadFile("../../testdata/sweep-slow-fixture.json")
	if err != nil {
		t.Fatalf("read slow fixture: %v", err)
	}
	hostsSvc := host.NewService(store, nil, nil)
	seedFixtureHosts(t, ctx, hostsSvc, slowFixture)
	slowDatasetID := fake.putDatasetForSourceCollectedAt(slowFixture, first.Sources["slow"], collectedAt)
	if err := syncSvc.CatchUp(ctx); err != nil {
		t.Fatalf("startup catch-up: %v", err)
	}

	findings, err := store.ListFindings(ctx, finding.Query{}, now)
	if err != nil {
		t.Fatalf("list slow findings: %v", err)
	}

	counts := map[string]int{}
	for _, item := range findings {
		if item.DatasetID != slowDatasetID {
			t.Fatalf("finding %s dataset = %s, want %s", item.FindingID, item.DatasetID, slowDatasetID)
		}
		counts[item.Check]++
	}

	wantCounts := map[string]int{
		finding.CheckOSEOL:              2,
		finding.CheckSecurityUpdates:    4,
		finding.CheckRebootRequired:     2,
		finding.CheckImageStale:         2,
		finding.CheckImageCVE:           2, // one image with two CVEs, one unavailable marker
		finding.CheckProxmoxBackupStale: 1,
		finding.CheckZpoolHealth:        1,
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

	healthReq := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	healthRec := httptest.NewRecorder()
	handler.ServeHTTP(healthRec, healthReq)
	if healthRec.Code != http.StatusOK {
		t.Fatalf("healthz status = %d, want %d; body: %s", healthRec.Code, http.StatusOK, healthRec.Body.String())
	}

	var health struct {
		Status string `json:"status"`
		Sweeps []struct {
			Sweep          string  `json:"sweep"`
			LastReceivedAt *string `json:"last_received_at"`
			Stale          bool    `json:"stale"`
		} `json:"sweeps"`
	}
	if err := json.Unmarshal(healthRec.Body.Bytes(), &health); err != nil {
		t.Fatalf("decode healthz body: %v; body: %s", err, healthRec.Body.String())
	}

	byName := make(map[string]struct {
		Stale          bool
		LastReceivedAt *string
	})
	for _, item := range health.Sweeps {
		byName[item.Sweep] = struct {
			Stale          bool
			LastReceivedAt *string
		}{Stale: item.Stale, LastReceivedAt: item.LastReceivedAt}
	}

	fast, ok := byName["fast"]
	if !ok {
		t.Fatal("healthz did not report the fast sweep")
	}
	if !fast.Stale {
		t.Error("fast sweep reported fresh before any fast dataset landed, want stale")
	}
	if fast.LastReceivedAt != nil {
		t.Errorf("fast sweep last_received_at = %v, want nil before any fast dataset landed", fast.LastReceivedAt)
	}

	slow, ok := byName["slow"]
	if !ok {
		t.Fatal("healthz did not report the slow sweep")
	}
	if slow.Stale {
		t.Error("slow sweep reported stale after the slow fixture catch-up, want fresh")
	}
	if slow.LastReceivedAt == nil {
		t.Error("slow sweep last_received_at = nil, want a timestamp")
	}
}
