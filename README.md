# LocalIRS

LocalIRS is a local-first Go service that audits a homelab fleet. It runs two
Ansible sweeps on a schedule, parses what they report, and keeps a per-host
record of what the fleet looked like at each sweep together with the findings
that follow from it. It needs its own Postgres database and nothing else: no
other service stores or delivers its sweeps.

## What phase 1c is, and what it is not

This phase ships the collection spine plus the first finding-producing rule
pack: LocalIRS's scheduler runs a sweep command, an Ansible playbook produces
a sweep document on its stdout, and LocalIRS parses it, resolves its hosts
against the registry, evaluates the checks, and persists the sweep, findings,
events, and rule state atomically. There are two sweeps, `fast` and `slow`,
each on its own interval, and `GET /healthz` reports each one's freshness
independently. It does not prove that the latest remote checks succeeded or
that the latest payload contained no `unavailable` blind spots.

Findings have stable identities based on host UUID, check, and subject. They
move through `new`, `ongoing`, `resolved`, `acked`, and `suppressed` states;
missing or unavailable data never resolves an existing issue. A sweep that
was missed while LocalIRS was down is not replayed -- nothing collected it --
but on start a sweep that is overdue runs at once, so a restart does not wait
a whole interval before the fleet is looked at again.

LocalIRS sends phone messages itself, through ntfy: when an important service
or a machine dies, for a few other severe problems, and when it is over (see
"Phone alerts" below). Everything else
is left to readers of the findings API -- or of `POST /mcp`, the stateless
read-only MCP endpoint described below -- which exposes a stable
`episode_started_at` for each finding, including a reopened one, and updates
severity when an ongoing disk finding crosses a threshold. Ancilla can read
the `disk_pressure` lifecycle through its existing read-only token and deliver
warning, critical and resolution notices to the Matrix Alerts room. Volume
capping, generated reports and Kuma triggers remain separate.

## Prerequisites

- Go 1.26
- Docker Compose, for PostgreSQL
- `curl`, for the example requests below
- To collect real sweeps: LocalIRS must run on the Ansible controller host
  (called `ansibleBox` in this fleet), as the account that owns the
  controller's SSH keys, with `ansible-playbook`, this repository's
  `playbooks/` tree, and SSH connectivity to every target in
  `playbooks/inventory.yml`. Building and testing need none of that: the
  tests use fake sweep commands, and a development machine can point the two
  `LOCALIRS_SWEEP_*_COMMAND` settings at `cat testdata/sweep-fast-fixture.json`
  and `cat testdata/sweep-slow-fixture.json`.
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

Copy the example configuration and fill in the token:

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
`LOCALIRS_INVENTORY_PATH`, starts listening, and starts the sweep scheduler.
The first two steps are fatal on failure. A sweep that fails is not: it is
recorded, logged, and tried again at its next interval.

## Configuration

Every variable LocalIRS reads, all with the `LOCALIRS_` prefix
(`internal/app/config.go` is the source of truth; `.env.example` carries the
same list with working defaults):

- `LOCALIRS_HTTP_ADDR` -- where LocalIRS listens. Defaults to
  `127.0.0.1:8090`. Loopback only; this is a lab-network service, never
  intended to be reachable from outside it.
- `LOCALIRS_DATABASE_URL` -- LocalIRS's own Postgres connection string.
  Required. The shipped default carries `?search_path=localirs`: LocalIRS
  keeps its tables in its own schema, and `search_path` is what selects it.
  `ApplyMigrations` creates the `localirs` schema itself, before anything
  else, precisely when the connection's own `search_path` names it. Without
  it the tables land in `public`. LocalIRS's migration bookkeeping table is
  deliberately named `localirs_schema_migrations` (not `schema_migrations`)
  so that sharing a schema with another service's bookkeeping table cannot
  make either fail to start.
- `LOCALIRS_AUTH_TOKEN` -- required and validated non-empty at startup. It
  authenticates every operator-facing route, read or write, with
  `Authorization: Bearer <token>`; `/healthz` is deliberately open.
- `LOCALIRS_READ_TOKEN` -- optional. A second bearer token that the read
  routes (findings, containers, suppressions lists) and the MCP endpoint
  `POST /mcp` accept alongside the operator token, but the mutating routes
  refuse: it can look, never ack or suppress.
- `LOCALIRS_SWEEP_FAST_COMMAND` / `LOCALIRS_SWEEP_SLOW_COMMAND` -- the
  command each sweep runs, with `sh -c`. Its stdout is the sweep document.
  Defaults: `/opt/localirs/playbooks/bin/run-sweep.sh fast` and
  `/opt/localirs/playbooks/bin/run-sweep.sh slow`.
- `LOCALIRS_SWEEP_FAST_INTERVAL` / `LOCALIRS_SWEEP_SLOW_INTERVAL` -- the time
  from one run's start to the next, as a Go duration. Defaults: `5m` and
  `24h`.
- `LOCALIRS_SWEEP_FAST_TIMEOUT` / `LOCALIRS_SWEEP_SLOW_TIMEOUT` -- how long
  one run may take before it is stopped. Defaults: `240s` and `1800s`. A
  timeout must be shorter than its sweep's interval; LocalIRS refuses to
  start otherwise.
- `LOCALIRS_SWEEP_MAX_OUTPUT_BYTES` -- the largest document a sweep command
  may print. Defaults to `67108864` (64 MiB). A command that prints more is
  stopped and the run is recorded as failed.
- `LOCALIRS_INVENTORY_PATH` -- the Ansible inventory Ansible and LocalIRS
  share. Defaults to `playbooks/inventory.yml`, relative to the working
  directory LocalIRS is started from.
- `LOCALIRS_MAINTENANCE_PATH` -- the declared maintenance windows file, read
  once at startup. Defaults to `playbooks/maintenance.yml`, which ships with
  the deploy; a host without the file runs with the feature off and logs that
  verdict at startup. A file that exists but does not parse stops startup. See
  "Maintenance windows" below.
- `LOCALIRS_ALERTS_PATH` -- the alerts file, read once at startup. Defaults to
  `playbooks/alerts.yml`, which ships with the deploy. Without the file no
  service is watched by name, and the start log says so. A file that does not
  parse, or that names a machine the inventory does not have, stops startup.
  See "Phone alerts" below.
- `LOCALIRS_SWEEP_STALE_FACTOR` -- how many of a sweep's own interval may
  pass before its absence is reported by `/healthz`. Defaults to `2`: one
  missed fast sweep (5 minutes) is tolerated as a transient network blip,
  and a second is not. Every run that produces a document stores a sweep,
  whether or not the fleet changed, so a sweep is stale exactly when no run
  has produced a document for that long.
- `LOCALIRS_SWEEP_RETENTION` -- how long sweep history (`sweeps`,
  `sweep_hosts` and `sweep_runs` rows) is kept. Defaults to `30d`. The value
  is a whole number of days (`30d`, `7d`) or a Go duration of at least one
  hour (`720h`, `36h`). `0` or `off` switches pruning off and keeps every
  row. Any other value, such as `30` with no unit, stops LocalIRS at startup
  with an error that names the setting. See "Sweep history retention" below.

### Phone alerts

**To change which services alert, edit `playbooks/alerts.yml`.** It is a
commented list: service name, machine, what to look for, on or off, and what
to do first. Merge the change; the deploy carries it to the server and
restarts LocalIRS. No code changes. A typing mistake, or a machine that is not
in `inventory.yml`, fails the checks on the pull request.

What sends a message:

- **An important service is down.** One of its containers or systemd units is
  missing, stopped, failing its own health check, or restarting over and over.
  Containers that Sablier has put to sleep are fine.
- **A machine does not answer.** This holds for every machine in
  `inventory.yml`. The message names the important services on it, and those
  services send nothing of their own meanwhile.
- **LocalIRS cannot look.** Docker or systemd on a machine did not answer for
  `blind_after` (an hour), so its services may be fine or down.
- **Other critical findings** of the checks in `LOCALIRS_NTFY_CHECKS`, such as
  a full disk.

Each message says what is wrong, since when, on which machine and what to do
first. A second message says when it is over, and one reminder a day follows
while it is not (`remind_every`). Checks that report an event and not a state
(`oom_kill`, `proxmox_backup_stale`) have neither.

What does not send a message:

- **A short restart.** A service or machine must be found down by two sweeps
  in a row and for `wait` (5 minutes).
- **A planned restart.** Declare it in `playbooks/maintenance.yml`, or create
  a suppression for the host. Either one silences `host_unreachable` and every
  service on that host. What is still down when it ends is then sent.
- An acknowledged or suppressed finding, and a warning.

More than 5 messages in one cycle go out as one summary.

LocalIRS compares the open findings with what it has sent
(`notifier_alerts`, migration 009) once per `LOCALIRS_NTFY_INTERVAL`. So a
restart repeats nothing, and a message that could not be delivered is sent
later if the problem is still there.

**What LocalIRS cannot tell you.** It cannot report the loss of something it
needs itself: the machine it runs on (ansibleBox), the Proxmox server under
that machine, the home network, the ntfy server or the internet connection
that carries the message. Something outside has to watch LocalIRS; see
"Watching LocalIRS" below. It also sees the VPN only from inside: it checks
that the WireGuard service and its network interface are up on `node00`, not
that a phone can connect from outside, which also needs the router and the
internet connection.

Settings, all off unless both `LOCALIRS_NTFY_URL` and `LOCALIRS_NTFY_TOPIC` are
set (one alone logs a warning at start):

- `LOCALIRS_NTFY_URL` -- the ntfy server, such as `https://ntfy.example.lan`.
- `LOCALIRS_NTFY_TOPIC` -- the topic to publish to.
- `LOCALIRS_NTFY_TOKEN` -- optional access token, sent as
  `Authorization: Bearer`. Never logged.
- `LOCALIRS_NTFY_CHECKS` -- comma-separated checks whose critical findings
  alert. Default:
  `host_unreachable,disk_pressure,oom_kill,zpool_health,proxmox_storage,proxmox_backup_stale`.
  Important services do not depend on it.
- `LOCALIRS_NTFY_INTERVAL` -- how often to look, a Go duration of at least
  `1s`. Default `60s`.
- `LOCALIRS_NTFY_COOLDOWN` -- the least time between two messages for the same
  host and check, so that 50 killed processes in an hour are one message.
  Default `6h`; `0` sends every finding. What it holds back is sent, as one
  message, when it ends. It never applies to a service or a machine that is
  down.

### Watching LocalIRS

`GET /healthz/watch` answers `200` with `"ok": true` while LocalIRS does its
job. It answers `503` with `"ok": false` and the reasons under `problems` when
a sweep is overdue, the database cannot be read, or the ntfy server has not
answered for 10 minutes. It needs no token and shows nothing about the fleet.
`/healthz` keeps answering `200` in those cases, because a supervisor would
otherwise restart a service that a restart does not help.

`watch_address` in `alerts.yml` serves this one route on a second address, so a
watcher on another machine can reach it while the findings stay on
`LOCALIRS_HTTP_ADDR`. The watcher should run on another machine and send its
message by another way than the ntfy server LocalIRS uses.

A setting from an earlier build that this one does not read (the
`LOCALIRS_PAIMON_*` group) is ignored, so an old environment file still
starts the service. Remove those lines when convenient.

## Sweep collection

LocalIRS runs the two sweep commands itself (`internal/collect`).

- **Schedule.** Each sweep has its own loop, so a sweep never overlaps
  itself: the next run cannot start until the previous one has returned. The
  fast and the slow sweep can run at the same time; their writes to the
  database are serialized. The schedule is counted from each run's start. If
  a run takes longer than the interval, the starts it missed are skipped, not
  queued.
- **On start.** A sweep's first run is due one interval after its last run
  started or its last stored sweep was collected, whichever is later (the
  second covers sweeps stored before `sweep_runs` existed). If that time has
  passed, the sweep has never run, or the last time on record is in the
  future (the clock was set back), it runs at once. So a quick restart does not repeat the
  24-hour slow sweep, and a start after a long stop looks at the fleet
  immediately. The HTTP listener does not wait for either.
- **Timeout.** A run that passes its timeout gets `SIGTERM`, sent to the
  command's process group, and that group gets `SIGKILL` 15 seconds later
  if the command has not exited. The signal reaches `run-sweep.sh` but not
  `ansible-playbook`: the wrapper starts the playbook through `timeout(1)`,
  which puts it in a process group of its own. Stopping the playbook is the
  wrapper's job. It traps `SIGTERM` and passes it to `timeout(1)`, which
  signals the playbook's group and kills it 10 seconds later if it is still
  there; the wrapper exits after that, inside the 15 seconds. A sweep
  command that is not `run-sweep.sh` must likewise stop what it started when
  it gets `SIGTERM`, or keep it in its own process group.
- **The wrapper's own limit.** `run-sweep.sh` bounds the playbook with
  `LOCALIRS_SWEEP_TIMEOUT_SECONDS`. LocalIRS sets that variable for every
  run from the sweep's own timeout: the timeout less 20 seconds or one
  thirtieth of it, whichever is larger (220 for the fast default of 240,
  1740 for the slow default of 1800). So in practice the wrapper stops the
  playbook first, says why on stderr and exits non-zero, and the timeout
  above is the backstop. A `LOCALIRS_SWEEP_TIMEOUT_SECONDS` in the service's
  environment is overridden; change `LOCALIRS_SWEEP_FAST_TIMEOUT` or
  `LOCALIRS_SWEEP_SLOW_TIMEOUT` instead.
- **Output.** Stdout is read up to `LOCALIRS_SWEEP_MAX_OUTPUT_BYTES`; past
  that the command is stopped. Only the last 2 KB of stderr are kept, for
  the failure record.
- **Failures.** A command that exits non-zero, times out, prints too much,
  or prints something that is not a sweep document is recorded and logged
  (`error_class=sweep_failed`, `sweep_timeout` or `sweep_invalid`). Storing
  a document has a 10-minute limit; passing it is a `failed` run too. A
  panic during a run is caught, logged with its stack
  (`error_class=sweep_panic`) and recorded as `failed`. Nothing a sweep does
  stops the service or the other sweep.
- **Retry.** After a run that was not `ok`, the sweep is tried again at its
  next interval or 15 minutes after the run ended, whichever is sooner. For
  the fast sweep that is its normal schedule; for the slow sweep it means a
  failure does not stand for 24 hours. The rule survives a restart. After
  an `ok` run the sweep is back on its interval.
- **Shutdown.** On `SIGTERM` or `SIGINT`, LocalIRS stops a running sweep the
  same way as on a timeout, waits for it to be gone, then closes the
  listener. A run interrupted this way is not recorded, so the sweep counts
  as due on the next start.
- **Environment.** The command inherits LocalIRS's environment except
  `LOCALIRS_DATABASE_URL`, `LOCALIRS_AUTH_TOKEN`, `LOCALIRS_READ_TOKEN` and
  every `LOCALIRS_PAIMON_*` name (an old environment file may still carry a
  token and a webhook secret there), which the sweep has no use for, and
  with `LOCALIRS_SWEEP_TIMEOUT_SECONDS` set as described above.

Every finished run has a row in `sweep_runs`: its id, sweep, start and finish
time, `status` (`ok`, `invalid`, `failed` or `timeout`), exit code, output
size, and for a failure the reason with the end of stderr. `/healthz` shows
the latest one per sweep as `last_run` (`started_at`, `finished_at`,
`status`; never the error text, because `/healthz` is open).

```sh
psql "$LOCALIRS_DATABASE_URL" -c \
  "SELECT sweep, started_at, finished_at, status, exit_code, output_bytes, left(error, 200)
   FROM sweep_runs ORDER BY started_at DESC LIMIT 10"
```

### Sweep history retention

Every run that produces a document stores one `sweeps` row and one
`sweep_hosts` row per host, and every run stores a `sweep_runs` row: about
288 fast runs a day. LocalIRS deletes the old ones itself. Once at startup
and then every 24 hours it deletes:

- `sweeps` rows whose `received_at` is older than `LOCALIRS_SWEEP_RETENTION`,
  together with their `sweep_hosts` rows;
- `sweep_runs` rows whose `started_at` is older than it.

The newest `sweeps` row and the newest `sweep_runs` row of each sweep (`fast`,
`slow`) are always kept, however old. `/healthz` and the decision when a
sweep first runs after a restart read exactly those rows, so a sweep that
has not produced a document for longer than the retention still reports its
real last time instead of "never".

Nothing else is deleted. `findings`, `finding_events` and
`container_inventory` are not touched. They hold a run id as a plain value
with no foreign key, so a finding or event keeps reporting the id of the run
that wrote it after that run's `sweeps` and `sweep_runs` rows are gone; the
id then matches no row, as an old `dataset_id` never did.

The rows go in batches, oldest first (500 sweeps with their host rows, or
5,000 runs, per transaction), so the first prune of tables that have grown
for a long time holds no long lock. Each prune logs one line:

```
level=INFO msg="sweep history pruned" older_than=... retention=720h0m0s sweeps=288 sweep_hosts=5760 sweep_runs=290 duration=41ms
```

A prune that fails is logged at `ERROR` (`sweep history prune failed`), with
the counts of what it did delete, and is tried again 24 hours later or at
the next start. It runs beside the sweeps and never stops or delays them. A
prune is given 10 minutes; what it did not reach waits for the next one.
PostgreSQL's autovacuum reuses the freed space; the files on disk do not
shrink by themselves.

To keep everything, set `LOCALIRS_SWEEP_RETENTION=0` (or `off`) and restart.
Rows already deleted cannot be brought back except from a database backup.

### Run ids and `dataset_id`

Each run gets a UUID, its run id. The sweep, the findings it touches, their
events and the container inventory rows it writes carry it in a `run_id`
column. Rows written by earlier builds, when an external store collected the
sweeps, carry that store's id in `dataset_id` instead; migration 006 made
`dataset_id` nullable and leaves those rows as they were.

The API is unchanged in shape. `dataset_id` in `GET /api/v1/findings` and
`GET /api/v1/containers` is still a UUID string on every item: the run id for
a row a local run wrote last, the old dataset id for a row no local run has
touched. It identifies the sweep run that last supported the row; it can no
longer be used to fetch the raw document from anywhere, because LocalIRS
does not keep the raw document.

Two things did change in the HTTP surface: `POST /webhooks/paimon` is gone
(404), and `/healthz` no longer has `last_unchanged_run_at` on a sweep and
has gained `last_run`.

### Running as a systemd service

LocalIRS has no dependency on another unit beyond its database and the
network. A unit for it must not carry `Requires=paimon.service` or
`After=paimon.service`; the lines that matter are:

```ini
[Unit]
After=network-online.target docker.service
Wants=network-online.target

[Service]
# The account that owns the controller's SSH keys and /etc/localirs/slow.env.
User=ansible_admin
WorkingDirectory=/opt/localirs
ExecStart=/opt/localirs/localirs
# Leave room for a running sweep to be stopped: 15 s grace plus the listener.
TimeoutStopSec=45
Restart=on-failure
RestartSec=5
```

`ansible-playbook` (and `timeout`, `sh`, `ssh`) must be on the unit's `PATH`
for that user. A unit does not read the user's shell profile, so if Ansible
is installed somewhere like `~/.local/bin` or a virtualenv, add an
`Environment=PATH=...` line that includes it. A missing `ansible-playbook`
shows up as every run `failed` with `not found` in `sweep_runs.error`.

Keep the default `KillMode=control-group`. `After=docker.service` applies
only when the database runs in a container on the same host.

Merges to `master` deploy themselves. Jenkins `stack-deploy` (target
`ansiblebox` in `.deploy.json`) detaches the checkout at
`/opt/deploy/LocalIRS` on ansibleBox, as the `deploy` user, and runs
`scripts/deploy.sh`:

1. It builds `build/localirs` in a pinned `golang` container, so the host
   needs no Go toolchain.
2. It runs `sudo -n /usr/local/sbin/localirs-install`, a root-owned copy of
   `deploy/localirs-install.sh`. That copies the binary and all of
   `playbooks/` -- `inventory.yml` included -- into `/opt/localirs`, so a
   merge is what changes the audited fleet. A host-side `inventory.yml` that
   differs from the checkout's is printed as a diff and then replaced; keep
   a rollback copy (`inventory.yml.prev`) either way. The installer refuses a
   checkout that carries `playbooks/inventory.local.yml`, and never touches
   the host's own copy of that file: host-only overrides live there, and
   `run-sweep.sh` merges it over the deployed inventory as a second Ansible
   `-i` when it exists. See the header of `playbooks/inventory.yml`.
3. The installer restarts `localirs` and waits up to 60 s for `/healthz`. If
   that fails, it restores the previous binary and the previous
   `inventory.yml`, `alerts.yml` and `maintenance.yml`.

`deploy/localirs-install.sh` updates itself (homelab-0r92): when the
checkout's copy differs from `/usr/local/sbin/localirs-install`, the installer
checks it with `sh -n`, prints the diff, installs it as root over itself and
runs it in its place, so a change to the installer takes effect with the
deploy that carries it. A copy with a syntax error is refused and nothing is
deployed. Installers older than this change cannot update themselves; install
the first one by hand as root: `install -m 755 -o root -g root
deploy/localirs-install.sh /usr/local/sbin/localirs-install`. Sudo allows
the `deploy` user that exact path and nothing else
(`/etc/sudoers.d/deploy-localirs`).

The first time the installer that deploys `inventory.yml` is reinstalled,
move any connection details that only the host's `inventory.yml` holds
(for example `ansible_host` lines for hosts whose SSH known_hosts entry is
under another name) into `/opt/localirs/playbooks/inventory.local.yml`
first. The committed inventory carries no addresses, so without that file
the next deploy drops them, and those hosts start reporting
`host_unreachable`.

### Rolling back past migration 009

A build from before migration 009 still runs on the migrated schema. It reads
`notifier_watermarks`, which newer builds leave as it was, so it sends again
every critical finding that started after the upgrade and is still open.

### Rolling back to a build that collected through Paimon

Migration 006 is additive, and the previous binary runs against the migrated
schema: every row it writes has a `dataset_id`, which the new constraints
accept, and its migration runner ignores a migration it does not know.

Migration 007 drops `dataset_processing`, the table that binary used as its
catch-up checkpoint, because Paimon is being retired (operator, 2026-11-15).
The previous binary does not run without it. To roll back anyway, recreate
the table first by running the statements in
`internal/storage/migrations/003_dataset_processing.sql`; its rows were only
a checkpoint, so an empty table is enough.

One thing differs. For a finding or container that a local run wrote, the
previous binary reads the empty `dataset_id` as the all-zero UUID
(`00000000-0000-0000-0000-000000000000`) until its own next sweep rewrites
the row. To have it report the run id instead, run this once before starting
it:

```sql
UPDATE findings            SET dataset_id = run_id WHERE dataset_id IS NULL;
UPDATE container_inventory SET dataset_id = run_id WHERE dataset_id IS NULL;
```

The previous binary also needs its `LOCALIRS_PAIMON_*` settings, a running
Paimon with the two sources enabled, and its unit's dependency on
`paimon.service` back. `TestMigration006KeepsExistingRowsAndRollsBack`
exercises the upgrade and this rollback on existing data.

## The sweep contract

A sweep document is JSON, schema `localirs.sweep.v1`, produced entirely by
Ansible. LocalIRS parses the raw bytes itself (`internal/sweep.Parse`).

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
  carries the parse failure. The run is recorded in `sweep_runs` as
  `invalid`.

The committed fixture at `testdata/sweep-fast-fixture.json` is a realistic
example of this document, used by `tests/integration`. It predates the
playbooks actually running against real hardware and should be regenerated
from a real sweep's output once they have (see below).

## Fast findings

Every reachable, enabled host is evaluated for these checks:

- `disk_pressure` -- warning at 85% and critical at 92%, independently for
  block and inode usage.
- `container_state` -- non-zero exited containers, unhealthy health, and
  restart-count increases compared with the previous sweep. A stopped
  container labelled `sablier.enable=true` is expected (Sablier stops idle
  on-demand containers), so its exit code and stale health are not findings;
  a running one is checked as usual.
  A host with no Docker at all (no `docker` command and no `docker.service`
  unit) reports `{"applicable": false}`: covered, no containers, no blind
  spot. A host where Docker is installed but the daemon is not reachable is
  still `unavailable`.
- `systemd_failed` -- one warning per failed unit.
- `oom_kill` -- one finding per observed event: critical when the host ran out of memory, warning when a process hit its own cgroup (container or unit) memory limit. Events from a collector that does not report the scope are critical.

- `service_down` -- a critical finding for each important service in
  `alerts.yml` that is not running, and one warning per host naming the
  services that could not be looked at.

Unreachable hosts produce a critical `host_unreachable` finding. Missing,
unavailable, or malformed check data produces a warning blind-spot finding
and withholds coverage, so the next sweep cannot falsely resolve the old
issue. Findings retain the id of the sweep run that last supported them (the
`dataset_id` field) and extracted JSON evidence. The authenticated operator API is:

Set `LOCALIRS_READ_TOKEN` to a separate secret to let a client read without
granting the operator's acknowledgment or suppression permissions. The reader
token is accepted by the three list routes -- `GET /api/v1/findings`,
`GET /api/v1/containers`, `GET /api/v1/suppressions` -- and by the MCP
endpoint; leave it unset to disable read-only access. `/healthz` remains
unauthenticated.

```text
GET  /api/v1/findings?host=&check=&status=&severity=&limit=&cursor=
GET  /api/v1/containers               latest container list per host: image, Compose project, folder and service
POST /api/v1/findings/{id}/ack       {"note":"..."}
POST /api/v1/findings/{id}/suppress  {"until":"RFC3339","note":"..."}
GET  /api/v1/suppressions
POST /api/v1/suppressions
DELETE /api/v1/suppressions/{id}
POST /mcp                            JSON-RPC 2.0, read-only MCP tools (see below)
```

### The MCP endpoint

`POST /mcp` serves the Model Context Protocol's streamable HTTP transport for
readers -- Paperclip's Grand Poobah reads it through Waygate (namespace
`localirs`, via the `localirs-tunnel` on ancillabox) for its 7:00 AM Central
"Morning homelab scan" routine, read-only with the reader token. It is
stateless (no `Mcp-Session-Id`, every request self-contained) and offers
exactly four tools, all of which replay the routes above and return their JSON
byte for byte:

| Tool                | Wraps              | Arguments                     |
|---------------------|--------------------|-------------------------------|
| `list_findings`     | `GET /api/v1/findings` | optional `status`, `host`, `check`, `severity` filters |
| `list_containers`   | `GET /api/v1/containers` | none                     |
| `list_suppressions` | `GET /api/v1/suppressions` | none                    |
| `health`            | `GET /healthz`     | none                          |

There is no tool -- and no route reachable through one -- that acks,
suppresses, creates or deletes: the endpoint is read-only by construction. A
smoke test with curl:

```bash
curl -s -H "Authorization: Bearer $LOCALIRS_READ_TOKEN" \
  -d '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_findings","arguments":{"status":"new,ongoing"}}}' \
  http://localhost:8090/mcp
```

`status` accepts a comma-separated list (`status=new,ongoing` is every open
finding). Without `limit` the list is a bare JSON array, as before. With
`limit` (1 to 1000) the response is a page:

```json
{"items": [...], "total": 5121, "next_cursor": "opaque", "as_of": "RFC3339"}
```

`total` counts every finding matching the filters, not just this page. Pass
`next_cursor` back as `cursor` with the same filters and limit to get the next
page; it is `null` on the last page. The cursor holds the sort key (severity,
host, check, subject, finding ID) of the last item, so findings that resolve
or appear between requests do not shift a page boundary. Each item keeps its
`dataset_id` (the sweep run's id) as provenance.

Repeated resolve/reopen cycles trigger a 24-hour automatic suppression after
the fourth reopen. Manual suppression rules use simple `*` and `?` patterns
over host, check, and subject. The API preserves all critical findings;
collapsing a large critical set into a fleet event remains reporting work.

### Maintenance windows

The scheduled Ansible maintenance run (02:00) and the staggered reboot wave
that follows it (`run_reboot_playbook.sh`, cron `0 4 */2` on ansibleBox) make
hosts unreachable on purpose. `playbooks/maintenance.yml` declares those
windows so the expected noise does not page: during an open window a
`host_unreachable` finding for a matching host is recorded with the
suppressed disposition -- exactly like a manual suppression rule, with the
window's note on its events -- and the ntfy notifier skips it. Outside a
window the same finding pages critical as always, and a host still down when
a window closes pages again on the next sweep through the normal
suppression-expiry lifecycle. A window also covers the important services on
the host (`service_down`), since they stop with it. Every other check keeps
its normal severity, and the finding itself is always preserved for the audit.

Each window declares a host glob (the same `*`/`?` semantics as suppression
rules), the wall-clock time it opens in an IANA timezone, and when it
recurs: either `every_days` N from an `anchor` date, or a `days` day-of-month
rule (`odd`, `even`, or a list like `1,15` -- cron's day-of-month semantics,
so `odd` matches cron's `*/2` and restarts at 1 each month). `duration` (Go
duration, default `1h`) is how long it stays open. The file is read once at
startup (`LOCALIRS_MAINTENANCE_PATH`); editing it takes effect on the next
restart.

## Playbooks and the fleet inventory

`playbooks/fast_sweep.yml` has four roles that run on every host
(`disk_pressure`, `container_state`, `systemd_failed`, `oom_kill`) and one
(`service_units`) that runs where `alerts.yml` names a systemd unit. The four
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
registry, and every merge to master deploys it over ansibleBox's copy. The
offline `pi-one`, `pi-two`, `kasm`, and `proxbox` hosts, plus the out-of-scope
Proxmox hosts `proxlink`, `godmachine`, and `nexus`, are intentionally absent
from this production inventory (`devbox` was on that list until 2026-11-20,
when the live inventory began auditing it at VMID 250). They may still appear
in test fixtures that exercise unreachable or unknown-node behavior. Host-only
tweaks that must survive deploys go in `playbooks/inventory.local.yml` on the
host -- never committed, merged by `run-sweep.sh` as a second Ansible
inventory; because the registry reads only `inventory.yml`, a host added only
to the overlay shows up as sweep drift until it arrives through a pull
request.

`truenas` (TrueNAS CORE, FreeBSD 13, `localirs_platform: freebsd`) runs
FreeBSD equivalents of the host-local checks as the connecting user (`yalt`),
because the host grants no general passwordless sudo:

- `disk_pressure`: `df -k -i`, excluding pseudo and nullfs (jail) mounts.
- `container_state`: iocage jails from `iocage list`. A jail that is down is
  reported as cleanly exited, because iocage keeps no exit status.
- `systemd_failed`: enabled rc services (`sudo -n /usr/sbin/service -e`)
  whose `sudo -n /usr/sbin/service <name> status` fails, as `{"unit": name}`
  entries like the Linux check. Status needs root (unprivileged, cron, mountd
  and smartd read as stopped while running), so this relies on a narrow
  NOPASSWD sudo rule on TrueNAS for exactly those two commands (homelab-wnu).
  Scripts with no `status` directive (one-shot boot tasks) are skipped, as
  are the names in `localirs_freebsd_service_status_ignore` (default
  `newsyslog`). If `sudo -n` refuses either command the check is
  `unavailable` with reason `FreeBSD has no systemd; sudo rule for service
  status not granted (...)`.
- `oom_kill`: kill lines in the kernel message buffer (`dmesg -a`). The buffer
  has no timestamps, so `at` names the boot.
- `os_eol`: `/etc/os-release` joined to the `freebsd` endoflife.date product,
  with `appliance: truenas_core` read from the world-readable `/etc/version`
  (`midclt` refuses the unprivileged user). The lifecycle stays the FreeBSD
  base release's, because endoflife.date's `truenas` product lists only SCALE
  cycles.
- `security_updates` and `image_inventory`: not applicable, because TrueNAS
  updates come from its own update train and it runs no Docker.
- `reboot_required`: the installed and running kernel versions differ
  (`freebsd-version -k -r`).
- `zpool_health`: `zpool list` and the scrub line of `zpool status`, because
  OpenZFS 2.1 has no `zpool status -j`.

`playbooks/tests/freebsd_compat.yml` checks this parsing against FreeBSD
command fixtures. Other non-Linux platforms still publish explained
`unavailable` checks.

## Slow sweep operations contract

The slow sweep is a deployment-only collector path. It is authored from a dev
checkout, but the real playbook run, wrapper run and secret handling all
happen on `ansibleBox`, from the deployed repository at `/opt/localirs`. Do
not point the slow sweep command at a workstation checkout, and do not pass controller secrets through Ansible `-e` arguments, inventory,
or Git-tracked files.

`ansibleBox` must provide these controller-side tools where the account
LocalIRS runs as can execute them: `ansible-playbook`, POSIX `sh`, `curl`,
`/usr/bin/python3`, `skopeo`, and `trivy`. The remote hosts provide the
check-local tools as applicable: `apt` or `dnf` plus `needs-restarting` for
package/reboot checks, `docker` for image inventory on hosts expected to have
Docker workloads, and `zpool` only on hosts marked
`localirs_zpool_health: true`. The slow wrapper and controller helpers do not
run Docker or `zpool` on `ansibleBox`; they consume remote facts and then run
controller-local registry, Trivy, EOL, and Proxmox enrichment there.
Those are separate prerequisite sets: controller binaries live on
`ansibleBox`; target binaries and privileged collection paths live on the
inventory hosts themselves.

A guest with `localirs_vmid` is checked for a recent vzdump backup unless it
is marked `localirs_proxmox_backup: false`, which reports its
`proxmox_backup_stale` as not applicable. `truenas` (208) carries it because
it is the backup target and has no vzdump job by design.

A guest left out that way can name the backup that covers it instead, so the
gap is still watched. Give it `localirs_proxmox_backup_alternate` in the
inventory:

```yaml
truenas:
  localirs_vmid: 208
  localirs_proxmox_backup: false
  localirs_proxmox_backup_alternate:
    reason: nightly encrypted TrueNAS config export   # shown in the finding
    marker_host: ancillabox      # inventory host that keeps the marker
    marker_path: /var/backups/truenas-config/.last-success-truenas-config
    max_age_seconds: 93600       # default 93600 (26 hours)
```

The backup job must touch `marker_path` each time it succeeds. The slow sweep
stats the file on `marker_host` (with become, so a root-only directory is
fine; the host must be a Linux host in the sweep), and reports the guest's
`proxmox_backup_stale` with `source: alternate` and `last_success_at` set to
the file's mtime. The usual rule applies: older than `max_age_seconds` is a
warning, a missing file is critical (never succeeded), and an unreachable
marker host makes the check `unavailable`. A guest with
`localirs_proxmox_backup: false` and no alternate stays not applicable, which
suits a machine that is itself the backup copy, such as a powered-off backup
NAS.
A guest's backup is stale when its newest successful vzdump finished longer
ago than the largest gap in its job's schedule plus a grace. The grace
defaults to 26 hours (`93600` seconds): `last_success_at` is when that guest's
own backup finished, and the weekly all-guest job on `godmachine` runs about
18 hours, so a guest near the end of it shifts by hours whenever the next
run starts late or runs slower. A weekly job therefore allows 7 days 26
hours. Override it with `LOCALIRS_SLOW_PROXMOX_BACKUP_GRACE_SECONDS` in
`slow.env` (or the `localirs_proxmox_backup_grace_seconds` variable); the same
grace is added to every job's window, so a cluster with frequent backup jobs
may want it lower. A value that is not a positive integer fails the Proxmox
helper, and every guest's `proxmox_backup_stale` is then `unavailable`.

`ansibleBox` also needs the real inventory to be operational before the slow
path is trusted: every target in `playbooks/inventory.yml` must be reachable
from the controller over Ansible, each target needs a working remote Python
interpreter for Ansible modules, and `ansible_admin` must be able to use
noninteractive `become`/`sudo` on every host whose checks require privilege.
If a host is reachable but `sudo -n` fails, that does not turn the host into
`reachable: false`; it localizes the affected privileged checks as
`unavailable` while the host remains reachable, which is why missing sudo is a
degraded collection result rather than a transport failure.

`playbooks/bin/run-sweep.sh` accepts only `fast` or `slow`. It must emit the
final JSON payload on stdout and nothing else; Ansible progress and failure
text stay on stderr. The slow playbook writes its assembled payload to the
temporary `localirs_output` path with mode `0600`, and the wrapper exits
non-zero when no document was produced. The slow source timeout is 1,800
seconds. `image_stale` and `image_cve` clamp every single Skopeo or Trivy
operation to 300 seconds; one timed-out image becomes `unavailable` evidence
for that image and does not abort the rest of the sweep. image_cve reports
only critical and high CVEs that have a fixed version, skips kernel packages
(the container runs the host's kernel), and the rule writes one finding per
image (subject = digest) listing its CVEs. An image with more
than 2,000 such vulnerabilities keeps its 2,000 most severe, marked `capped` with
the full `total`, instead of making the host unavailable. A locally built
image (no repo digest) cannot be scanned from the registry; image_inventory
lists it in `local_only` with its size, and image_cve exports it from the
host (`ssh` with the inventory's connection settings, `sudo -n nice -n 19
ionice -c 3 docker save <image id>`, streamed to the controller, nothing
written on the host), turns the tar into a CycloneDX SBOM with Trivy, deletes
the tar, and caches the SBOM at
`/var/lib/localirs/local-image-cache/<host>/<image id>.cdx.json`. Every slow
sweep scans the cached SBOMs (`trivy sbom`) with the current DB, so an image
is exported again only when its ID changes; results use the image ID as the
`digest` and the same shape and 2,000 cap as registry images. New exports per
sweep are capped, smallest image first, never-tried before earlier failures
(`localirs_local_image_max_exports` 8, `_max_export_bytes` 8 GiB though the
first export of a run may exceed it, `_budget_seconds` 600,
`_export_timeout_seconds` 600 per step, `_min_free_bytes` 4 GiB left on the
controller; `localirs_local_image_scan: false` turns it off). An image not
exported yet is in `not_scanned` with a reason (`pending export`, or the
export or SBOM failure) without withholding coverage; a failed scan of a
cached SBOM is `unavailable`, like a registry image. Cache files unused for
14 days are pruned. `image_stale` compares every distinct digest running on a tag, so
an older container on the same tag is not hidden; the tag is reported once.

The protected controller file is `/etc/localirs/slow.env`. The wrapper rejects
the run unless the file exists, is readable by the account running the
sweep (the LocalIRS service account), is owned by that same account, and has no group or other
permission bits set. In practice that means an owner-only mode such as `0400`
or `0600`; tests pin `0600`. The required names are:

- `LOCALIRS_SLOW_EOL_CACHE`
- `LOCALIRS_SLOW_EOL_PRODUCTS`

These are the only required slow sweep settings. The following settings are
optional. Without Proxmox API access, VM backup and node storage metadata are
reported as unavailable while host-local Ansible checks still run. Registry
authentication is optional for publicly accessible images; scans requiring
private registry access may be unavailable without it.

- `LOCALIRS_SLOW_PROXMOX_API_URL`
- `LOCALIRS_SLOW_PROXMOX_TOKEN_ID`
- `LOCALIRS_SLOW_PROXMOX_TOKEN_SECRET`
- `LOCALIRS_SLOW_PROXMOX_CA_FILE`
- `LOCALIRS_SLOW_PROXMOX_BACKUP_GRACE_SECONDS`
- `LOCALIRS_SLOW_REGISTRY_AUTH_FILE`

If the registry uses a different trust root than Proxmox, the image helpers
also honor `LOCALIRS_SLOW_REGISTRY_CA_FILE`; otherwise they fall back to
`LOCALIRS_SLOW_PROXMOX_CA_FILE`. `LOCALIRS_SLOW_ENV_FILE` and
`LOCALIRS_UPDATE_EOL_CACHE_BIN` are test/developer overrides, not production
configuration.

The EOL inputs stay controller-local. `LOCALIRS_SLOW_EOL_PRODUCTS` points at
the non-secret product map in `playbooks/eol-products.yml`, and
`LOCALIRS_SLOW_EOL_CACHE` points at the controller-local JSON cache that
`playbooks/bin/update-eol-cache.sh` refreshes atomically before a slow run.
The helper fetches only configured `endoflife.date` products, validates the
downloaded JSON, and replaces the cache only after every configured product
passes validation. If refresh fails but the existing cache is still valid and
no more than 14 days old, the run continues with that cache. Missing, corrupt,
or older cache data makes `os_eol` unavailable for the affected hosts instead
of silently treating unknown lifecycle data as current.

Proxmox and registry TLS verification are mandatory. The Proxmox helper writes
the token header into a temporary mode-`0600` curl config file, passes the CA
file with `cacert`, enables `curl` fail-fast behavior, and removes the config
file afterward. No `--insecure` path is supported. The Proxmox token must stay
read-only and scoped only to the cluster data LocalIRS reads:
`/cluster/resources?type=vm`, `/cluster/backup`,
`/nodes/{node}/tasks?typefilter=vzdump` and each multi-guest vzdump task's
`/nodes/{node}/tasks/{upid}/log` (per-guest backup history; needs
`Sys.Audit` on `/nodes`), and `/cluster/resources?type=storage`. PVEAuditor
on `/` covers all of them. `/cluster/tasks` is not used: on PVE 9 it takes no
filter parameters (HTTP 400) and returns only recent tasks. The backup
storage content listing is not used either: it hides backup volumes from an
audit-only token. Do not grant write, allocate, power, or admin rights. The registry auth file named by
`LOCALIRS_SLOW_REGISTRY_AUTH_FILE` is also a secret: keep it outside the repo
and readable only by the same service account. The Trivy helper copies it into
a temporary `DOCKER_CONFIG` directory and removes that directory after the
scan.

The secret boundary is strict. Controller secrets and raw API error bodies do
not belong in `README.md`, Git, inventory, the sweep command settings,
command-line `-e` arguments, payload JSON, fixture payloads, or operator logs.
Credential-bearing Ansible tasks are marked `no_log: true`, the wrapper passes
only non-secret booleans and output paths through `-e`, and the committed slow
fixture remains sanitized rather than a copy of a real deployment payload.

Commands below are split by where they are safe to run.

Commands safe from a local checkout, without Ansible or remote access:

```sh
sh -n playbooks/bin/run-sweep.sh
sh -n playbooks/bin/update-eol-cache.sh
sh -n playbooks/tests/run-slow-shell-tests.sh
python3 playbooks/tests/check-slow-collectors-static.py
python3 - <<'PY'
from pathlib import Path
import yaml

for path in sorted(Path("playbooks").rglob("*.yml")):
    yaml.safe_load(path.read_text(encoding="utf-8"))
    print(path)
PY
git diff --check
```

Commands that must run on the protected `ansibleBox` deployment, from
`/opt/localirs` with the real `playbooks/` tree present:

```sh
cd /opt/localirs
export ANSIBLE_ROLES_PATH="$PWD/playbooks/roles"   # the tests/ playbooks include roles
ansible-playbook --syntax-check playbooks/fast_sweep.yml
ansible-playbook --syntax-check playbooks/slow_sweep.yml
ansible-playbook -i playbooks/tests/inventory-reachability.yml playbooks/tests/fast_sweep_reachability.yml
ansible-playbook -i playbooks/tests/inventory-become-failure.yml playbooks/tests/fast_sweep_become_failure.yml
ansible-playbook playbooks/tests/disk_pressure_compat.yml
ansible-playbook playbooks/tests/systemd_failed_compat.yml
ansible-playbook playbooks/tests/freebsd_compat.yml
ansible-playbook playbooks/tests/container_state_compat.yml
ansible-playbook -i playbooks/tests/inventory-stuck-host.yml playbooks/tests/fast_sweep_stuck_host.yml
ansible-playbook -i playbooks/tests/inventory-slow-compat.yml playbooks/tests/slow_sweep_compat.yml
playbooks/tests/run-slow-shell-tests.sh
playbooks/tests/run-image-controller-fake-tool-tests.sh
playbooks/tests/run-proxmox-controller-fake-api-tests.sh
```

Commands that need both Ansible and Go, so they run from a development
checkout that has both (`ansibleBox` has no `go`). The script runs the slow
assembly playbook against fakes, then validates its output with
`GOWORK=off go run ./cmd/slow-compat-validate`:

```sh
export ANSIBLE_ROLES_PATH="$PWD/playbooks/roles"
playbooks/tests/run-slow-assembly-compat.sh
```

Real wrapper runs and payload capture also belong on `ansibleBox`, because the
real slow path depends on Ansible, the deployed inventory, and
`/etc/localirs/slow.env`. Run them as `ansible_admin` (the owner of
`slow.env`); the slow sweep can take up to 29 minutes. Nothing here needs Go:

```sh
cd /opt/localirs
umask 077
capture_dir="$(mktemp -d /tmp/localirs-capture.XXXXXX)"
trap 'rm -rf "$capture_dir"' EXIT
playbooks/bin/run-sweep.sh fast >"$capture_dir/localirs-fast.json" 2>"$capture_dir/localirs-fast.stderr"
playbooks/bin/run-sweep.sh slow >"$capture_dir/localirs-slow.json" 2>"$capture_dir/localirs-slow.stderr"
```

Do not run `cmd/slow-compat-validate` on a real capture. It checks the fake
payload from `run-slow-assembly-compat.sh` above, which deliberately contains
`proxmox_storage` unavailable evidence, and it fails any payload without that
evidence ("compat payload missing proxmox storage unavailable evidence"). A
healthy real slow payload has none, so it fails (checked on a real capture on
2026-10-06). Review a real capture by hand, and use the `/healthz` gate below
to confirm LocalIRS ingested it.

If an operator wants an explicit parser smoke check, use the repository unit
test for the parser from a development checkout with Go (`ansibleBox` has no
`go`). It parses the repository's test payloads, not a capture:

```sh
go test ./internal/sweep -run TestParse -count=1
```

After a real capture, scan the payload artifacts and stderr captures for known
secret-bearing values on `ansibleBox`. Do not put real secrets on the shell
command line or in shell history: argv is visible to process inspection, and
interactive shells often retain command text. Instead, create a protected
pattern file under `umask 077`, fill it interactively or copy it from an
already protected source, and pass that file to `rg -F -f`:

```sh
cd /opt/localirs
umask 077
capture_dir="$(mktemp -d /tmp/localirs-capture.XXXXXX)"
trap 'rm -rf "$capture_dir"' EXIT
playbooks/bin/run-sweep.sh slow >"$capture_dir/localirs-slow.json" 2>"$capture_dir/localirs-slow.stderr"
pattern_file="$capture_dir/secret-patterns.txt"
: >"$pattern_file"
chmod 600 "$pattern_file"
$EDITOR "$pattern_file"
rg -n -F -f "$pattern_file" \
  "$capture_dir/localirs-slow.json" \
  "$capture_dir/localirs-slow.stderr"
```

If the patterns already live in a protected file outside the repo, copy or
install that file into `"$pattern_file"` without echoing the secret values onto
the command line first.

Before turning the slow sweep on for real, confirm these deployment
prerequisites on the host LocalIRS runs on:

- The account LocalIRS runs as can execute
  `/opt/localirs/playbooks/bin/run-sweep.sh fast` and
  `/opt/localirs/playbooks/bin/run-sweep.sh slow` from the deployed path, and
  owns `/etc/localirs/slow.env`.
- Offline or intentionally out-of-scope hosts remain absent from
  `playbooks/inventory.yml` until they are explicitly brought into the sweep
  scope.

After the fast and slow sweeps have each run, `/healthz` should report both
with `stale: false`, `last_run.status: "ok"` and `status: "ok"`. That proves
LocalIRS stored a fresh sweep for both cadences; it does not prove the remote checks all succeeded
or that the payloads contain no `unavailable` evidence. Treat this as a
freshness gate only, and separately review the captured payloads or
persisted check results before calling the deployment healthy:

```sh
curl -fsS http://127.0.0.1:8090/healthz | python3 -c '
import json
import sys

body = json.load(sys.stdin)
assert body["status"] == "ok", body
by_sweep = {item["sweep"]: item for item in body["sweeps"]}
assert "fast" in by_sweep and not by_sweep["fast"]["stale"], body
assert "slow" in by_sweep and not by_sweep["slow"]["stale"], body
print(json.dumps(body, indent=2, sort_keys=True))
'
```

## Verify

CI (`.gitea/workflows/ci.yml`) runs these five commands on every pull
request, the fourth against a PostgreSQL 17 service container:

```sh
gofmt -l .                                # must print nothing
go vet ./...
go test ./...
LOCALIRS_TEST_DATABASE_URL=... go test -tags=integration ./...
sh playbooks/tests/run-slow-shell-tests.sh
```

Run the same commands locally before opening a pull request. The shell tests
need no Ansible, network or root (they put a fake `ansible-playbook` and
`curl` on `PATH`), only `/usr/bin/python3` and GNU coreutils. In a container
whose PID 1 does not reap orphaned processes they fail with "a timed-out
sweep left its playbook's children running", and so do four process-kill
tests in `internal/collect`; CI runs the test steps under
`.gitea/reap.py` for that reason. CI does not run the Ansible playbook tests listed
earlier in this README.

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

`tests/integration` assembles the service the way `cmd/localirs` does, with
sweep commands that print the committed fixtures, against a freshly migrated,
per-test Postgres schema. It proves: a scheduled run stores the sweep, its
findings and the container inventory under the run's id, and the API reports
that id as `dataset_id`; a second run is a new sweep; a document that fails
to parse is still recorded, with a non-empty `error`; a command that fails
stores no sweep and leaves a `failed` row in `sweep_runs`; the scheduler's
own loops run both sweeps once on a fresh database and stop when asked; and
`/healthz` reports `fast` and `slow` independently. Those `/healthz`
assertions prove freshness only; they are not evidence that the latest remote
checks succeeded or that the latest sweep contained no `unavailable` blind
spots, so payload/check-result review remains a separate step.

The scheduler's behaviour (no overlap, first run after a start, timeout,
output limit, failures, shutdown) is covered by `internal/collect`'s tests,
which need no database.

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

Stop the local database while keeping its named volume:

```sh
docker compose down
```
