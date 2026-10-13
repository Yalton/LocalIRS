# LocalIRS

LocalIRS is a local-first Go service that audits a homelab fleet: Ansible
sweeps the hosts, Paimon stores and delivers what they report, and LocalIRS
turns those deliveries into a per-host record of what the fleet looked like
at each sweep. It shares its database instance with Paimon but keeps its own
schema, and it depends on Paimon for storage and delivery the same way any
other Paimon subscriber would -- there is no private channel between them.

## What phase 1c is, and what it is not

This phase ships the collection spine plus the first finding-producing rule
pack: an Ansible playbook produces a sweep document, Paimon stores it and
delivers a webhook, and LocalIRS parses it, resolves its hosts against the
registry, evaluates the four fast checks, and persists the sweep, findings,
events, and rule state atomically. Startup registers two source-labeled shell
collectors (`fast` and `slow`), catches up both before the HTTP listener
starts, and `GET /healthz` reports each sweep's freshness independently. It
does not prove that the latest remote checks succeeded or that the latest
payload contained no `unavailable` blind spots.

Findings have stable identities based on host UUID, check, and subject. They
move through `new`, `ongoing`, `resolved`, `acked`, and `suppressed` states;
missing or unavailable data never resolves an existing issue. Startup lists
Paimon's retained datasets for both registered sweep sources and catches up
anything newer than the durable checkpoint before the HTTP listener starts,
so a LocalIRS restart does not silently lose either cadence's sweeps.

LocalIRS does not send notifications directly. Its findings API exposes a
stable `episode_started_at` for each finding, including a reopened one, and
updates severity when an ongoing disk finding crosses a threshold. Ancilla
can read the `disk_pressure` lifecycle through its existing read-only token
and deliver warning, critical and resolution notices to the Matrix Alerts
room. Volume capping, generated reports and Kuma triggers remain separate.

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
`LOCALIRS_INVENTORY_PATH`, registers LocalIRS's Paimon sources and
subscriptions (`bootstrap.Ensure`), and catches up retained datasets for both
sweeps before it starts listening. All four steps are fatal on failure and
none are optional: a service that started having failed to register or
recover its collection would sit there looking healthy while receiving
nothing, forever.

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
  and a second is not. Paimon stores no dataset when a scheduled run's
  payload equals the last stored one (its source's `last_status` is then
  `unchanged`). When a sweep's last dataset is past that deadline, `/healthz`
  asks Paimon (`GET /api/v1/sources/{id}`) for the source's last run; an
  `unchanged` run after the last dataset counts as fresh from that run's
  time, and the sweep's entry shows it as `last_unchanged_run_at`. A failed
  run, an `ok` run LocalIRS has not ingested, or a Paimon error leaves the
  sweep stale.

## Paimon bootstrap

On every start, `bootstrap.Ensure` makes Paimon's configuration match what
LocalIRS needs: two `shell` sources running
`/opt/localirs/playbooks/bin/run-sweep.sh <sweep>`, one for `fast` on a
300-second interval with a 240-second timeout and one for `slow` on a
24-hour interval with an 1800-second timeout. They are labeled
`localirs=sweep, role=audit, sweep=<sweep>`, and each gets a
`dataset.discovered` subscription pointed at `LOCALIRS_PAIMON_WEBHOOK_URL`
and filtered to that source. Matching is by source labels and by
URL-plus-event-plus-source rather than by a remembered id -- LocalIRS's own
database can be rebuilt from scratch while Paimon keeps its rows, and an id
remembered locally would be wrong exactly then -- so a second start finds
what the first one created and registers nothing new.
`/opt/localirs/playbooks/bin/run-sweep.sh` is a fixed path: this
repository's `playbooks/` directory, `run-sweep.sh` included, is expected to
be deployed there on the Paimon host (`ansibleBox` in this fleet) so the
shell connector can find it.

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
  restart-count increases compared with the previous sweep. A stopped
  container labelled `sablier.enable=true` is expected (Sablier stops idle
  on-demand containers), so its exit code and stale health are not findings;
  a running one is checked as usual.
  A host with no Docker at all (no `docker` command and no `docker.service`
  unit) reports `{"applicable": false}`: covered, no containers, no blind
  spot. A host where Docker is installed but the daemon is not reachable is
  still `unavailable`.
- `systemd_failed` -- one warning per failed unit.
- `oom_kill` -- one critical per observed event.

Unreachable hosts produce a critical `host_unreachable` finding. Missing,
unavailable, or malformed check data produces a warning blind-spot finding
and withholds coverage, so the next sweep cannot falsely resolve the old
issue. Findings retain the exact Paimon `dataset_id` and extracted JSON
evidence. The authenticated operator API is:

Set `LOCALIRS_READ_TOKEN` to a separate secret to let a client list findings
without granting the operator's acknowledgment or suppression permissions.
The reader token is accepted only by `GET /api/v1/findings` and `GET /api/v1/containers`; leave it unset
to disable read-only access. `/healthz` remains unauthenticated.

```text
GET  /api/v1/findings?host=&check=&status=&severity=&limit=&cursor=
GET  /api/v1/containers               latest container list per host: image, Compose project, folder and service
POST /api/v1/findings/{id}/ack       {"note":"..."}
POST /api/v1/findings/{id}/suppress  {"until":"RFC3339","note":"..."}
GET  /api/v1/suppressions
POST /api/v1/suppressions
DELETE /api/v1/suppressions/{id}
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
Paimon `dataset_id` as provenance.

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
registry. The offline `pi-one`, `pi-two`, `devbox`, `kasm`, and `proxbox`
hosts, plus the out-of-scope Proxmox hosts `proxlink`, `godmachine`, and
`nexus`, are intentionally absent from this production inventory. They may
still appear in test fixtures that exercise unreachable or unknown-node
behavior.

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
checkout, but the real playbook run, wrapper run, secret handling, and Paimon
source activation all happen on `ansibleBox`, from the deployed repository at
`/opt/localirs`. Do not point Paimon's shell source at a workstation checkout,
and do not pass controller secrets through Ansible `-e` arguments, inventory,
or Git-tracked files.

`ansibleBox` must provide these controller-side tools where Paimon's service
account can execute them: `ansible-playbook`, POSIX `sh`, `curl`,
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
the run unless the file exists, is readable by the current Paimon/collector
service account, is owned by that same account, and has no group or other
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
not belong in `README.md`, Git, inventory, Paimon source configuration,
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

Before activating the slow source for real, confirm these deployment
prerequisites on the actual Paimon/LocalIRS hosts:

- `PAIMON_ENABLE_EXEC_CONNECTORS=true` is set in Paimon's environment before
  LocalIRS runs `bootstrap.Ensure`.
- Paimon can execute `/opt/localirs/playbooks/bin/run-sweep.sh fast` and
  `/opt/localirs/playbooks/bin/run-sweep.sh slow` from the deployed path.
- Offline or intentionally out-of-scope hosts remain absent from
  `playbooks/inventory.yml` until they are explicitly brought into the sweep
  scope.
- If `LOCALIRS_PAIMON_WEBHOOK_SECRET` is configured, Paimon's environment also
  contains the variable named by `LOCALIRS_PAIMON_WEBHOOK_SECRET_ENV` with the
  same value.

After the fast and slow datasets land, `/healthz` should report both sweeps
with `stale: false` and `status: "ok"`. That proves LocalIRS received fresh
datasets for both cadences; it does not prove the remote checks all succeeded
or that the payloads contain no `unavailable` evidence. Treat this as a
delivery/freshness gate only, and separately review the captured payloads or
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
proves: bootstrap registers both sources and both source-filtered
subscriptions on the first run and nothing on the second; startup catch-up
evaluates retained datasets for both sources before any later webhook
redelivery is handled; the listener-order proof itself lives in the
`internal/app` startup seam (`PrepareStartupCatchUp`), whose tests assert
catch-up completes before `startListener` runs; the
later webhook redelivery is idempotent; a delivery that fails to parse is
still recorded, with a non-empty `error`, answering `204` rather than `500`;
and `/healthz` reports `fast` and `slow` independently, with both fresh
right after their catch-up datasets land. Those `/healthz` assertions prove
delivery freshness only; they are not evidence that the latest remote checks
succeeded or that the latest sweep contained no `unavailable` blind spots, so
payload/check-result review remains a separate step.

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
the resulting state, point `LOCALIRS_INGEST_TIMING_PAYLOAD` at a downloaded
dataset:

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
