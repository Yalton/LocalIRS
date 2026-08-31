Implementation

- Added `internal/rules/slow_test.go` with table-driven pure slow-evaluator RED tests for healthy payloads, EOL/storage boundaries, full finding payloads, missing-check blind spots, explicit unavailable reasons, malformed JSON, missing EOL dates, invalid Proxmox storage percentages, invalid backup windows, image partial availability, duplicate CVE deduplication, and non-applicable coverage.
- Extended `internal/rules/fast_test.go` with sweep-dispatch regressions asserting a slow input must not inherit fast missing-check observations, a fast input must not inherit slow missing-check observations, and an empty sweep must keep the existing fast behavior.
- Kept the task scoped to tests only. No production files or non-rules packages were modified.

Tests And RED Evidence

- RED command: `go test ./internal/rules -run 'Slow|Dispatch' -v`
- Result: expected failure.
- Failure excerpt:

```text
# localirs/internal/rules [localirs/internal/rules.test]
internal/rules/slow_test.go:131:13: undefined: EvaluateSlow
internal/rules/slow_test.go:245:13: undefined: EvaluateSlow
FAIL	localirs/internal/rules [build failed]
FAIL
```

- Interpretation: the new tests compile cleanly enough to reach the intended missing-symbol failure. The package still lacks `EvaluateSlow`, so Task 3 owns the next step. The new dispatch regressions are present in `fast_test.go` and will execute once the slow evaluator exists.

Changed Files

- `internal/rules/fast_test.go`
- `internal/rules/slow_test.go`

Self-Review

- Confirmed the edits stayed within the two allowed test files plus this report.
- Used literal expected subjects, severities, coverage pairs, and evidence payloads instead of deriving expectations from the future implementation.
- Ran `gofmt -w internal/rules/fast_test.go internal/rules/slow_test.go` and `git diff --check`; formatting and whitespace are clean.
- Verified the focused RED run fails for the intended missing slow evaluator rather than syntax errors or unrelated package issues.

Concerns

- Because the package currently stops at the missing `EvaluateSlow` symbol, the new runtime dispatch assertions in `fast_test.go` cannot execute until Task 3 adds the slow evaluator entry point.
- The slow-test evidence shapes for bucketed security updates and partial image availability are now defined by these tests; Task 3 should implement those payloads exactly or update the contract deliberately.

Fix Round 1

Implementation/Tests

- Added `TestEvaluateSlowUnreachableHostProducesEmptyBatch` for a host with `Present:false` and `Reachable:false`; it requires no observations, coverage, or container state, including no `host_unreachable` finding.
- Added `TestEvaluateSlowBackupStalenessUsesStrictlyGreaterThanWindow` with an exactly-at-window healthy backup and a one-second-beyond warning.
- Added an `applicable:false` `proxmox_backup_stale` case to `TestEvaluateSlowMalformedBlindSpotsAndApplicability` and require full slow coverage.
- Extended `TestEvaluateSlowHealthyBoundaryAndFindingPayloads` with low/unknown security-update and CVE warning cases plus an ONLINE pool with independent scrub warning behavior.
- Added `TestEvaluateSlowInvalidStoragePercentagesWithholdCoverage` for 101, negative, and missing percentages, requiring an unavailable warning and no storage coverage while retaining other coverage.
- Added `TestEvaluateSlowSecurityUpdateEvidenceTruncatesAfterFirstHundred`, asserting a count of 101, the first 100 entries in order, and `truncated:true`.

RED Evidence

- Exact command: `go test ./internal/rules -run 'Slow|Dispatch' -v`
- Exit status: `1`
- Exact output:

```text
# localirs/internal/rules [localirs/internal/rules.test]
internal/rules/slow_test.go:141:13: undefined: EvaluateSlow
internal/rules/slow_test.go:157:11: undefined: EvaluateSlow
internal/rules/slow_test.go:172:11: undefined: EvaluateSlow
internal/rules/slow_test.go:306:13: undefined: EvaluateSlow
internal/rules/slow_test.go:338:13: undefined: EvaluateSlow
internal/rules/slow_test.go:382:11: undefined: EvaluateSlow
FAIL	localirs/internal/rules [build failed]
FAIL
```

- Exact formatting/whitespace command: `gofmt -w internal/rules/slow_test.go internal/rules/fast_test.go && git diff --check`
- Output: none; exit status `0`.

Changed Files

- `internal/rules/slow_test.go` (fix-round-1 test additions only)
- `internal/rules/fast_test.go` remains unchanged from the prior Task 2 commit; its dispatch regressions are retained.
- No production files were changed.

Self-Review

- Mapped all seven review bullets to named tests or explicit cases above.
- Verified the exact backup timestamps differ by one second around 86,400 seconds and that the truncation test checks all 100 retained entries rather than only the length.
- Verified invalid storage variants run as independent subtests so the negative and missing `pct` paths cannot be hidden by the existing 101 case.
- Re-ran the required RED command after formatting; the only failure is the Task 3-owned missing `EvaluateSlow` symbol.

Concerns

- The pure evaluator and slow dispatch are intentionally still absent, so the new runtime assertions cannot execute until Task 3; this is the expected RED boundary.
- Missing-storage evidence asserts a non-empty reason rather than a specific wording because the contract requires visibility of the reason, not a fixed error string.
