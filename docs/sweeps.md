# Sweeps and checks

## How a sweep runs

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
  every `LOCALIRS_PAIMON_*` name (left over in old environment files), which
  the sweep has no use for, and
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

## The sweep document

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

`testdata/sweep-fast-fixture.json` and `testdata/sweep-slow-fixture.json` are
small examples, which `tests/integration` uses.

## Checks of the fast sweep (every 5 minutes)

- `disk_pressure` -- warning at 85% and critical at 92%, independently for
  block and inode usage.
- `container_state` -- containers that stopped with an error, running
  containers that fail their own health check, and restart-count increases
  compared with the previous sweep. A container that `stopped_on_purpose` in
  `alerts.yml` names is not a finding while it is stopped. A stopped
  container labelled `sablier.enable=true` is expected (Sablier stops idle
  on-demand containers); a running one is checked as usual.
  A host with no Docker at all (no `docker` command and no `docker.service`
  unit) reports `{"applicable": false}`: covered, no containers, no blind
  spot. A host where Docker is installed but the daemon is not reachable is
  still `unavailable`.
- `systemd_failed` -- one warning per failed unit.
- `oom_kill` -- one finding for all kills of one program on one host in the
  last 24 hours, with the count and the first and last time. It is critical
  when the host ran out of memory (subject `java`) and a warning when a
  container or unit reached its own limit (subject `java:cgroup`). Kills from
  a collector that does not report which of the two it was are critical.
- `service_down` -- a critical finding for each important service in
  `alerts.yml` that is not running, and one warning per host naming the
  services that could not be looked at.

Unreachable hosts produce a critical `host_unreachable` finding. Missing,
unavailable, or malformed check data produces a warning finding with the
subject `__unavailable__`, and never resolves an older finding: not knowing is
not the same as being in order.

## Checks of the slow sweep (once a day)

- `os_eol` -- the operating system is past its end of support (critical) or
  within 90 days of it (warning).
- `security_updates` -- security updates are waiting.
- `reboot_required` -- the host needs a restart to finish an update.
- `zpool_health` -- on hosts marked `localirs_zpool_health: true`; see below.
- `image_cve`, `image_stale` -- known vulnerabilities in the images that run,
  and images for which the registry has a newer build. They have a report of
  their own; see [api.md](api.md).

LocalIRS does not check Proxmox backups or Proxmox storage. A separate checker
does (in this homelab `vzdump-freshness` in the homelab-stacks repository). A
backup job that runs in a container should have a Docker health check that
fails when its last good run is too old: `container_state` then reports it.

`zpool_health` reports a pool that is not `ONLINE` (critical), a scrub that
found errors (warning), and a pool that is 85 % full (warning) or 92 % full
(critical), the same limits as `disk_pressure`.

### Container images

`image_stale` and `image_cve` clamp every single Skopeo or Trivy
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

## FreeBSD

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
- `zpool_health`: the same collector as on Linux, `zpool list` and the scrub
  line of `zpool status`. Neither needs root.

`playbooks/tests/freebsd_compat.yml` checks this parsing against FreeBSD
command fixtures. Other non-Linux platforms still publish explained
`unavailable` checks.

## Sweep history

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
id then matches no row.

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

## Run ids

Each run has a UUID. The API gives it as `dataset_id` on every finding and
container: the run that last supported the row. LocalIRS does not keep the raw
document. Rows from before 2026-11-15 may carry an older id; see
[history.md](history.md).
