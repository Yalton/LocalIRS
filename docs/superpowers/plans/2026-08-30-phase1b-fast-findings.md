# LocalIRS Phase 1b.1: Fast Findings Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Evaluate every fast sweep into durable, lifecycle-tracked findings with explicit blind-spot handling and operator noise controls.

**Architecture:** Keep rule evaluation pure and separate from persistence. The rule pack receives the parsed sweep plus the enabled host registry, emits stable observations and authoritative coverage, and leaves the PostgreSQL transaction to apply lifecycle transitions, rule state, suppression rules, and the dataset marker atomically with the sweep record.

**Tech Stack:** Go 1.26, PostgreSQL 17/JSONB, pgx/v5, `net/http`, standard-library tests.

**Spec:** `docs/superpowers/specs/2026-08-29-localirs-fleet-audit-design.md` and `docs/superpowers/plans/2026-08-30-phase1b-ingest-recovery.md`

## Global Constraints

- Findings are deterministic; the LLM boundary is later reporting work.
- `finding_id` is stable for `(host identity, check, subject)` and every finding retains its Paimon `dataset_id`.
- Missing or unavailable data never resolves an existing finding.
- A malformed check becomes a visible unavailable observation while other checks continue.
- Keep all underlying critical findings; the eight-critical report collapse belongs to reporting plan 1d.
- Operator routes use `LOCALIRS_AUTH_TOKEN`; `/healthz` and the Paimon webhook retain their separate authentication behavior.
- No Ansible execution is added to tests or builds.

## File Map

**Create:**

- `internal/finding/model.go` and `internal/finding/model_test.go` — stable identities, observations, coverage, lifecycle values, and API query types.
- `internal/rules/fast.go` and `internal/rules/fast_test.go` — pure fast-check evaluator and container restart state input.
- `internal/storage/findings.go` and `internal/storage/findings_test.go` — lifecycle transaction, state, suppressions, listing, ack, and suppress operations.
- `internal/storage/migrations/004_findings.sql` — findings, events, rule state, and suppression tables.
- `internal/httpapi/findings.go` and `internal/httpapi/findings_test.go` — authenticated findings and operator routes.

**Modify:**

- `internal/sweep/model.go` and `internal/sweep/service.go` — pass an evaluation batch into the existing atomic record call.
- `internal/storage/sweeps.go` — apply findings/events/state in the existing transaction.
- `internal/app/app.go` — construct the rules evaluator and findings dependencies.
- `internal/httpapi/server.go` — register authenticated routes and dependency interfaces.
- existing integration tests and README — prove and document the phase-1b behavior.

### Task 1: Define finding and evaluation contracts

**Interfaces:**

```go
const (
	CheckHostUnreachable = "host_unreachable"
	CheckDiskPressure    = "disk_pressure"
	CheckContainerState  = "container_state"
	CheckSystemdFailed   = "systemd_failed"
	CheckOOMKill         = "oom_kill"
	UnavailableSubject   = "__unavailable__"
)

type HostInput struct {
	Host      host.Host
	Present   bool
	Reachable bool
	Checks    map[string]CheckInput
}

type CheckInput struct { Status, Reason string; Data json.RawMessage }
type Input struct { DatasetID uuid.UUID; CollectedAt time.Time; Hosts []HostInput }
type Observation struct { HostID uuid.UUID; Check, Subject, Severity string; Evidence json.RawMessage }
type Coverage struct { HostID uuid.UUID; Check string }
type ContainerState struct { HostID uuid.UUID; Subject string; RestartCount int }
type Batch struct { Observations []Observation; Coverage []Coverage; ContainerStates []ContainerState }

type Evaluator interface { Evaluate(context.Context, Input) (Batch, error) }
```

- [ ] **Step 1: Write tests for finding ID determinism.** The same host ID/check/subject must produce the same SHA-256 ID; changing any component must change it.
- [ ] **Step 2: Write tests for input normalization and lifecycle constants.** Reject empty host/check/subject identities and verify the effective status precedence (`resolved`, `suppressed`, `acked`, then `new/ongoing`).
- [ ] **Step 3: Run `go test ./internal/finding -v`; confirm failure because the package is absent.**
- [ ] **Step 4: Implement the model and stable ID helper using NUL-separated UTF-8 components.** Do not use host display names as the identity component; the persistent host UUID survives a rename.
- [ ] **Step 5: Run the focused tests and commit the contract slice.**

### Task 2: Implement the pure five-check rule pack

- [ ] **Step 1: Write table-driven tests using `testdata/sweep-fast-fixture.json` plus focused payloads for threshold boundaries, inode pressure, exited/unhealthy containers, restart increases, failed units, OOM event identity, unreachable/missing hosts, unavailable checks, missing checks, and malformed check data.**
- [ ] **Step 2: Run `go test ./internal/rules -v`; confirm the tests fail before the evaluator exists.**
- [ ] **Step 3: Implement the evaluator with these exact decisions:**
  - `host_unreachable`: critical, subject is the registry host name; cover only this check when the host is absent or unreachable.
  - `disk_pressure`: warning at 85–91 and critical at 92–100 for both `pct` and `inode_pct`; subjects are `<mount>` and `<mount>:inode`.
  - `container_state`: warning for non-zero exited containers, unhealthy health, and a restart count greater than the prior persisted count; distinguish subjects with `:exit`, `:health`, and `:restarts`.
  - `systemd_failed`: warning for each non-empty failed unit name.
  - `oom_kill`: critical for each event, with subject `<process>@<at>`.
  - unavailable/malformed/missing checks: warning observation on the original check with subject `__unavailable__`; do not add coverage for that check.
  - healthy `ok` checks add coverage even when their data list is empty; healthy reachability adds coverage for `host_unreachable`.
- [ ] **Step 4: Wrap each check evaluator with panic recovery.** Convert a panic into the same unavailable observation and continue evaluating the remaining checks.
- [ ] **Step 5: Add `rules.Service` implementing `finding.Evaluator`; load prior container restart counts through:**

```go
type StateRepository interface {
	ContainerRestartCounts(context.Context, []uuid.UUID) (map[uuid.UUID]map[string]int, error)
}
```

- [ ] **Step 6: Run rule tests, `go vet ./internal/rules`, and commit.**

### Task 3: Add finding storage and atomic lifecycle application

- [ ] **Step 1: Write integration tests for migration constraints and the sequence `new -> ongoing -> resolved -> reopened`, including a check-unavailable sweep that leaves an existing issue ongoing.**
- [ ] **Step 2: Write an integration test that forces a persistence failure midway and asserts the sweep, finding, event, state, and processing marker all roll back together.**
- [ ] **Step 3: Run focused integration tests and confirm they fail before migration/storage code exists.**
- [ ] **Step 4: Add `004_findings.sql`:**

```sql
CREATE TABLE findings (
    finding_id      TEXT PRIMARY KEY,
    host_id         UUID NOT NULL REFERENCES hosts(id),
    check_name      TEXT NOT NULL,
    subject         TEXT NOT NULL,
    severity        TEXT NOT NULL CHECK (severity IN ('critical','warning','info')),
    lifecycle_status TEXT NOT NULL CHECK (lifecycle_status IN ('new','ongoing','resolved')),
    disposition     TEXT NOT NULL DEFAULT 'active' CHECK (disposition IN ('active','acked','suppressed')),
    first_seen      TIMESTAMPTZ NOT NULL,
    last_seen       TIMESTAMPTZ NOT NULL,
    resolved_at     TIMESTAMPTZ,
    evidence        JSONB NOT NULL,
    dataset_id      UUID NOT NULL,
    ack_note        TEXT,
    suppress_until  TIMESTAMPTZ
);

CREATE TABLE finding_events (
    id             BIGSERIAL PRIMARY KEY,
    finding_id     TEXT NOT NULL REFERENCES findings(finding_id) ON DELETE CASCADE,
    event_type     TEXT NOT NULL,
    from_status    TEXT,
    to_status      TEXT,
    occurred_at    TIMESTAMPTZ NOT NULL,
    dataset_id     UUID,
    note           TEXT
);

CREATE TABLE finding_rule_state (
    host_id        UUID NOT NULL REFERENCES hosts(id) ON DELETE CASCADE,
    check_name     TEXT NOT NULL,
    subject        TEXT NOT NULL,
    restart_count  INTEGER NOT NULL,
    updated_at     TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (host_id, check_name, subject)
);

CREATE TABLE suppressions (
    id             UUID PRIMARY KEY,
    host_pattern   TEXT NOT NULL DEFAULT '*',
    check_pattern  TEXT NOT NULL DEFAULT '*',
    subject_pattern TEXT NOT NULL DEFAULT '*',
    expires_at     TIMESTAMPTZ,
    note           TEXT NOT NULL,
    created_at     TIMESTAMPTZ NOT NULL
);
```

- [ ] **Step 5: Implement `storage.Postgres.ApplyBatch` inside the existing sweep transaction.** Insert or update observations, append transition events, resolve only findings in covered `(host,check)` pairs that are absent from the current observation set, and leave uncovered checks untouched.
- [ ] **Step 6: On a resolved finding that reappears, reopen it as `new`; count prior resolutions in the last 24 hours, and on the fourth reopen set a 24-hour suppression and append one `flapping` event.** Keep the underlying finding row; do not collapse it into a fleet event.
- [ ] **Step 7: Apply matching suppression rules and manual dispositions without losing lifecycle timestamps.** Expired suppressions become active on the next observation unless another rule matches.
- [ ] **Step 8: Implement `ContainerRestartCounts`, finding listing, acknowledgement, suppression, and rule CRUD methods behind package interfaces.** Use deterministic ordering by severity, host name, check, subject.
- [ ] **Step 9: Run focused and complete integration suites, then commit the storage slice.**

### Task 4: Attach evaluation to sweep ingestion

- [ ] **Step 1: Write an `internal/sweep` test proving a valid payload invokes the evaluator, carries its batch into persistence, and an invalid payload produces no evaluation.**
- [ ] **Step 2: Run `go test ./internal/sweep -run Evaluat -v`; confirm failure.**
- [ ] **Step 3: Convert the parsed payload and resolved registry hosts into `finding.Input`, call the configured evaluator, and store the returned batch on `sweep.Record`.** Preserve the existing no-evaluator behavior for phase-1a tests.
- [ ] **Step 4: Extend `storage.Postgres.Record` to apply the batch before inserting the processing marker, so a duplicate dataset can be re-evaluated exactly once when it predates phase 1b and has no marker.**
- [ ] **Step 5: Wire `rules.Service` into app construction and run the end-to-end integration test over a fixture, asserting findings cite the delivered dataset ID.**
- [ ] **Step 6: Run `go test ./...`, integration tests, and commit.**

### Task 5: Add authenticated findings and suppression routes

**Routes:**

```text
GET  /api/v1/findings?host=&check=&status=&severity=
POST /api/v1/findings/{id}/ack       {"note":"..."}
POST /api/v1/findings/{id}/suppress  {"until":"RFC3339","note":"..."}
GET  /api/v1/suppressions
POST /api/v1/suppressions
DELETE /api/v1/suppressions/{id}
```

- [ ] **Step 1: Write handler tests for missing/wrong bearer credentials, every query filter, malformed JSON, invalid timestamps, and successful ack/suppress operations.**
- [ ] **Step 2: Run `go test ./internal/httpapi -run Findings -v`; confirm the new routes fail before registration.**
- [ ] **Step 3: Implement strict, capped JSON decoding and require `Dependencies.Auth.ValidAuthorizationHeader` for every route.** Never include tokens in errors or responses.
- [ ] **Step 4: Implement response fields for finding ID, host, check, subject, severity, effective status, timestamps, evidence, dataset ID, ack note, and suppress-until.
- [ ] **Step 5: Register routes and wire the storage repository in `app.NewHandlerAndServices`.**
- [ ] **Step 6: Run HTTP and integration tests, then commit.**

### Task 6: Document and verify Phase 1b

- [ ] **Step 1: Update README to explain the first finding-producing phase, the five fast rules, the authenticated API, and that volume capping remains a reporting concern.**
- [ ] **Step 2: Run `go test ./...`, `go vet ./...`, `gofmt -l .`, `go build -o bin/localirs ./cmd/localirs`, and the integration command from the recovery plan.**
- [ ] **Step 3: Run `git diff --check`, inspect migrations in order, and verify no credentials or raw payload copies are persisted.**
- [ ] **Step 4: Commit the final documentation/verification slice and send the complete diff to Terra for read-only review.**
