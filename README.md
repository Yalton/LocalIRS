# LocalIRS

LocalIRS is a local-first Go service that audits a homelab fleet: Ansible
sweeps the hosts, Paimon stores and delivers what they report, and LocalIRS
turns those deliveries into a per-host record of what the fleet looked like
at each sweep. It shares its database instance with Paimon but keeps its own
schema, and it depends on Paimon for storage and delivery the same way any
other Paimon subscriber would -- there is no private channel between them.

## What phase 1b is, and what it is not

This phase ships the collection spine plus the first finding-producing rule
pack: an Ansible playbook produces a sweep document, Paimon stores it and
delivers a webhook, and LocalIRS parses it, resolves its hosts against the
registry, evaluates the four fast checks, and persists the sweep, findings,
events, and rule state atomically. `GET /healthz` reports whether sweeps are
still being delivered recently enough to satisfy each sweep's freshness
window; it does not prove that the latest remote checks succeeded or that the
latest payload contained no `unavailable` blind spots.

Findings have stable identities based on host UUID, check, and subject. They
move through `new`, `ongoing`, `resolved`, `acked`, and `suppressed` states;
missing or unavailable data never resolves an existing issue. Startup lists
Paimon's retained datasets and catches up anything newer than the durable
checkpoint before the HTTP listener starts, so a LocalIRS restart does not
silently lose sweeps.

Phase 1b still has no generated report, notification channel, or Kuma
trigger. Volume capping and prose reporting are later work; this phase keeps
all underlying findings durable and queryable.

Phase 1b also collects only the **fast** sweep. `internal/app.SweepIntervals`
already carries a `slow` entry, and `/healthz` reports it, because the health
endpoint's shape needs to be right before there is anything to report on --
but no playbook, role, or Paimon source exists for it yet. `/healthz` will
report `slow` as stale, always, until that lands. That is correct output for
what is actually deployed, not a bug.

## Prerequisites

- Go 1.26
- Docker Compose, for PostgreSQL
- `curl`, for the example requests below
- A running Paimon instance LocalIRS can reach -- Paimon is a separate
  repository with its own README covering how to run it
- An Ansible controller host (called `ansibleBox` in this fleet) with
  `ansible-playbook`, this repository's `playbooks/` tree, and SSH
  connectivity to every target in `playbooks/inventory.yml`. Nothing in this
  repository invokes `ansible-playbook` as part of building, testing, or
  running the Go service, so those controller-side binaries are not required
  on the machine that only develops LocalIRS.
- On every target host in `playbooks/inventory.yml`: a working remote Python
  interpreter for Ansible's builtin modules, plus an `ansible_admin` login
  that can satisfy `become: true` noninteractively. If `ansible_admin`
  connects but `sudo` is missing, denied, or prompts for a password, the host
  still lands in the sweep as reachable and the privileged checks are
  localized as `unavailable` with the sudo failure reason instead of being
  misreported as healthy. Targets do not need the Ansible controller binaries
  installed.

## Run it

Start PostgreSQL on loopback:

```sh
docker compose up -d postgres
```

This creates the `localirs` database and user `compose.yaml` already
declares (`localirs`/`localirs` on `127.0.0.1:55433`), on a named volume
that survives `docker compose down`.

Copy the example configuration and fill in the two tokens:

```sh
cp .env.example .env
$EDITOR .env
set -a
. ./.env
set +a
go run ./cmd/localirs
```

`main` applies every embedded migration on startup (`internal/storage`'s
`ApplyMigrations`, under a Postgres advisory lock, so two instances starting
at once cannot race each other), reconciles the host registry against
`LOCALIRS_INVENTORY_PATH`, registers LocalIRS's Paimon source and
subscription (`bootstrap.Ensure`), and catches up retained datasets before it
starts listening. All four steps are fatal on failure and none are optional:
a service that started having failed to register or recover its collection
would sit there looking healthy while receiving nothing, forever.

## Configuration

Every variable LocalIRS reads, all with the `LOCALIRS_` prefix
(`internal/app/config.go` is the source of truth; `.env.example` carries the
same list with working defaults):

- `LOCALIRS_HTTP_ADDR` -- where LocalIRS listens. Defaults to
  `127.0.0.1:8090`. Loopback only; this is a lab-network service, never
  intended to be reachable from outside it.
- `LOCALIRS_DATABASE_URL` -- LocalIRS's own Postgres connection string.
  Required. The shipped default carries `?search_path=localirs`: LocalIRS
  shares its database instance with Paimon but keeps its own schema, and
  `search_path` is what selects it. `ApplyMigrations` creates the `localirs`
  schema itself, before anything else, precisely when the connection's own
  `search_path` names it -- so this is not optional configuration a deployer
  can skip. Without it, both services' tables land in `public`, and
  LocalIRS's migration bookkeeping table is deliberately named
  `localirs_schema_migrations` (not `schema_migrations`) specifically so
  that landing in the same schema as Paimon's own bookkeeping table --
  `public.schema_migrations`, with a different column (`version`, not
  `name`) -- cannot make either service fail to start.
- `LOCALIRS_AUTH_TOKEN` -- required and validated non-empty at startup. It
  authenticates the operator-facing `/api/v1/findings` and
  `/api/v1/suppressions` routes with `Authorization: Bearer <token>`;
  `/webhooks/paimon` uses its separate webhook secret and `/healthz` is
  deliberately open.
- `LOCALIRS_PAIMON_BASE_URL` / `LOCALIRS_PAIMON_TOKEN` -- where Paimon is and
  the bearer token LocalIRS authenticates to it with. Both required.
- `LOCALIRS_PAIMON_WEBHOOK_URL` -- the URL **Paimon** POSTs
  `dataset.discovered` deliveries to. This is LocalIRS's own
  `/webhooks/paimon` endpoint, but from Paimon's network vantage point, not
  LocalIRS's: it must be reachable from wherever Paimon runs, and there is
  no reason to expect it equals `LOCALIRS_HTTP_ADDR` above. On a single
  machine they can coincide; across a network they will not. Config
  validation rejects a value with no scheme or no host at startup, because a
  typo here means LocalIRS starts, looks healthy, and never receives a
  single sweep.
- `LOCALIRS_PAIMON_WEBHOOK_SECRET` / `LOCALIRS_PAIMON_WEBHOOK_SECRET_ENV` --
  two halves of one setting, not two independent ones, and config validation
  refuses to start with only one set. `LOCALIRS_PAIMON_WEBHOOK_SECRET` is
  the value LocalIRS itself requires on an inbound delivery -- it checks
  every webhook POST's `Authorization` header against this. It never leaves
  LocalIRS's own process. `LOCALIRS_PAIMON_WEBHOOK_SECRET_ENV` is not a
  secret at all; it is the **name** of an environment variable, registered
  with Paimon as the subscription's `secret_env`. Paimon does not store a
  credential of its own -- it resolves that named variable from **its own**
  process environment at delivery time and sends the result as
  `Authorization: Bearer <value>`. So the value and the name are not
  interchangeable, and setting them is a two-process operation: a variable
  named by `LOCALIRS_PAIMON_WEBHOOK_SECRET_ENV`, holding the exact same
  string as `LOCALIRS_PAIMON_WEBHOOK_SECRET`, has to exist in **Paimon's**
  environment, not LocalIRS's. Getting only one side right fails silently in
  opposite ways: set the value with no name, and the operator believes
  delivery is authenticated while Paimon still sends it in the clear; set
  the name with no value, and every real delivery is rejected. Leaving both
  empty is a supported, unauthenticated configuration for a trusted lab
  network, exactly like an omitted `secret_env` on the Paimon side.
- `LOCALIRS_INVENTORY_PATH` -- the Ansible inventory Ansible and LocalIRS
  share. Defaults to `playbooks/inventory.yml`, relative to the working
  directory LocalIRS is started from.
- `LOCALIRS_SWEEP_STALE_FACTOR` -- how many of a sweep's own interval may
  pass before its absence is reported by `/healthz`. Defaults to `2`: one
  missed fast sweep (5 minutes) is tolerated as a transient network blip,
  and a second is not.

## Paimon bootstrap

On every start, `bootstrap.Ensure` makes Paimon's configuration match what
LocalIRS needs: a `shell` source running
`/opt/localirs/playbooks/bin/run-sweep.sh fast` on a 300-second interval
with a 240-second timeout, labeled `localirs=sweep, sweep=fast`, and a
subscription to `dataset.discovered` pointed at
`LOCALIRS_PAIMON_WEBHOOK_URL`. It matches by label and by URL-plus-event
rather than by a remembered id -- LocalIRS's own database can be rebuilt
from scratch while Paimon keeps its rows, and an id remembered locally would
be wrong exactly then -- so a second start finds what the first one created
and registers nothing new. `/opt/localirs/playbooks/bin/run-sweep.sh` is a
fixed path: this repository's `playbooks/` directory, `run-sweep.sh`
included, is expected to be deployed there on the Paimon host (`ansibleBox`
in this fleet) so the shell connector can find it.

**Paimon must be started with `PAIMON_ENABLE_EXEC_CONNECTORS=true` or source
creation fails outright.** LocalIRS's fast-sweep source is a `shell`
connector, and Paimon refuses `shell`, `ssh`, and `sql` sources at creation
time -- not just at run time -- unless that variable is set, per its own
README. Paimon answers a refused exec connector and a rejected source
configuration with the identical bare `400` on the wire, so
`bootstrap.Ensure` cannot tell them apart and names both possible causes in
the error it returns rather than asserting the one that is usually right.

## The sweep contract

A sweep document is JSON, schema `localirs.sweep.v1`, produced entirely by
Ansible and never inspected by Paimon's own discovery -- LocalIRS parses the
raw bytes itself (`internal/sweep.Parse`), because running a document
LocalIRS itself produced through a general-purpose structural inference
layer would make the audit's correctness depend on that layer guessing right
about a shape it already controls.

```json
{
  "schema": "localirs.sweep.v1",
  "sweep": "fast",
  "hosts": {
    "mediabox": {
      "reachable": true,
      "checks": {
        "disk_pressure": {
          "status": "ok",
          "data": [{"mount": "/", "pct": 22, "inode_pct": 1}]
        },
        "container_state": {
          "status": "unavailable",
          "reason": "docker not installed or not running"
        }
      }
    },
    "botbox": {
      "reachable": false,
      "checks": {}
    }
  }
}
```

`schema` and `sweep` (`fast` or `slow`) are both closed vocabularies --
anything else is rejected outright, because a payload version or sweep name
nothing recognizes has no interval, no schedule, and no meaning downstream.
Every check reports `status: "ok"` (optionally carrying a `data` value of
whatever shape that check produces) or `status: "unavailable"` with a
mandatory, non-empty `reason`: a blind spot with no explanation defeats the
point of recording it as one. An unreachable host still appears, with
`reachable: false` and an empty `checks` object, rather than being omitted --
omitting it would make "down" indistinguishable from "never asked".

Ingesting a sweep produces exactly one of three outcomes, recorded on the
`sweeps` row:

- **`ok`** -- every host the document names resolved against the registry.
- **`partial`** -- the document is well-formed but names a host the
  registry does not have, or omits an enabled registry host. The other
  hosts' data is still recorded; the `error` column names the drift.
  Discarding the whole sweep over one inventory edit would punish the fleet
  for it, and dropping either mismatch silently would hide the drift that
  caused it.
- **`invalid`** -- the document itself failed to parse (wrong schema, empty
  `hosts`, a check with no `reason` on `unavailable`, and so on). Nothing is
  known about any host, `sweep` is recorded as `"unknown"`, and `error`
  carries the parse failure. `POST /webhooks/paimon` still answers `204` for
  this case: the failure is recorded and durable, not a `500`, because
  retrying an unparseable delivery would not make it parse.

The committed fixture at `testdata/sweep-fast-fixture.json` is a realistic
example of this document, used by `tests/integration`. It predates the
playbooks actually running against real hardware and should be regenerated
from a real sweep's output once they have (see below).

## Fast findings

Every reachable, enabled host is evaluated for these checks:

- `disk_pressure` -- warning at 85% and critical at 92%, independently for
  block and inode usage.
- `container_state` -- non-zero exited containers, unhealthy health, and
  restart-count increases compared with the previous sweep.
- `systemd_failed` -- one warning per failed unit.
- `oom_kill` -- one critical per observed event.

Unreachable hosts produce a critical `host_unreachable` finding. Missing,
unavailable, or malformed check data produces a warning blind-spot finding
and withholds coverage, so the next sweep cannot falsely resolve the old
issue. Findings retain the exact Paimon `dataset_id` and extracted JSON
evidence. The authenticated operator API is:

```text
GET  /api/v1/findings?host=&check=&status=&severity=
POST /api/v1/findings/{id}/ack       {"note":"..."}
POST /api/v1/findings/{id}/suppress  {"until":"RFC3339","note":"..."}
GET  /api/v1/suppressions
POST /api/v1/suppressions
DELETE /api/v1/suppressions/{id}
```

Repeated resolve/reopen cycles trigger a 24-hour automatic suppression after
the fourth reopen. Manual suppression rules use simple `*` and `?` patterns
over host, check, and subject. The API preserves all critical findings;
collapsing a large critical set into a fleet event remains reporting work.

## Playbooks and the fleet inventory

`playbooks/fast_sweep.yml` and its four roles (`disk_pressure`,
`container_state`, `systemd_failed`, `oom_kill`) exist and are committed. They
were first executed against the real fleet from `ansibleBox` on 2026-08-30;
the syntax check and fast-sweep payload gate passed there. The first gate they
need to pass after any playbook change, on `ansibleBox` or wherever they will
actually run, is:

```sh
ansible-playbook --syntax-check playbooks/fast_sweep.yml
```

Only after that passes should it be run for real, followed by checking that the
document it writes matches `internal/sweep.Parse`'s expectations. Run that
gate from the controller that actually has `ansible-playbook`, the inventory,
and SSH reachability to the fleet; do not expect a random target host or a Go
development machine to satisfy the same prerequisites. The controller needs
the Ansible binaries. Each target needs Ansible connectivity, a working remote
Python interpreter, and `ansible_admin` able to satisfy `become: true`
noninteractively. A missing passwordless `sudo` does not make the host
"unreachable": it keeps `reachable: true` and localizes the four privileged
checks as `unavailable`, exactly as `playbooks/tests/fast_sweep_become_failure.yml`
regresses.

When you need a real standalone capture artifact from that controller, keep the
JSON payload and stderr separate, keep both files private, and scan them
without ever putting a real credential on a shell command line:

```sh
umask 077
tmpdir="$(mktemp -d)"
payload="$tmpdir/fast-sweep.json"
stderr_log="$tmpdir/fast-sweep.stderr"
pattern_file="$tmpdir/secret-patterns.txt"
cleanup() {
  rm -rf "$tmpdir"
}
trap cleanup EXIT HUP INT TERM

playbooks/bin/run-sweep.sh fast >"$payload" 2>"$stderr_log"

: >"$pattern_file"
$EDITOR "$pattern_file"

if rg -n -F -f "$pattern_file" "$payload" "$stderr_log"; then
  printf '%s\n' 'protected pattern matched the captured artifacts' >&2
else
  printf '%s\n' 'no protected pattern matched the captured artifacts' >&2
fi
```

`playbooks/bin/run-sweep.sh` already preserves the payload-only contract by
writing the sweep JSON to stdout and Ansible's own chatter to stderr; the
redirections above keep that split intact while creating `0600` files under a
`umask 077` temp directory. Put literal fixed strings in `"$pattern_file"`
and let `rg -F -f` read them from there. Do not paste a real credential
(for example a Proxmox API token secret) into `rg` arguments, `echo`,
`printf`, shell history, or any other command line; type it only inside the
protected temp file and let the `trap` remove that file when the shell exits.

`/healthz` is not the proof step for any of that output. It tells you only
whether a sweep with a given name has arrived recently enough to be fresh. It
does not prove that the remote checks inside that payload succeeded, and it
does not prove that the latest sweep is free of `unavailable` or
blind-spot evidence. Review the payload itself, or the persisted per-check
results, separately. The focused Ansible regressions under `playbooks/tests/`
cover legacy `systemctl` output, comma-bearing command arguments, unreachable
hosts, and missing sudo. The committed fixture remains deliberately small and
continues to exercise an unavailable check for the parser's blind-spot
contract; the real fleet output is validated as a separate integration
artifact.

`playbooks/inventory.yml` is the single source of truth for both what
Ansible targets and what `LOCALIRS_INVENTORY_PATH` reconciles into the host
registry. **`pi-one` and `pi-two`, under the `standalone` group, are
placeholder hostnames** -- they are not real hosts in this fleet -- and must
be replaced with the actual standalone machines before this inventory is run
against it. Every other host listed (the `guests` and `nodes` groups) is a
real name from the fleet this was written against.

## Verify

Run the unit suite, static analysis, and a local build:

```sh
go test ./...
go vet ./...
gofmt -l .
go build -o bin/localirs ./cmd/localirs
```

`gofmt -l .` prints nothing on a clean tree; any path it prints needs
`gofmt -w`.

With PostgreSQL running (`docker compose up -d postgres`), run the
persistence tests and the end-to-end test against an isolated schema:

```sh
LOCALIRS_TEST_DATABASE_URL='postgres://localirs:localirs@127.0.0.1:55433/localirs?sslmode=disable' \
  go test -tags=integration ./internal/storage ./tests/integration -v
```

`tests/integration` stands up a fake Paimon (`httptest.Server`) and the real
LocalIRS handler against a freshly migrated, per-test Postgres schema. It
proves: bootstrap registers a source and subscription on the first run and
nothing on the second; startup catch-up evaluates the committed fixture into
five dataset-linked findings; the later webhook redelivery is idempotent; a
delivery that fails to parse is still recorded, with a non-empty `error`,
answering `204` rather than `500`; and `/healthz` reports `fast` as fresh
right after ingestion and `slow` as stale, because it has never run. That
`/healthz` assertion proves delivery freshness only; it is not evidence that
the latest remote checks succeeded or that the latest sweep contained no
`unavailable` blind spots, so payload/check-result review remains a separate
step.

Stop the local database while keeping its named volume:

```sh
docker compose down
```
