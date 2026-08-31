# LocalIRS Phase 1c Slow Rules Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Evaluate the eight normalized slow-sweep checks into deterministic observations and coverage using the existing finding lifecycle.

**Architecture:** Add slow check names and a pure evaluator beside the existing fast evaluator. `rules.Service` dispatches on `finding.Input.Sweep`; slow evaluation never loads fast container restart state and never emits fast-check blind spots. The existing storage transaction persists slow observations, coverage, events, and dataset markers without a new table.

**Tech Stack:** Go 1.26, standard-library JSON/time handling, existing `finding` contracts, PostgreSQL integration tests through the existing storage path.

**Spec:** `docs/superpowers/specs/2026-08-30-localirs-slow-sweep-design.md`

Execute this plan after the core-integration plan. It consumes the sweep-name
field and multi-source ingestion contracts created there; plan 3 consumes the
slow check names, payload fixture, and evaluator created here.

## Global Constraints

- Finding IDs remain stable for `(host UUID, check, subject)`; host display names are not identity.
- Missing, unavailable, or malformed check data emits a warning `__unavailable__` observation and withholds coverage.
- `applicable: false` is healthy, provides coverage, and emits no finding.
- A slow unreachable host is skipped by the slow pack; `host_unreachable` remains owned by the fast pack.
- Rule evaluation is deterministic and contains no network, filesystem, Proxmox, registry, or LLM access.
- Keep all underlying findings; report volume capping is later work.
- `go test ./...`, `go vet ./...`, `gofmt -l .`, and `go build -o bin/localirs ./cmd/localirs` must pass.

---

## File Map

**Create:**

- `internal/rules/slow.go` — normalized slow data types and pure evaluators.
- `internal/rules/slow_test.go` — table-driven threshold, malformed, applicability, and evidence tests.
- `testdata/sweep-slow-fixture.json` — realistic slow payload used by contract and integration tests.

**Modify:**

- `internal/finding/model.go` — eight slow check constants.
- `internal/finding/model_test.go` — check vocabulary assertions.
- `internal/rules/fast.go` — evaluator dispatch and fast/slow separation.
- `internal/rules/fast_test.go` — prove fast behavior is unchanged when `Input.Sweep` is `fast` or empty.
- `internal/storage/findings_test.go` — slow lifecycle and unavailable-coverage persistence checks.
- `internal/sweep/contract_test.go` — parse the slow fixture and reject malformed slow check status/reason shapes.
- `tests/integration/phase1_collection_test.go` — ingest the slow fixture and assert dataset-linked findings.

---

### Task 1: Add the slow check vocabulary and fixture contract

**Interfaces:**

```go
const (
	CheckOSEOL              = "os_eol"
	CheckSecurityUpdates    = "security_updates"
	CheckRebootRequired     = "reboot_required"
	CheckImageStale         = "image_stale"
	CheckImageCVE           = "image_cve"
	CheckProxmoxBackupStale = "proxmox_backup_stale"
	CheckProxmoxStorage     = "proxmox_storage"
	CheckZpoolHealth        = "zpool_health"
)
```

- [ ] **Step 1: Write vocabulary tests.** Assert every constant has the exact wire spelling above and that the slow fixture contains all eight check names for each reachable host.
- [ ] **Step 2: Create `testdata/sweep-slow-fixture.json`.** Include one healthy reachable host, one host exercising every finding condition, one host with `applicable: false` image/Proxmox/ZFS checks, one host with an unavailable check, and one unreachable host. Use no top-level collection timestamp.
- [ ] **Step 3: Run the focused tests to prove the fixture/constant contract.** Run `go test ./internal/finding ./internal/sweep -run 'Slow|CheckVocabulary' -v`; the new tests must fail until the constants and fixture exist.
- [ ] **Step 4: Add the constants and commit the contract slice.** Use `git add internal/finding/model.go internal/finding/model_test.go testdata/sweep-slow-fixture.json internal/sweep/contract_test.go` and commit with `feat(rules): define slow check vocabulary`.

### Task 2: Write failing pure evaluator tests

**Expected observations:**

- `os_eol`: critical on/past EOL; warning within 90 days; subject `<os_id>:<version_id>`.
- `security_updates`: one observation per non-empty severity bucket; subject is the normalized bucket; `critical` is critical and all other buckets are warning.
- `reboot_required`: warning subject `reboot` when required.
- `image_stale`: warning per stale image reference.
- `image_cve`: critical for Trivy `critical`, warning for all other severities; subject `<digest>:<vulnerability-id>:<package>`.
- `proxmox_backup_stale`: critical with no successful backup; warning when last success exceeds `expected_within_seconds`; subject `vmid:<id>`.
- `proxmox_storage`: warning at 85% and critical at 92%, subject `<storage>`.
- `zpool_health`: critical when pool health is not `ONLINE`, warning for non-zero scrub errors, with subjects `<pool>` and `<pool>:scrub`.

- [ ] **Step 1: Add table-driven tests for healthy, boundary, and finding payloads.** Assert exact observation keys, severities, subjects, evidence fields, and coverage pairs. Include 84/85/91/92/100 storage values and EOL dates at 90 days, 91 days, and the collection date.
- [ ] **Step 2: Add malformed and blind-spot tests.** Cover missing checks, `unavailable` with a reason, malformed JSON, invalid percentages, missing EOL dates, invalid backup windows, image partial availability, duplicate CVE entries, and non-applicable checks. Assert unavailable checks have no coverage and do not resolve old issues.
- [ ] **Step 3: Add dispatch regression tests.** A slow input must not receive fast missing-check observations; a fast input must not receive slow missing-check observations; an empty `Input.Sweep` must retain the existing fast behavior.
- [ ] **Step 4: Run `go test ./internal/rules -run 'Slow|Dispatch' -v` and confirm failure.** The package should fail because `EvaluateSlow` and the slow dispatch do not exist yet.

### Task 3: Implement the pure slow evaluator

**Internal normalized types:**

```go
type osEOLData struct { Applicable bool; OSID, VersionID, EOL string }
type securityUpdatesData struct { Applicable bool; Updates []securityUpdate }
type rebootRequiredData struct { Applicable, Required bool; Reasons []string }
type imageStaleData struct { Applicable bool; Images []staleImage; Unavailable []imageUnavailable }
type imageCVEData struct { Applicable bool; Images []cveImage; Unavailable []imageUnavailable }
type backupData struct { Applicable bool; VMID int; Node, LastSuccessAt string; ExpectedWithinSeconds int64 }
type storageData struct { Applicable bool; Datastores []datastore }
type zpoolData struct { Applicable bool; Pools []poolHealth }
```

- [ ] **Step 1: Implement safe check dispatch.** Add `slowChecks` in deterministic order, decode each raw check with strict trailing-JSON detection, recover evaluator panics into `__unavailable__`, and continue with remaining checks.
- [ ] **Step 2: Implement applicability and coverage.** For enabled present/reachable hosts, missing or unavailable checks produce `unavailable` and no coverage; valid `applicable:false` data adds coverage; valid applicable data adds coverage even when its list is empty. Skip all slow checks for absent/unreachable hosts.
- [ ] **Step 3: Implement `os_eol` and `security_updates`.** Parse the RFC3339-free `YYYY-MM-DD` EOL date in UTC against `Input.CollectedAt`; bucket updates by normalized severity; preserve first 100 evidence entries per bucket and set `truncated` when more exist.
- [ ] **Step 4: Implement reboot and image rules.** Emit the exact subjects and severity policy above; deduplicate image CVEs by digest/id/package; emit available image findings alongside one unavailable observation when the image `unavailable` list is non-empty, and withhold coverage in that case.
- [ ] **Step 5: Implement Proxmox and ZFS rules.** Validate VMID/window/percentage/pool fields before producing observations; never interpret zero or missing expected backup data as healthy.
- [ ] **Step 6: Dispatch in `rules.Service.Evaluate`.** Treat `"fast"` and empty sweep names as the existing fast path (including restart-state loading); dispatch `"slow"` to `EvaluateSlow`; reject any other sweep name with a named error.
- [ ] **Step 7: Run pure tests and vet.** Run `go test ./internal/rules -v` and `go vet ./internal/rules`; verify all eight rule families and fast regressions pass.
- [ ] **Step 8: Commit the evaluator slice.** Use `git add internal/rules/fast.go internal/rules/fast_test.go internal/rules/slow.go internal/rules/slow_test.go` and commit with `feat(rules): evaluate slow sweep findings`.

### Task 4: Prove generic storage lifecycle behavior

- [ ] **Step 1: Add storage integration coverage for a slow observation.** Record a slow sweep with one warning, query it through the existing findings repository, and assert its `check_name`, evidence, dataset ID, and effective status.
- [ ] **Step 2: Add an unavailable persistence test.** Record a slow sweep with an existing finding and an unavailable observation for the same check; assert the existing finding remains ongoing rather than resolving.
- [ ] **Step 3: Run focused storage integration tests.** With PostgreSQL running, run `LOCALIRS_TEST_DATABASE_URL='postgres://localirs:localirs@127.0.0.1:55433/localirs?sslmode=disable' go test -tags=integration ./internal/storage -run 'Slow|Finding' -v`.
- [ ] **Step 4: Commit the lifecycle proof.** Use `git add internal/storage/findings_test.go` and commit with `test(storage): cover slow finding lifecycle`.

### Task 5: Verify the slow contract end to end

- [ ] **Step 1: Update the sweep contract test.** Parse the committed slow fixture through `sweep.Parse`, assert its sweep name is `slow`, and assert invalid slow check status/reason cases are rejected by the same top-level contract.
- [ ] **Step 2: Extend the fake-Paimon integration.** Ingest the slow fixture through the real synchronizer/evaluator path and assert every finding cites the slow dataset ID and `/healthz` reports slow fresh.
- [ ] **Step 3: Run the complete rule and integration gates.** Run `go test ./...`, the storage/integration command above, `go vet ./...`, `gofmt -l .`, and `go build -o bin/localirs ./cmd/localirs`.
- [ ] **Step 4: Commit the fixture/integration slice.** Use `git add internal/sweep/contract_test.go tests/integration/phase1_collection_test.go` and commit with `test(localirs): prove slow findings end to end`.
