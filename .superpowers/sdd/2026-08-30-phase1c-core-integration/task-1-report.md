# Task 1 Report: Carry the sweep name into evaluation

## Implementation

- Added `Sweep string` to `finding.Input` in `internal/finding/model.go`.
- Passed the parsed payload contract value through evaluation construction in `internal/sweep/service.go` with `finding.Input{Sweep: payload.Sweep, ...}`.
- Kept empty-sweep compatibility for existing direct `finding.Input` callers by relying on the field's zero value rather than introducing defaults or inference.

## Tests

- Added `TestIngestPassesSweepNameToEvaluator` in `internal/sweep/service_test.go`.
- Added `TestInputZeroValueLeavesSweepEmpty` in `internal/finding/model_test.go`.

## TDD Evidence

### RED

Command:

```bash
go test ./internal/sweep -run TestIngestPassesSweepNameToEvaluator -v
```

Observed failure:

```text
internal/sweep/service_test.go:181:21: evaluator.input.Sweep undefined (type finding.Input has no field or method Sweep)
internal/sweep/service_test.go:182:67: evaluator.input.Sweep undefined (type finding.Input has no field or method Sweep)
FAIL    localirs/internal/sweep [build failed]
```

This failed for the expected reason: the evaluator input type did not yet expose the sweep contract field.

### GREEN

Commands:

```bash
go test ./internal/sweep -v
go test ./internal/finding -v
go test ./...
```

Observed result:

- `go test ./internal/sweep -v` passed, including `TestIngestPassesSweepNameToEvaluator`.
- `go test ./internal/finding -v` passed, including the zero-value compatibility check.
- `go test ./...` passed across the worktree.

## Changed Files

- `internal/finding/model.go`
- `internal/finding/model_test.go`
- `internal/sweep/service.go`
- `internal/sweep/service_test.go`

## Self-Review

- Verified the production contract is sourced only from `payload.Sweep`; no inference from Paimon labels or persistence state was introduced.
- Kept the production edit to a single call site that constructs evaluator input, which minimizes behavior risk.
- Added one regression test for the pass-through and one compatibility test for empty sweep behavior.

## Concerns

- No functional concerns in this slice.
- Future rule-pack consumers still need their own tests once they begin branching on `finding.Input.Sweep`.
