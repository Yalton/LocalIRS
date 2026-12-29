# Development

## The checks CI runs

`.gitea/workflows/ci.yml` runs these on every pull request, within 15 minutes:

```sh
gofmt -l .                                # must print nothing
go vet ./...
go test ./...
docker compose up -d --wait postgres
LOCALIRS_TEST_DATABASE_URL='postgres://localirs:localirs@127.0.0.1:55433/localirs?sslmode=disable' \
  go test -tags=integration ./...
sh playbooks/tests/run-slow-shell-tests.sh
sh playbooks/tests/run-deploy-shell-tests.sh
sh playbooks/tests/run-image-controller-fake-tool-tests.sh
python3 playbooks/tests/check-slow-collectors-static.py
python3 tests/test_architecture.py
```

They need no Ansible, network or root, only Go, Docker for the database,
`/usr/bin/python3` with PyYAML, and GNU coreutils. Each integration test makes
its own schema. In a container whose first process does not collect orphaned
processes, run the test commands under `python3 .gitea/reap.py`.

CI does not run the playbooks themselves. See "Checking the playbooks" in
[operations.md](operations.md).

## The architecture map

`architecture/localirs.c4` draws every package under `internal/` and every
import between them. `tests/test_architecture.py` fails when the code and the
map differ, so a new package or import goes into the map in the same change.

## How findings are written

A sweep's findings are written set-based inside the sweep's transaction: one
query each for host names, the existing findings (locked `FOR UPDATE`),
recent resolutions (flapping), and the covered open findings, then one
multi-row INSERT, UPDATE and `finding_events` INSERT each. The original
per-observation path (three or four round trips per finding) is kept in
`internal/storage/findings_sequential_test.go`, and
`TestBatchedFindingWritesMatchTheSequentialPath` runs a randomized sequence of
sweeps, acks, suppressions and suppression rules through both and requires
identical `findings` rows and per-finding event histories. To time a real
payload (rules evaluation plus persistence) through both paths, and compare
the resulting state, point `LOCALIRS_INGEST_TIMING_PAYLOAD` at a captured
sweep document:

```sh
LOCALIRS_TEST_DATABASE_URL=... LOCALIRS_INGEST_TIMING_PAYLOAD=/path/to/slow.json \
  go test -tags=integration -run TestIngestTimingOnARealPayload -v ./internal/storage
```

On the 2026-10-05 slow dataset (12 hosts, 21,251 observations) against local
Postgres 17 it takes about 2s batched versus 12s sequential, for both a first
ingest and a repeat.
