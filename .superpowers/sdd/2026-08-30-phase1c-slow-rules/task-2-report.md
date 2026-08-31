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
