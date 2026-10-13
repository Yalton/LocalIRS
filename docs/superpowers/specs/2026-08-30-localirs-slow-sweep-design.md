# LocalIRS Phase 1c — Slow Sweep Design

**Date:** 2026-08-30
**Status:** Approved in chat; implementation follows separate plans.
**Parent spec:** `docs/superpowers/specs/2026-08-29-localirs-fleet-audit-design.md`

## Goal

Add the daily slow sweep without weakening the already-running fast path. The
slow sweep collects the eight expensive or infrequently changing checks, stores
them in the same versioned Paimon dataset contract, evaluates them into the
existing finding lifecycle, and keeps both Paimon sources recoverable after a
LocalIRS outage.

Phase 1c ends at durable slow findings and truthful health. Reports,
notifications, Kuma-triggered incidents, remediation, and host-schema
enrichment remain later work.

## Chosen approach

The slow sweep follows the existing collection spine:

```text
Paimon daily shell source
  -> run-sweep.sh slow
  -> slow_sweep.yml on ansibleBox
     -> remote host checks
     -> controller-local EOL, registry, Trivy, and Proxmox enrichment
  -> one localirs.sweep.v1 dataset
  -> Paimon webhook or startup catch-up
  -> LocalIRS parse, host resolution, slow evaluator
  -> atomic sweep, finding, event, rule-state, and checkpoint writes
```

There are two Paimon shell sources, one for each sweep. The fast source remains
five-minute and continues to invoke `run-sweep.sh fast`; the slow source is
daily and invokes `run-sweep.sh slow`. Each source receives its own labels,
subscription, source checkpoint, and recovery stream. The two streams do not
need a global order because their findings and rule state are keyed by check
and host, not by a cross-sweep sequence.

The slow source timeout is 1,800 seconds, leaving substantial room for the
controller-side scans while remaining strictly below the 86,400-second daily
interval. Each individual Trivy/Skopeo image operation is bounded to 300
seconds. A timeout becomes an unavailable image result; it does not stop the
other images or hosts from being collected.

Ansible remains the only fleet access path. The slow playbook uses the same
non-privileged connection probe, unreachable-host tolerance, privileged rescue,
and localhost assembly pattern as `fast_sweep.yml`. Controller-only work runs
on ansibleBox, where Paimon's shell connector already executes the wrapper.

## Slow payload contract

The top-level contract is unchanged: `schema` is `localirs.sweep.v1`, `sweep`
is `slow`, there is one entry for every targeted inventory host, and a host
that cannot be reached is represented as `reachable: false` with an empty
`checks` map. No generated collection timestamp is added to the payload.
Event timestamps such as a backup's last-success time remain data about the
thing being audited and are allowed.

Every reachable host emits all eight slow check names. A check that does not
apply to a host reports `status: ok` with `applicable: false`; it is not
omitted and does not become a blind spot. A check that should apply but cannot
run reports `status: unavailable` with a non-empty reason. A partially
available image check reports its available image results plus an
`unavailable` list; the evaluator withholds coverage for that check until the
next complete image inventory is available.

The normalized data shapes are:

```json
{
  "os_eol": {
    "status": "ok",
    "data": {
      "applicable": true,
      "os_id": "debian",
      "version_id": "12",
      "eol": "2028-06-10"
    }
  },
  "security_updates": {
    "status": "ok",
    "data": {
      "applicable": true,
      "updates": [
        {"name": "openssl", "severity": "high", "source": "debian-security"}
      ]
    }
  },
  "reboot_required": {
    "status": "ok",
    "data": {"applicable": true, "required": false, "reasons": []}
  },
  "image_stale": {
    "status": "ok",
    "data": {
      "applicable": true,
      "images": [
        {
          "reference": "ghcr.io/example/app:latest",
          "local_digest": "sha256:aaa",
          "remote_digest": "sha256:bbb",
          "stale": true
        }
      ],
      "unavailable": []
    }
  },
  "image_cve": {
    "status": "ok",
    "data": {
      "applicable": true,
      "images": [
        {
          "reference": "ghcr.io/example/app:latest",
          "digest": "sha256:aaa",
          "vulnerabilities": [
            {
              "id": "CVE-2099-0001",
              "package": "openssl",
              "severity": "critical",
              "fixed_version": "3.0.99"
            }
          ]
        }
      ],
      "unavailable": []
    }
  },
  "proxmox_backup_stale": {
    "status": "ok",
    "data": {
      "applicable": true,
      "vmid": 202,
      "node": "godmachine",
      "last_success_at": "2026-08-29T02:00:00Z",
      "expected_within_seconds": 93600
    }
  },
  "proxmox_storage": {
    "status": "ok",
    "data": {
      "applicable": true,
      "datastores": [
        {"node": "godmachine", "storage": "local-lvm", "pct": 41}
      ]
    }
  },
  "zpool_health": {
    "status": "ok",
    "data": {
      "applicable": true,
      "pools": [
        {"pool": "tank", "health": "ONLINE", "scrub_errors": 0}
      ]
    }
  }
}
```

The example is illustrative; the collector must not emit the fixed sample
values or a collection timestamp. Fields not needed by the rules are retained
only when they make operator evidence more useful and remain bounded.

## Check semantics

The evaluator consumes `finding.Input.Sweep` and dispatches exactly one rule
pack. An empty sweep value continues to mean fast for old unit-test callers;
production ingestion always supplies the parsed payload's sweep name.

### `os_eol`

The remote role reads `/etc/os-release`; the controller joins its `ID` and
`VERSION_ID` to the cached endoflife.date product/cycle data and emits the
normalized `eol` date. A known OS with an EOL date on or before the Paimon
collection time produces one critical finding with subject
`<os_id>:<version_id>`. A date within the following 90 days produces one
warning finding with the same subject. Unknown products, cycles, or missing
dates produce an unavailable observation and no coverage.

### `security_updates`

The remote role supports Debian-family apt security origins and RPM-family
`dnf updateinfo list --security`. It normalizes advisory/package name,
severity (`critical`, `high`, `medium`, `low`, or `unknown`), and source. One
finding is emitted per non-empty severity bucket, with the bucket name as the
subject and a count plus the first 100 package/advisory entries, with an
explicit `truncated` flag when more exist. `critical` is a
critical finding; every other non-empty bucket is a warning. An unsupported
package manager or failed security query is unavailable.

### `reboot_required`

Debian-family systems use `/var/run/reboot-required`; RPM-family systems use
`needs-restarting -r`. A required reboot produces a warning with subject
`reboot`. A successful negative result produces coverage with no finding.

### `image_stale`

The host role obtains each Docker image's repository reference and immutable
local digest. The controller compares the digest for the host's OS/architecture
against the current registry tag through Skopeo. The finding subject is the
image reference, and a changed digest produces a warning. The rule compares
immutable digests, never tag strings or image creation times. An image that
cannot be inspected is listed in `unavailable`; available stale images still
produce findings, but any unavailable image withholds coverage for the whole
host/check.

Hosts without a usable Docker daemon emit `applicable: false` only when the
absence is established as “no Docker workload.” A daemon or permission failure
when Docker is expected emits unavailable so a broken socket cannot look like
an empty image set.

### `image_cve`

The controller runs Trivy against each unique immutable `repo@digest` it can
pull, then attaches normalized results to every host using that digest. A
critical Trivy severity produces a critical finding; high, medium, low, and
unknown severities produce warnings. The subject is
`<digest>:<vulnerability-id>:<package>`; duplicate entries with the same
subject are emitted once. Private or unpullable images are listed in
`unavailable`, available vulnerabilities remain visible, and coverage is
withheld while any expected image is unavailable.

(Changed 2026-10-13.) Only CVEs the operator can act on are reported: the
collector keeps critical and high severities that have a fixed version, and
drops kernel packages (`linux-libc-dev`, `linux-headers-*`, `linux-image-*`,
`linux-modules-*`, `linux-kbuild-*`, `kernel-headers`, `kernel-devel`), since a
container runs on its host's kernel. The rule emits one finding per image:
subject `<digest>`, critical if any listed CVE is critical, evidence
`reference`, `digest`, `critical`, `high`, `vulnerabilities` (id, package,
severity, fixed_version) and, when capped, `capped` and `total`. An image with
nothing reported has no finding. Older per-CVE findings resolve on the next
covered sweep; an unavailable image keeps open both its per-image finding and
any per-CVE ones whose subject starts with its digest.

Trivy scans are bounded per image and deduplicated by digest. The slow source
has a generous timeout, but a single scan timeout becomes an unavailable image
rather than aborting the entire fleet sweep.

To keep a pathological image from producing an unbounded dataset, an image
with more than 2,000 normalized vulnerabilities keeps only its 2,000 most
severe, marked `capped` with the full `total`; the findings carry both, and
the host keeps coverage. (Changed 2026-10-05: it used to be marked
unavailable, which blanked coverage for the whole host.)

Locally built images (no repo digest, `local_only` in the inventory) are
exported from their host with `docker save` over SSH, converted to a CycloneDX
SBOM on the controller, and the SBOM is cached by host and image ID; every
slow sweep scans the cached SBOMs, so the vulnerability DB stays current
without re-exporting. Their results use the image ID as the digest. New
exports are capped per sweep; an image not exported yet is `not_scanned`
(coverage kept), a failed scan of a cached SBOM is `unavailable`. (Added
2026-10-06, homelab-0yk.)

### `proxmox_backup_stale`

The controller queries one configured Proxmox cluster API endpoint and maps
inventory guest VMIDs to the latest successful backup and the configured
backup job schedule. A guest without a successful backup is critical; a guest
whose latest success is outside its expected window is a warning. The subject
is `vmid:<id>`. A guest without an inventory VMID, a missing expected schedule,
or an incomplete API response is unavailable rather than evaluated with an
arbitrary default.

Phase 1c assumes the four Proxmox nodes belong to the configured cluster. A
future multi-cluster deployment can add another source/configuration path; it
does not silently guess one cluster from a hostname.

### `proxmox_storage`

The controller normalizes each API datastore visible on each inventory Proxmox
node to `node`, `storage`, and block-use percentage. The data is attached to
the matching node host. It uses the same thresholds as disk pressure: warning
at 85% and critical at 92%, with subject `<storage>`. Invalid or missing
percentages are unavailable.

### `zpool_health`

The TrueNAS host role runs `zpool status -j` only for hosts explicitly marked
with the non-secret inventory variable `localirs_zpool_health: true`. Other
hosts emit `applicable: false`. A pool whose health is not `ONLINE` produces a
critical finding with subject `<pool>`; non-zero scrub errors produce a warning
with subject `<pool>:scrub`. Malformed or failed output is unavailable.

## Credentials, cache, and failure boundaries

Secrets are not added to LocalIRS configuration, Ansible inventory, Paimon
source configuration, command-line `-e` values, payloads, or error strings.
The slow wrapper reads a protected, deployment-only controller file at
`/etc/localirs/slow.env`. It contains the Proxmox API URL, read-only token
identity/secret, CA path, registry auth-file path, and cache paths. The file is
owned and readable only by the Paimon/collector service account. Tests use a
temporary equivalent file. Any Ansible task receiving a credential is marked
`no_log: true`, and Proxmox requests verify TLS; `--insecure` is not supported.

The endoflife.date cache is controller-local and refreshed atomically. A
failed refresh preserves the last valid cache while it is no more than 14 days
old. Missing, corrupt, or older data makes `os_eol` unavailable for affected
hosts. The sweep therefore remains useful when the external EOL service is
temporarily down without silently treating unknown OS releases as current.

The registry and EOL product mapping are non-secret version-controlled files.
Inventory host variables carry only applicability and VMID metadata; the host
registry remains seeded from inventory names and kinds and does not gain a
VMID/node schema in this phase.

Every collector failure is localized to its check or image. An unreachable
host has no check facts. A connected host with missing sudo or a failed tool
has an unavailable check and a reason. The final assembly always emits the
host and never turns a failed check into a missing host.

## Multi-source bootstrap and recovery

`bootstrap.Ensure` becomes a small table-driven registration of the fast and
slow source specifications. Each source has:

- labels `{localirs: sweep, role: audit, sweep: <fast|slow>}`;
- a distinct human-readable name;
- the corresponding `run-sweep.sh` argument;
- its interval from `app.SweepIntervals()`; and
- a timeout strictly below its interval.

Each source gets a source-filtered `dataset.discovered` subscription to the
same webhook URL. The bootstrap result returns source and subscription IDs by
sweep name. Existing fast-only test callers are updated to the map-shaped
result rather than preserving a second one-source path.

The synchronizer stores source IDs by sweep, runs startup catch-up once per
source, and maintains one durable `(source_id, received_at, dataset_id)`
checkpoint per source. It processes each source in collection order and
serializes webhook deliveries with catch-up. A webhook body contains only a
dataset ID, so delivery searches the configured source listings until it finds
the target, then uses the existing ordered target path. A target from no
configured source is rejected and leaves no marker.

`sweep.Service` continues to take source identity from Paimon metadata, with
the synchronizer's source and list timestamp as the recovery fallback. The
existing dataset marker, finding batch, and sweep rows remain one transaction;
no migration is needed for slow findings.

## Verification and rollout

The implementation is split into three plans so each boundary is testable:

1. Multi-source bootstrap/recovery and sweep-dispatched evaluation.
2. Slow payload contracts and pure Go rules.
3. Ansible collectors, controller integrations, source activation, and docs.

Before activating the slow Paimon source, the repository must pass unit,
integration, build, vet, formatting, and diff checks. The ansibleBox gate must
pass syntax checks for both playbooks, focused mocked regressions, a captured
slow payload parsed by LocalIRS, and a measured run below the configured
Paimon timeout. The real deployment must use read-only Proxmox credentials,
replace placeholder standalone hostnames, and confirm that both `/healthz`
entries become fresh after their respective datasets land.
