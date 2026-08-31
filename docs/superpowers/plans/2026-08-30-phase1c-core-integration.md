# LocalIRS Phase 1c Core Integration Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Make LocalIRS ingest, recover, and evaluate two independently scheduled Paimon sweep sources without changing the durable finding transaction.

**Architecture:** Keep one webhook and one sweep ingestor, but register fast and slow as separate labeled Paimon sources with separate source-filtered subscriptions. The synchronizer owns a copied map of sweep names to source IDs, catches up each source in collection order, and passes the source/list timestamp to the ingestor as an immutable fallback when dataset metadata is unavailable.

**Tech Stack:** Go 1.26, `net/http`, pgx/v5, PostgreSQL 17, standard-library tests, existing Paimon client and webhook contracts.

**Spec:** `docs/superpowers/specs/2026-08-30-localirs-slow-sweep-design.md`

Execute this plan first. Plan 2 consumes its `finding.Input.Sweep` dispatch
field, and plan 3 consumes both plans' evaluator and source-registration
contracts.

## Global Constraints

- Keep LocalIRS's module path `localirs` and all LocalIRS service configuration `LOCALIRS_`-prefixed.
- Paimon remains the immutable raw-payload store; LocalIRS parses raw bytes itself.
- Dataset delivery is at-least-once; duplicate dataset IDs must be harmless.
- A failed fetch or persistence operation must surface to the caller; no recovery item may be silently marked complete.
- The fast source remains five minutes with a 240-second timeout; the slow source is 86,400 seconds with a 1,800-second timeout.
- Each source has labels `{localirs: sweep, role: audit, sweep: <fast|slow>}` and a source-filtered `dataset.discovered` subscription.
- No report, notification, Kuma, remediation, or host-schema enrichment work belongs in this plan.
- `go test ./...`, `go vet ./...`, `gofmt -l .`, and `go build -o bin/localirs ./cmd/localirs` must pass at the end.

---

## File Map

**Modify:**

- `internal/finding/model.go` — carry the parsed sweep name into evaluation input.
- `internal/finding/model_test.go` — contract coverage for the new input field.
- `internal/sweep/service.go` — accept a source/timestamp recovery hint and populate `finding.Input.Sweep`.
- `internal/sweep/service_test.go` — metadata fallback and dispatch-input tests.
- `internal/bootstrap/bootstrap.go` — table-driven fast/slow source and subscription registration.
- `internal/bootstrap/bootstrap_test.go` — dual-source creation, idempotency, labels, intervals, and subscriptions.
- `internal/sync/service.go` — source-aware checkpoints and ordered multi-source delivery.
- `internal/sync/service_test.go` — multi-source ordering, routing, duplicate, and failure tests.
- `cmd/localirs/main.go` — bind both bootstrapped sources before startup catch-up.
- `tests/integration/phase1_collection_test.go` — fake-Paimon dual-source startup and webhook coverage.
- `README.md` — document the two registered sources and startup sequence.

---

### Task 1: Carry the sweep name into evaluation

**Interfaces:**

```go
// internal/finding/model.go
type Input struct {
	Sweep       string
	DatasetID   uuid.UUID
	CollectedAt time.Time
	Hosts       []HostInput
}
```

- [ ] **Step 1: Write the failing test.** Add a sweep-service test that ingests a valid payload whose top-level `sweep` is `slow`, uses a fake evaluator, and asserts the evaluator receives `Input.Sweep == "slow"`.
- [ ] **Step 2: Run the focused test to verify it fails.** Run `go test ./internal/sweep -run TestIngestPassesSweepNameToEvaluator -v`; expect the fake evaluator to observe an empty sweep name before the implementation.
- [ ] **Step 3: Add the `Sweep string` field and populate it from `payload.Sweep`.** Do not infer the value from the Paimon source label; the payload is the versioned producer contract.
- [ ] **Step 4: Run the focused sweep tests.** Run `go test ./internal/sweep -v`; the new test and existing fast tests must pass.
- [ ] **Step 5: Commit the contract slice.** Use `git add internal/finding/model.go internal/finding/model_test.go internal/sweep/service.go internal/sweep/service_test.go` and commit with `feat(localirs): pass sweep name to rules`.

### Task 2: Register fast and slow Paimon sources

**Interfaces:**

```go
type Result struct {
	Sources       map[string]uuid.UUID
	Subscriptions map[string]uuid.UUID
}
```

Use the unexported source specification:

```go
type sourceSpec struct {
	Sweep           string
	Name            string
	Interval        time.Duration
	TimeoutSeconds  int
}
```

The two specifications are exactly:

```go
{Sweep: "fast", Name: "localirs-fast-sweep", Interval: app.FastSweepInterval, TimeoutSeconds: 240}
{Sweep: "slow", Name: "localirs-slow-sweep", Interval: app.SlowSweepInterval, TimeoutSeconds: 1800}
```

- [ ] **Step 1: Extend bootstrap tests before changing implementation.** Update the fake client assertions so the first `Ensure` call must create exactly two sources and two source-filtered subscriptions, and the second call creates neither. Assert source labels, command arguments, intervals, and timeout values for both sweep names.
- [ ] **Step 2: Run the bootstrap package tests and capture the expected failure.** Run `go test ./internal/bootstrap -v`; the current single-source `Result` and assertions must fail against the dual-source contract.
- [ ] **Step 3: Replace the single source constants with the source specification table.** For each spec, call `ListSources` using labels `{localirs: "sweep", role: "audit", sweep: spec.Sweep}`, create a shell source when absent, and set its configuration to `sh -c /opt/localirs/playbooks/bin/run-sweep.sh <sweep>`.
- [ ] **Step 4: Make subscription matching source-specific.** For each created/found source, match URL, `dataset.discovered`, and exact source ID; create a subscription with `SourceID` set to that source and the configured `SecretEnv` when absent.
- [ ] **Step 5: Return copied maps keyed by `fast` and `slow`.** Do not expose the mutable source-spec table or reuse a single source ID field that could cause slow recovery to run against fast data.
- [ ] **Step 6: Run bootstrap tests and inspect the wire-shaped configuration.** Run `go test ./internal/bootstrap -v`; verify both timeout values remain below their corresponding intervals.
- [ ] **Step 7: Commit the source-registration slice.** Use `git add internal/bootstrap/bootstrap.go internal/bootstrap/bootstrap_test.go` and commit with `feat(bootstrap): register both sweep sources`.

### Task 3: Make source identity an explicit ingestion hint

**Interfaces:**

```go
func (s *Service) IngestWithSource(
	ctx context.Context,
	datasetID uuid.UUID,
	sourceID uuid.UUID,
	receivedAt time.Time,
) (Record, error)
```

`IngestWithReceivedAt` remains as a compatibility wrapper that passes a zero
source hint. When the Paimon metadata request fails, `IngestWithSource` uses
the non-zero source hint first, then the service's legacy configured source,
then leaves the source zero-valued for old unit-test fakes. When metadata
works, Paimon's metadata remains authoritative.

- [ ] **Step 1: Add a failing fallback test.** Make the metadata fake fail for a slow dataset and assert the returned record carries the source ID supplied to `IngestWithSource` and the list timestamp as `CollectedAt`.
- [ ] **Step 2: Run `go test ./internal/sweep -run TestIngestWithSource -v` and confirm the method is absent.** The failure must be a compile failure, not a passing test with weak assertions.
- [ ] **Step 3: Thread an optional source hint through the private `ingest` method.** Keep metadata-success behavior unchanged and ensure the fallback timestamp prefers the non-zero list timestamp over the local ingest clock.
- [ ] **Step 4: Run all sweep tests.** Run `go test ./internal/sweep -v`; retain the existing `SetSourceID` behavior for old callers and verify no source or timestamp regression.
- [ ] **Step 5: Commit the explicit-hint slice.** Use `git add internal/sweep/service.go internal/sweep/service_test.go` and commit with `fix(sweep): preserve source on metadata fallback`.

### Task 4: Recover and deliver across both sources

**Interfaces:**

```go
type Ingestor interface {
	IngestWithSource(context.Context, uuid.UUID, uuid.UUID, time.Time) (sweep.Record, error)
}

func (s *Service) SetSourceIDs(sourceIDs map[string]uuid.UUID)
func (s *Service) CatchUp(ctx context.Context) error
func (s *Service) Deliver(ctx context.Context, datasetID uuid.UUID) (sweep.Record, error)
```

- [ ] **Step 1: Add table-driven multi-source synchronizer tests.** Cover two source maps, independent checkpoints, pages returned newest-first and ingested oldest-first per source, equal timestamps ordered by UUID, a target found only in the slow source, already-processed redelivery, missing target, and one-source failure that prevents later items in that source from being marked.
- [ ] **Step 2: Run `go test ./internal/sync -v` and confirm the new cases fail.** Existing single-source tests may be adapted, but retain one test proving an unconfigured source map returns a named error before calling Paimon.
- [ ] **Step 3: Replace the mutable single `sourceID` with a mutex-protected copied `map[string]uuid.UUID`.** `SetSourceIDs` must copy the caller's map, reject an empty map in `CatchUp`, and iterate source names sorted for deterministic logs and tests.
- [ ] **Step 4: Implement per-source catch-up.** For each source, read `LastProcessed(sourceID)`, fetch Paimon pages from the beginning, retain tuples strictly newer than the checkpoint, sort ascending by `(ReceivedAt, datasetID)`, skip rows already marked, and call `IngestWithSource` sequentially with the source ID and list timestamp. Treat `sweep.ErrInvalidPayload` as processed because the invalid sweep row and marker are durable; return all other errors.
- [ ] **Step 5: Implement source discovery for `Deliver`.** First return a zero record for an already-processed dataset. Otherwise list each configured source until the target ID is found, then run the same target-inclusive ordered path using that source's checkpoint and timestamp. Return a named “dataset not found in configured sources” error when no source contains it.
- [ ] **Step 6: Run synchronizer tests, race tests, and vet.** Run `go test ./internal/sync -race -v` and `go vet ./internal/sync`; verify concurrent delivery calls cannot interleave ingestion order.
- [ ] **Step 7: Commit the multi-source synchronizer slice.** Use `git add internal/sync/service.go internal/sync/service_test.go` and commit with `feat(sync): recover both sweep sources`.

### Task 5: Wire bootstrap and startup catch-up

- [ ] **Step 1: Update app and command tests before wiring.** Extend the fake Paimon integration to expose fast and slow source IDs and datasets; assert both are passed to the synchronizer before the listener starts.
- [ ] **Step 2: Update `cmd/localirs/main.go`.** Replace the single `SetSourceID(bootstrapResult.SourceID)` call with `SetSourceIDs(bootstrapResult.Sources)`, then run `CatchUp` before creating/starting the HTTP listener exactly as today.
- [ ] **Step 3: Update integration bootstrap assertions.** Assert first startup creates two sources/subscriptions, second startup is idempotent, fast and slow catch-up each ingest their own dataset, and a later webhook redelivery for either source is a no-op.
- [ ] **Step 4: Run the focused integration test with PostgreSQL.** Run `LOCALIRS_TEST_DATABASE_URL='postgres://localirs:localirs@127.0.0.1:55433/localirs?sslmode=disable' go test -tags=integration ./tests/integration -run TestPhase1Collection -v`; verify fast behavior remains intact while the slow path is exercised.
- [ ] **Step 5: Commit the startup wiring slice.** Use `git add cmd/localirs/main.go internal/app/app.go internal/app/app_test.go internal/bootstrap/bootstrap.go internal/bootstrap/bootstrap_test.go internal/httpapi/server.go tests/integration/phase1_collection_test.go` and commit with `feat(localirs): catch up both sweep sources`.

### Task 6: Document and verify core integration

- [ ] **Step 1: Update README.** State that startup registers two source-labeled shell collectors, catches up both before listening, and reports `fast` and `slow` freshness independently on `/healthz`.
- [ ] **Step 2: Run local verification.** Run `go test ./...`, `go vet ./...`, `gofmt -l .`, and `go build -o bin/localirs ./cmd/localirs`; `gofmt -l .` must print nothing.
- [ ] **Step 3: Run diff and migration checks.** Run `git diff --check` and confirm this plan adds no migration because existing source markers, findings, and sweep rows are sweep-agnostic.
- [ ] **Step 4: Commit documentation and verification.** Use `git add README.md` and commit with `docs(localirs): document dual sweep sources`.
