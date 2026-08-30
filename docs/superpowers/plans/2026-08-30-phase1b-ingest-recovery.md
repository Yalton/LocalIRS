# LocalIRS Phase 1b.0: Ingest Recovery Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Recover datasets missed while LocalIRS was unavailable, and make webhook and startup delivery use one ordered, idempotent processing path.

**Architecture:** Extend the Paimon client with its existing source-filtered cursor API, then add a serialized synchronization service that walks new datasets newest-first, reverses them into collection order, and sends each through the existing sweep ingestor. LocalIRS records a `(source_id, received_at, dataset_id)` processing marker in the same transaction as the sweep and host rows; later findings work extends that transaction without changing the recovery contract.

**Tech Stack:** Go 1.26, `net/http`, pgx/v5, PostgreSQL 17, standard-library tests.

**Spec:** `docs/superpowers/specs/2026-08-29-localirs-fleet-audit-design.md` and `docs/superpowers/handoffs/2026-08-30-localirs-phase1a-handoff.md`

## Global Constraints

- Keep LocalIRS's module path `localirs` and all configuration `LOCALIRS_`-prefixed.
- Paimon remains the immutable raw-payload store; LocalIRS parses raw bytes itself.
- Dataset delivery is at-least-once; duplicate dataset IDs must be harmless.
- Do not install or invoke Ansible on the development machine.
- A failed fetch or persistence operation must surface to the caller; no recovery item may be silently marked complete.
- `go test ./...`, `go vet ./...`, `gofmt -l .`, and `go build -o bin/localirs ./cmd/localirs` must pass.

## File Map

**Create:**

- `internal/sync/service.go` — serialized ordered startup/webhook synchronization.
- `internal/sync/service_test.go` — pagination, ordering, checkpoint, replay, and failure tests.
- `internal/storage/migrations/003_dataset_processing.sql` — durable processed-dataset marker.

**Modify:**

- `internal/paimon/client.go` and `internal/paimon/client_test.go` — typed dataset page listing.
- `internal/sweep/model.go` and `internal/sweep/service.go` — carry Paimon source identity into persistence.
- `internal/storage/sweeps.go` and integration tests — atomically write and query processing markers.
- `internal/httpapi/server.go` and tests — route webhook deliveries through the synchronizer when configured.
- `internal/app/app.go` and `cmd/localirs/main.go` — construct, bind, and run startup catch-up before listening.
- `internal/storage/migrations_test.go` — include the new table in migration assertions.

### Task 1: Add Paimon dataset pagination

**Interfaces:**

```go
type DatasetPage struct {
	Items      []DatasetMetadata
	NextCursor string
}

func (c *Client) ListDatasets(ctx context.Context, sourceID uuid.UUID, cursor string, limit int) (DatasetPage, error)
```

- [ ] **Step 1: Write the failing client test.** Assert the request contains `source_id`, `cursor`, and `limit`, and that the `{items,next_cursor}` response decodes into `DatasetPage`.
- [ ] **Step 2: Run `go test ./internal/paimon -run TestListDatasets -v` and confirm it fails because the method and response type do not exist.**
- [ ] **Step 3: Implement the typed request.** Build query parameters with `url.Values`, reject `uuid.Nil` and limits below one, call `GET /api/v1/datasets`, and preserve Paimon's opaque `next_cursor` without decoding it locally.
- [ ] **Step 4: Add a test for non-2xx responses and a page with no cursor, then run `go test ./internal/paimon -v`.**
- [ ] **Step 5: Run `gofmt -w internal/paimon/client.go internal/paimon/client_test.go` and commit the client slice.**

### Task 2: Persist the processing marker

**Interfaces:**

```go
type Checkpoint struct {
	SourceID   uuid.UUID
	DatasetID  uuid.UUID
	ReceivedAt time.Time
}

func (p *Postgres) IsDatasetProcessed(ctx context.Context, datasetID uuid.UUID) (bool, error)
func (p *Postgres) LastProcessed(ctx context.Context, sourceID uuid.UUID) (Checkpoint, bool, error)
```

- [ ] **Step 1: Write an integration test that records a sweep with `SourceID`, asserts the marker exists, and verifies `LastProcessed` returns the source, timestamp, and dataset ID.**
- [ ] **Step 2: Run the focused integration test with `LOCALIRS_TEST_DATABASE_URL=... go test -tags=integration ./internal/storage -run 'Test(Record|Processed)' -v`; confirm failure because the migration and methods are absent.**
- [ ] **Step 3: Add `003_dataset_processing.sql`:**

```sql
CREATE TABLE dataset_processing (
    source_id   UUID NOT NULL,
    dataset_id  UUID PRIMARY KEY,
    received_at TIMESTAMPTZ NOT NULL,
    processed_at TIMESTAMPTZ NOT NULL,
    CONSTRAINT dataset_processing_source_dataset_unique UNIQUE (source_id, dataset_id)
);

CREATE INDEX dataset_processing_checkpoint_idx
    ON dataset_processing (source_id, received_at DESC, dataset_id DESC);
```

- [ ] **Step 4: Add `SourceID uuid.UUID` to `sweep.Record` and populate it from Paimon metadata.** Keep zero-valued source IDs accepted by unit-test fakes; production records from Paimon carry the real source.
- [ ] **Step 5: Extend `storage.Postgres.Record` so the first insert writes `dataset_processing` in the same transaction as `sweeps` and `sweep_hosts`; on a dataset conflict, return without writing a second marker when the dataset is already marked.** Leave an unmarked pre-Phase-1b row eligible for the later findings backfill to apply exactly once.
- [ ] **Step 6: Implement `IsDatasetProcessed` and `LastProcessed` with deterministic `(received_at,dataset_id)` ordering.** Return `(zero,false,nil)` for no marker.
- [ ] **Step 7: Run the focused integration test, then the complete storage integration suite.**
- [ ] **Step 8: Update migration table-count assertions, run `gofmt`, and commit the marker slice.**

### Task 3: Build the ordered synchronizer

**Interfaces:**

```go
type DatasetLister interface {
	ListDatasets(context.Context, uuid.UUID, string, int) (paimon.DatasetPage, error)
}

type Ingestor interface {
	Ingest(context.Context, uuid.UUID) (sweep.Record, error)
}

type ProcessedRepository interface {
	IsDatasetProcessed(context.Context, uuid.UUID) (bool, error)
	LastProcessed(context.Context, uuid.UUID) (Checkpoint, bool, error)
}

type Service struct {
	lister   DatasetLister
	ingestor Ingestor
	repo     ProcessedRepository
	logger   *slog.Logger
	sourceID uuid.UUID
	mu       sync.Mutex
}

func NewService(lister DatasetLister, ingestor Ingestor, repo ProcessedRepository, logger *slog.Logger) *Service
func (s *Service) SetSourceID(sourceID uuid.UUID)
func (s *Service) CatchUp(ctx context.Context) error
func (s *Service) Deliver(ctx context.Context, datasetID uuid.UUID) (sweep.Record, error)
```

- [ ] **Step 1: Write table-driven unit tests with a fake lister and fake ingestor.** Cover multiple pages, equal timestamps ordered by UUID, newest-first Paimon results reversed before ingest, an existing checkpoint, duplicate markers, and an ingest failure that leaves the item unprocessed.
- [ ] **Step 2: Run `go test ./internal/sync -v`; confirm the package and behavior fail before implementation.**
- [ ] **Step 3: Implement `CatchUp`.** Lock the service, require a non-nil source ID, read the checkpoint, fetch pages from the beginning, stop at the checkpoint only after collecting all strictly newer tuples, sort pending metadata ascending by `(ReceivedAt, ID)`, skip rows already marked, and call `Ingest` sequentially. Treat `sweep.ErrInvalidPayload` as processed because the sweep row and marker are durable; return every other error.
- [ ] **Step 4: Implement `Deliver`.** Run the same locked collection path with the requested dataset treated as a required target; if the target is not newer than the checkpoint, continue pagination until it is found or return a named error. Return the target record when it was ingested and a zero record for an already processed redelivery.
- [ ] **Step 5: Add a test proving concurrent `Deliver` calls serialize and cannot interleave lifecycle order.**
- [ ] **Step 6: Run the package tests, `go vet ./internal/sync`, and commit the synchronizer slice.**

### Task 4: Wire startup and webhook delivery

- [ ] **Step 1: Write HTTP tests that configure a fake `Deliverer`, assert the webhook calls it, and retain the phase-1a fallback when no deliverer is supplied.**
- [ ] **Step 2: Run `go test ./internal/httpapi -run 'TestWebhook' -v`; confirm the new assertion fails.**
- [ ] **Step 3: Add the narrow handler interface:**

```go
type Deliverer interface {
	Deliver(context.Context, uuid.UUID) (sweep.Record, error)
}
```

Route `dataset.discovered` to it when present; preserve existing status handling for invalid payloads and operational failures.
- [ ] **Step 4: Construct the synchronizer in `app.NewHandlerAndServices`, expose it on `Services`, and inject it into `httpapi.Dependencies`.** The synchronizer starts with no source ID and is bound only after bootstrap returns the authoritative source ID.
- [ ] **Step 5: In `cmd/localirs/main.go`, call `services.Sync.SetSourceID(bootstrapResult.SourceID)`, run `services.Sync.CatchUp(ctx)`, and only then start the HTTP listener.** A catch-up failure is fatal and names the source/catch-up operation.
- [ ] **Step 6: Add a fake-Paimon integration test proving startup catch-up replays a missing dataset and a later webhook redelivery is a no-op.**
- [ ] **Step 7: Run `go test ./...`, `go vet ./...`, and `gofmt -l .`; commit the wired recovery slice.**

### Task 5: Recovery verification and handoff

- [ ] **Step 1: Run the full local verification commands.**
- [ ] **Step 2: With PostgreSQL running, run `LOCALIRS_TEST_DATABASE_URL='postgres://localirs:localirs@127.0.0.1:55433/localirs?sslmode=disable' go test -tags=integration ./internal/storage ./tests/integration -v`.**
- [ ] **Step 3: Inspect `git diff --check` and the migration list; confirm no credentials, raw payloads, or unrelated deployment files were added.**
- [ ] **Step 4: Update README only where startup catch-up changes the operator-visible run sequence, then commit.**
