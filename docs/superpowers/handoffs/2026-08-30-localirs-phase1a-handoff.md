# LocalIRS — Handoff after Phase 1a

**Date:** 2026-08-30
**State:** Phase 1a merged to `master` as `11a2e6a` and pushed. Three plans remain.
**Read this first if you are picking LocalIRS up cold.**

---

## What LocalIRS is

LocalIRS audits a homelab fleet the way a junior SRE would: it collects facts on a
schedule, applies deterministic rules to produce findings, tracks those findings over
time, and writes a report a human reads once a day. **It diagnoses; it never
remediates.**

The problem it solves is fragmentation. Tools exist for metrics, container health, and
vulnerability scanning, but each answers one question about one layer and none says
"here is what is wrong with your lab this morning."

## What is actually built

**Only the collection spine.** Sweeps run, land, and are recorded per host, and
`/healthz` tells you honestly when they stop.

There are deliberately **no findings, no rule engine, no report, and no alert
trigger.** Do not mistake a running collection spine for a working audit — the README
says this too, on purpose.

The pipeline as shipped:

```
  interval ──> Paimon ──shell──> ansibleBox ──> 20 targets
                 │              (ansible-playbook, JSON to stdout)
                 ├── raw dataset stored byte-exactly
                 └── subscription webhook ──> LocalIRS
                                                 │
                                     fetch raw ─ parse ─ resolve hosts
                                                 │
                                        sweeps + sweep_hosts rows
```

## Where things live

| What | Where |
|---|---|
| Repo | `/data/fast/Projects/Tech/Homelab/LocalIRS`, own git repo |
| Remote | `git@repo.billbert.co:yalt/LocalIRS.git` (private), `master` tracks `origin/master` |
| Spec | `docs/superpowers/specs/2026-08-29-localirs-fleet-audit-design.md` |
| Plan 1a | `docs/superpowers/plans/2026-08-30-phase1-sweep-collection.md` |
| Paimon | `/data/fast/Projects/Tech/ProgramsBots/Paimon`, separate repo and service |

## The four-plan decomposition

Phase 1 of the spec was split into four plans, because it is four subsystems and one
plan for all of it would have argued against APIs that shift as they are built.

1. **1a — collection spine.** ✅ Done, merged, pushed.
2. **1b — fast-sweep rule pack.** Finding model, lifecycle (`new`/`ongoing`/`resolved`/`acked`/`suppressed`), the 5 fast checks, noise control. **Next.**
3. **1c — slow sweep.** The 8 daily checks, Proxmox API, Trivy, the endoflife.date cache.
4. **1d — reporting.** Renderer, LLM boundary, report to file and Paimon, Kuma trigger.

## Running and verifying it

```sh
docker compose up -d postgres          # PostgreSQL 17 on 127.0.0.1:55433

go test ./... && go vet ./... && gofmt -l . && go build -o bin/localirs ./cmd/localirs

LOCALIRS_TEST_DATABASE_URL='postgres://localirs:localirs@127.0.0.1:55433/localirs?sslmode=disable' \
  go test -tags=integration ./internal/storage ./tests/integration -v
```

All of the above were green at `11a2e6a`, run uncached on the merged tree.

**Ansible is not installed on the development machine and must not be.** The playbooks'
local gate is the Go contract test over `testdata/sweep-fast-fixture.json`. Their real
gate is `ansible-playbook --syntax-check playbooks/fast_sweep.yml` on ansibleBox.

## Decisions worth not relitigating

Each of these was argued out once. The reasoning is in the code comments; this is the
index.

- **LocalIRS parses raw bytes and never reads Paimon's discovered structure.** It owns a
  versioned contract with its own playbooks; routing that through a general-purpose
  inference layer would make correctness depend on a heuristic guessing right about a
  document LocalIRS itself produced. It also means a Paimon discovery failure cannot
  blind the audit.
- **The host registry seeds from the committed Ansible inventory, not the Proxmox API.**
  The inventory *is* what Ansible targets, so it cannot disagree with what gets swept,
  and LocalIRS starts when Proxmox is down. Proxmox enrichment arrives in 1c with the
  checks that need VMID and node placement.
- **A host absent from the inventory is disabled, never deleted.** Its history references
  its row.
- **Reconciling to an empty inventory is refused, at two layers.** `name <> ALL('{}')` is
  vacuously true for every row, so an empty slice reaching the repository would disable
  the entire fleet.
- **`ok` means the fleet reported.** Both drift directions — payload host unknown to the
  registry, and enabled registry host absent from the payload — make the outcome
  `partial` and are named in `error`.
- **A check that could not run is `unavailable` with a reason, never conflated with one
  that passed.** An unavailable check with no reason is refused outright.
- **`/healthz` needs no bearer token and returns 200 even when degraded.** It is what you
  reach for when something is already wrong; the body carries the verdict, and a non-200
  would make a supervisor restart a service whose only problem is that something upstream
  stopped feeding it.
- **Staleness is measured from Paimon's collection time, not LocalIRS's ingest time.**
  Paimon retries deliveries with backoff up to ~30 minutes, so ingest time would report
  fresh when the newest real sweep was half an hour old.

The organizing principle behind all of it: **nothing fails into silence.** Every failure
leaves a durable artifact — a row, a health field, or a logged error with a stable
`error_class`. If you add a path that can fail quietly, you have broken the thing this
service exists to be.

## The one deferred item plan 1b must carry

**Ingest-gap detection.** After a LocalIRS outage longer than Paimon's six delivery
attempts (~30 minutes of cumulative backoff), those sweeps are lost permanently — and the
moment any later sweep lands, `/healthz` returns to `ok` with **no artifact anywhere**.

The fix is a startup catch-up: list Paimon's datasets for the registered source since the
newest local `collected_at`, and ingest what is missing. That also repairs the
rebuilt-LocalIRS-database case for free, since Paimon keeps its rows.

It was deferred because it is a feature with its own tests, not a patch — not because it
is unimportant. **It must appear in plan 1b's scope.**

## Before this runs against the real fleet

In descending order of how likely it is to bite:

1. **Syntax-check and then actually run the playbooks on ansibleBox.** They have never
   executed. The fixture proves only that the Go parser accepts the shape someone
   *believed* Ansible emits. The `combine(recursive=true)` accumulation, the `product()`
   over 20×4 pairs, and the dunder-key access are all untested Jinja.
2. **`ansible_admin` needs sudo on every target**, not merely SSH. Expect it to be wrong
   on `truenas` or a Pi. Failures are guarded now, so it surfaces as `unavailable` with a
   reason rather than a vanished check — but it will surface.
3. **`PAIMON_ENABLE_EXEC_CONNECTORS=true`** must be set on Paimon or LocalIRS refuses to
   start. The error names both plausible causes, because Paimon returns a bodiless 400
   that cannot distinguish them.
4. **Deploy `run-sweep.sh` to `/opt/localirs/playbooks/bin/`**, the path baked into the
   registered source. Paimon execs without a shell and with only `PATH`, `HOME`, `LANG`,
   `TZ`, `SSH_AUTH_SOCK` — so the script runs with *Paimon's* `HOME`, and therefore
   Paimon's `~/.ansible.cfg` and `~/.ssh`.
5. **`ansibleBox` is in the `guests` group and sweeps itself over SSH.** Without
   key-based SSH-to-self it reads as a dead host every cycle.
6. **`pi-one` and `pi-two` in `playbooks/inventory.yml` are placeholder hostnames.**
   Replace them or they are permanently red — and an operator who learns to ignore two red
   hosts will ignore the third.
7. **There is no deployment artifact.** No Dockerfile, no systemd unit, and
   `LOCALIRS_INVENTORY_PATH` defaults to a CWD-relative path. `go run ./cmd/localirs` with
   a sourced `.env` is a dev recipe, not a deployment.

## Trust the code over the plan

Plan 1a's own code snippets were wrong in several places and were corrected during the
run. If the plan and the code disagree, **the code is right.** The notable corrections:

- The spec said a check reports "one of `ok`, `data`, or `unavailable`" while its own
  example showed `data` alongside `ok`. There are **two** statuses; `data` is a field.
- The plan's `findmnt -J -o TARGET,PCENT` and `df -i --output=target,ipcent` are both
  invalid CLI syntax. `PCENT`/`IPCENT` are `df`'s column names, not `findmnt`'s.
- The plan's fingerprint decoded JSON numbers into `float64`, which collides distinct
  integers past 2^53 — so a changed value could fingerprint as unchanged.
- The plan's migration runner created its bookkeeping table before the schema existed, and
  used the same `public.schema_migrations` name Paimon uses with a different column.
- The plan's `matchSubscription` ignored `source_id`, so a subscription pointed at a stale
  source read as "found" and nothing was ever delivered.

**Lesson worth carrying:** "I cannot run Ansible" does not mean "I cannot run the commands
Ansible would run." `findmnt`, `df`, `docker`, `systemctl`, and `journalctl` are all
installed, and running them directly caught several of the above in seconds.

## Paimon context

Paimon is a separate, already-shipped service that registers data sources, polls them,
stores payloads byte-exactly, and notifies subscribers. LocalIRS depends on three
capabilities added to it for this work (Paimon's phase 8):

- **Source labels** — how LocalIRS finds its own source idempotently across a rebuilt
  database.
- **Collect-now** (`POST /api/v1/sources/{id}/collect`) — unused by 1a; **plan 1d's Kuma
  trigger needs it.**
- **Subscriptions** — the webhook LocalIRS receives. Delivery is **at-least-once**, which
  is why `sweeps.dataset_id` is unique and a redelivery is a no-op.

⚠️ **One thing to check:** Paimon's `origin/master` is at `68a8327`, which merged a
phase-7 dashboard branch on top of the phase-8 work. Phase 8 was verified at `f0dd848`;
`68a8327` is a combined tree that this session never tested. Run Paimon's suites against
current master before trusting it.

## What to do first in the next session

1. Read this file, then `README.md`, then `internal/sweep/service.go` — that last one is
   where the collection path's decisions actually live.
2. Decide whether to write plan 1b (rule engine) or to first deploy 1a to ansibleBox and
   let a week of real sweeps shake out the playbooks. **The second is probably the better
   order** — 1b's rule pack is written against payload shapes that have never been
   produced by a real host.
3. Whichever you choose, plan 1b must carry the ingest-gap catch-up above.
