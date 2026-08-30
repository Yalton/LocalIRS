# LocalIRS — Fleet Audit, Phase 1

**Date:** 2026-08-29
**Status:** Approved design, ready for implementation planning

## Purpose

LocalIRS audits a homelab fleet the way a junior SRE would: it collects facts
on a schedule, applies deterministic rules to produce findings, tracks those
findings over time, and writes a report a human reads once a day. It diagnoses;
it never remediates.

The problem it solves is fragmentation. Tools exist for metrics, for container
health, for vulnerability scanning, but each answers one question about one
layer, and none of them says "here is what is wrong with your lab this
morning." LocalIRS is the layer that correlates and reports.

Phase 1 delivers the audit. The service dependency map — the other half of the
original idea — is phase 2, and phase 1 is structured so it bolts on.

## Scope

**In scope:** 21 targets.

- 14 running Proxmox guests: flowController (203), databox (205),
  gameServers (210), webBox (212), mlbox (220), ansibleBox (230), kasm (245),
  serviceStore (202), mediabox (206), securityMonitoring (207), truenas (208),
  botbox (209), devbox (250), LLCBox (275).
- debian-template (300) is inventory-only. A template is not running, so no
  sweep targets it and its absence never produces a `host_unreachable`
  finding.
- 4 Proxmox nodes: godmachine, nexus, proxbox, proxlink.
- 2 standalone Raspberry Pis.

**Out of scope:** the operator's workstation, the operator's Mac, the printer,
the router.

**Deferred to phase 2**, named here so they are not lost:

- Service dependency graph and blast radius.
- Per-host socket sampling (`ss -tunap`) for observed edges.
- Pi-hole DNS query log ingestion for named edges.
- Config-file parsing for declared edges.
- eBPF connection tracing for short-lived connections.
- An agentic LLM loop that chooses which playbooks to run.
- Notification delivery. ntfy is the presumed channel. Phase 1 writes the
  report to a file and pushes it into Paimon; nothing pings the operator yet.

## Access model

`ansible_admin` on ansibleBox holds SSH key access to every target. Password
SSH is disabled fleet-wide. ansibleBox is the single privileged hop: Paimon
never opens 21 SSH connections, it invokes one command on ansibleBox and
Ansible fans out.

`ansible_admin` requires **sudo** on each target, not merely SSH. Phase 1
needs it for the Docker socket, the kernel ring buffer that `oom_kill` reads,
`dnf updateinfo` and apt's security metadata, and configuration files owned by
service accounts. Phase 2 needs it again for `ss -tunap`, which reports a
socket's owning process only to a caller that owns the socket. This is a
prerequisite, not an optimization.

## Deployment

Paimon and LocalIRS both run on ansibleBox, sharing its PostgreSQL instance in
separate schemas.

The reasoning is security, not convenience. Paimon's `shell`, `ssh`, and `sql`
connectors require `PAIMON_ENABLE_EXEC_CONNECTORS=true`, which makes the Paimon
bearer token equivalent to arbitrary command execution across everything Paimon
can reach. ansibleBox already holds exactly that capability. Running Paimon
elsewhere would create a second host with fleet-root power instead of reusing
the one whose blast radius is already accepted.

Neither service is exposed outside the lab network.

## Architecture

```
                      +---------------- Kuma webhook (down event)
                      v
  interval ------> Paimon ---shell---> ansibleBox ---> 21 targets
                      |                (ansible-playbook, JSON to stdout)
                      |
                      +-- raw dataset stored immutably
                      |
                      +-- dataset-complete webhook ---> LocalIRS
                                                          |
                                              host registry + rule pack
                                                          |
                                                       findings
                                                          |
                                                   lifecycle diff
                                                          |
                                              report file + Paimon source
```

### Four components

**1. `playbooks/` — an Ansible repository on ansibleBox.**

One role per check family. Every role emits JSON on stdout and never
human-formatted tables. Paimon's table detection takes the header row's
whitespace-split column count as authoritative, so `df -h`'s `Mounted on` and
`docker ps`'s `CONTAINER ID` fall through to `text` — human-formatted command
output is unparseable by design, and emitting JSON is a hard requirement rather
than a style preference.

The playbook set is fixed on disk and version-controlled. The only input any
caller supplies is a playbook *name* drawn from that set, never a path and
never playbook content. Nothing outside the repository can author a playbook.

**2. Paimon, with three narrow additions.** See "Paimon changes" below.

**3. LocalIRS — a new Go service with its own PostgreSQL schema.**

Go to match Paimon's stack. It owns the four concerns Paimon must not know
about:

- **Host registry** — the 21 targets, seeded from the Proxmox API and
  reconciled on every sweep. Resolves a dataset's contents back to hosts.
- **Rule engine** — dataset in, findings out. Deterministic, no model
  involvement.
- **Finding store and lifecycle** — status, timestamps, evidence, suppression.
- **Report renderer** — findings to prose.

**4. Report output.** A Markdown file on disk, and the same report pushed into
Paimon as its own source so it is versioned and diffable.

### Why LocalIRS is not a Paimon plugin

The instinct to extend Paimon is right; building a plugin *framework* is not.
Go's `buildmode=plugin` demands version lockstep between host and plugin and
breaks on any toolchain drift, and a gRPC or subprocess plugin API is a project
in its own right.

More importantly, Paimon is deliberately domain-agnostic: it stores bytes
exactly as received, infers meaning from a closed vocabulary, and generates
views from deterministic rules with no LLM involved. LocalIRS is the opposite —
host registries, severity, finding lifecycle, blast radius, homelab semantics.
Embedding that in Paimon would contaminate a clean general-purpose system with
one domain's concepts.

Instead, Paimon gains three additions that are each generic enough to serve any
consumer, none of which teaches Paimon what a "host" is. LocalIRS remains a
separate service that consumes them.

## Paimon changes

### 1. Collect-now

```
POST /api/v1/sources/<id>/collect
```

Brings a connector source due immediately rather than waiting for its
`next_run_at`, and returns `202`. The existing collection worker then claims and
runs it on its next pass, so collect-now reuses the scheduled run path in full —
the exec gate, credential resolution, dedup, and run recording all behave
identically.

It returns `404` for an unknown source and `409` for a source that has nothing
to poll: an inbound (`webhook`, `upload`) kind, a disabled source, or an
execution kind while `PAIMON_ENABLE_EXEC_CONNECTORS` is false.

It deliberately does **not** report whether a run is already in flight.
`ClaimDueSource` advances `next_run_at` on claim rather than on completion, so
the database carries no running state to inspect — the same design decision that
lets Paimon skip a startup requeue for collection. Reporting in-flight status
would require adding that state back.

This is what makes an alert-driven investigation possible; without it every
response waits for the next tick.

### 2. Dataset subscriptions

```
POST /api/v1/subscriptions
{ "url": "...", "events": ["dataset.discovered"], "source_id": "<optional filter>" }
```

Paimon POSTs to the subscriber URL when a dataset reaches the named state.
Delivery retries with exponential backoff and is abandoned after a bounded
number of attempts; the subscription records `last_status` and `last_error`,
mirroring how connector sources do.

Authentication follows Paimon's existing rule that **credentials are named,
never stored**: a subscription carries `secret_env`, the name of an environment
variable, resolved from Paimon's own process environment at delivery time and
sent as a bearer token. The secret never reaches the subscriptions table, a
database dump, or a persisted error message — the same contract
`bearer_token_env` and `password_env` already have on connectors. Storing the
secret inline would be the one route around that guarantee.

This removes LocalIRS's need to poll `/api/v1/datasets` and makes the pipeline
event-driven.

### 3. Source labels

An arbitrary string-to-string map on a source, set at creation and thereafter
immutable, returned by `GET /api/v1/sources`, filterable with a repeatable
`?label=key=value` query parameter whose pairs are ANDed. Paimon stores and
returns them without interpreting them.

**Accepted deviation: labels are creation-only.** This section originally said
labels were settable at creation *and update*. Paimon has no source-update route
at all, so honouring that would have meant designing one — a new capability well
outside this work. LocalIRS tags a source with its sweep and role at creation and
has no re-tagging flow, so nothing here needs mutability. Recorded as an accepted
deviation rather than left as spec text the implementation quietly contradicts;
adding `PATCH /api/v1/sources/<id>` later is purely additive.

LocalIRS uses labels to tag sources with `sweep=fast`, `role=audit`, and
similar. Paimon remains ignorant of what any of it means.

## Collection

Two Paimon `shell` sources on ansibleBox, differing in interval and playbook:

- **Fast sweep, every 5 minutes** — liveness, disk, container state, failed
  units, OOM kills. Cheap enough to run continuously.
- **Slow sweep, daily** — EOL, security updates, reboot-required, image
  staleness, image CVEs, Proxmox state, pool health. Expensive: `dnf
  updateinfo` and Trivy scans are minutes, not seconds.

Each source's `timeout_seconds` must be less than its `interval_seconds`, which
Paimon enforces. The slow sweep's interval gives it ample headroom; the fast
sweep's 5-minute window is the real constraint and bounds what may be added to
it.

Ansible is invoked with unreachable hosts tolerated, so one dead target never
aborts the sweep for the other twenty.

### Payload contract

One aggregate JSON document per sweep:

```json
{
  "schema": "localirs.sweep.v1",
  "sweep": "fast",
  "hosts": {
    "serviceStore": {
      "reachable": true,
      "checks": {
        "disk_pressure": {
          "status": "ok",
          "data": [{"mount": "/", "pct": 41, "inode_pct": 3}]
        },
        "systemd_failed": {
          "status": "unavailable",
          "reason": "sudo denied"
        }
      }
    }
  }
}
```

Rules:

- **No timestamps in the payload.** Paimon's ingestion time is authoritative.
  A timestamp would change every sweep and defeat any content comparison.
- **Object keys sorted** for stable byte output.
- **Every check reports one of `ok`, `data`, or `unavailable` with a reason.**
  A check that could not run is never conflated with a check that passed.

### On deduplication

Paimon skips storing a payload whose SHA-256 matches the previous run's,
recording `last_status: unchanged`. With a 21-host aggregate payload this
rarely fires — one host's disk moving from 71% to 72% marks the whole sweep
changed. LocalIRS therefore performs its own per-host change detection, which
it needs regardless for finding lifecycle. Paimon's dedup is a bonus, not a
mechanism LocalIRS depends on.

## Check catalog

### Fast sweep

| Check | Source | Finding condition |
|---|---|---|
| `host_unreachable` | sweep result itself | Host absent or unreachable. Absence must produce a finding, or a dead host reads as healthy. |
| `disk_pressure` | `findmnt -J`, `df -i` | Block usage: warn 85%, critical 92%. **Inode usage tracked separately** with the same thresholds. |
| `container_state` | `docker ps --format '{{json .}}'`, `RestartCount` | Exited non-zero, health `unhealthy`, or restart count increasing across sweeps. |
| `systemd_failed` | `systemctl list-units --state=failed -o json` | Any failed unit. |
| `oom_kill` | kernel ring buffer | An OOM kill since the previous sweep. High signal, near-zero noise. |

### Slow sweep

| Check | Source | Finding condition |
|---|---|---|
| `os_eol` | `/etc/os-release` vs cached endoflife.date | Past EOL (critical) or within 90 days (warning). |
| `security_updates` | `dnf updateinfo list --security`; apt with security origin | Any pending security update, counted by severity. |
| `reboot_required` | `/var/run/reboot-required`, `needs-restarting -r` | Kernel or library patched but not yet running. |
| `image_stale` | local digest vs `skopeo inspect docker://<tag>` | Upstream tag digest has moved. |
| `image_cve` | Trivy | See the cost note below. |
| `proxmox_backup_stale` | Proxmox API | No successful backup for a VMID within its expected window. |
| `proxmox_storage` | Proxmox API | Datastore pressure, including `local-lvm` and `truenas-nfs`. |
| `zpool_health` | `zpool status -j` on truenas | Degraded pool or scrub errors. |

**`image_cve` cost note.** Trivy needs access to the image. Installing it on
fifteen guests is a deployment burden; pulling every image to ansibleBox is a
bandwidth burden. Phase 1 takes the middle path: each host reports its image
inventory as name plus digest, ansibleBox runs Trivy centrally against images
it can pull, and images that are private or unpullable produce
`check_unavailable`. This is an accepted, documented limitation rather than a
silent gap.

The endoflife.date dataset is fetched and cached locally on a slow cadence, so
the audit does not depend on an external service being reachable at sweep time.

## Finding model

```
finding_id = hash(host, check, subject)
```

`subject` is the specific thing the finding is about — the mountpoint `/var`,
the container `npm`, the package `openssl`. This makes the identifier stable
across sweeps, which is what allows lifecycle to work: a full `/var` observed on
Tuesday is the same finding as Monday's, not a new one.

Stored fields:

| Field | Meaning |
|---|---|
| `finding_id` | Stable hash as above |
| `host`, `check`, `subject` | The components of the identity |
| `severity` | `critical`, `warning`, or `info`, assigned by the rule |
| `status` | `new`, `ongoing`, `resolved`, `acked`, `suppressed` |
| `first_seen`, `last_seen`, `resolved_at` | Lifecycle timestamps |
| `evidence` | The extracted JSON fragment the rule matched on |
| `dataset_id` | The Paimon dataset this finding came from |
| `ack_note`, `suppress_until` | Operator annotations |

**`dataset_id` is the spine of the trust model.** Every finding points at the
exact immutable Paimon payload it derives from. That is the audit trail, and it
is what makes the model's later citations verifiable rather than decorative.

Severity is assigned by the rule. The model never sets it.

### Lifecycle

A sweep produces a set of findings. LocalIRS diffs that set against the stored
set for the same checks and hosts:

- Present now, absent before: `new`.
- Present now and before: `ongoing`, `last_seen` advanced.
- Absent now, present before: `resolved`, `resolved_at` set.
- Present now, previously `resolved`: reopened as `new`, with the prior
  lifecycle retained for flap detection.
- A host that produced `check_unavailable` for a check does **not** resolve that
  check's findings. Missing data is not evidence of health.

That last rule matters more than it looks: without it, a host that stops
answering silently marks all its problems fixed.

## Noise control

The failure mode of systems like this is not missing checks, it is alert
fatigue. Three mechanisms, all in phase 1:

- **Flap suppression.** A finding that resolves and reappears more than three
  times in 24 hours is auto-suppressed for 24 hours and reported once as
  `flapping`.
- **Suppression rules**, stored as data rather than code. For example,
  "gameServers `/` is expected near 90%, do not warn below 96%." Editable
  without a deployment.
- **Volume cap.** A report that would carry more than eight criticals emits a
  single `fleet_event` finding instead. Mass failure is one problem, not forty
  lines.

The governing rule: **every report must be safe to ignore for a day.** If it is
not, severity is miscalibrated — that is a bug in the rule pack, not a reason
to read the report more often.

## LLM boundary

The model has exactly three jobs:

1. **Group** related findings — "these four findings are one thing: nexus's
   `truenas-nfs` mount is full."
2. **Prioritize** — order the report by likely operator impact.
3. **Narrate** — write the summary paragraph.

Constraints, enforced in code rather than requested in the prompt:

- Input is the **finding list**, never raw payloads. Bounded and structured.
- Output must cite `finding_id` values. The renderer discards any sentence
  carrying no valid citation. The model cannot introduce a fact that no rule
  produced.
- **A report renders with no model available**, ordered deterministically by
  severity then `first_seen`. Running without a model is a supported
  configuration, not a degraded one — the same posture Paimon takes toward
  Level 3 semantic inference.

The model is a locally hosted OpenAI-compatible endpoint, configured with the
same environment variable shape Paimon uses (`LOCALIRS_LLM_BASE_URL`,
`LOCALIRS_LLM_MODEL`, `LOCALIRS_LLM_API_KEY`, `LOCALIRS_LLM_TIMEOUT`).

## Report

```
headline       one line, fleet status
changed        differences since the previous report
critical       grouped
new warnings
ongoing        collapsed to counts
unavailable    what the system could not see
appendix       full finding table
```

`changed` is the section an operator actually reads; it leads for that reason.

The `unavailable` section is required. Silent blind spots are how monitoring
lies: a check that has not run for six days must be visible rather than absent.
It lists every `check_unavailable` with its reason and how long it has been in
that state.

The report is written to a Markdown file and pushed into Paimon as its own
source, giving it versioning and diffs for free.

## Kuma trigger

```
Kuma down event
  -> LocalIRS webhook
  -> registry maps the monitor name to a host
  -> Paimon collect-now on the fast sweep, limited to that host
  -> rule pack
  -> new criticals? emit an incident report immediately
```

Rate-limited to one triggered sweep per host per five minutes. A monitor name
that maps to no known host is **logged as unmapped and dropped** — never
guessed at. Fuzzy host matching would silently investigate the wrong machine.

## Failure modes

| Condition | Behavior |
|---|---|
| A host is unreachable | `host_unreachable` finding; the sweep completes for the other targets |
| No dataset arrives within twice the sweep interval | `sweep_stalled` finding — a watchdog on the watchdog |
| Paimon is unreachable | LocalIRS reports staleness rather than going quiet |
| A rule panics on malformed data | That check becomes `unavailable`; every other rule still runs |
| The LLM is unreachable or times out | The report renders deterministically, with a note |
| ansibleBox loses sudo on a target | Affected checks report `unavailable` with the reason, and appear in the report's blind-spot section |

The common thread: every failure produces a visible artifact. Nothing about
this system is allowed to fail into silence, because a monitoring system that
fails quietly is worse than none.

## Testing

- **Rule pack** — table-driven tests. A fixture payload goes in, an expected
  finding set comes out. The rules are pure functions over parsed JSON, so
  these tests need no infrastructure at all.
- **Lifecycle** — fixture sweep sequences asserting the transitions:
  `new -> ongoing -> resolved -> reopened`, and the case where
  `check_unavailable` must not resolve an open finding.
- **Contract** — one real captured payload per playbook, committed as a
  fixture. A playbook whose output shape drifts breaks a test rather than
  silently producing no findings.
- **Renderer** — golden files, including the no-model path and the citation
  discard path.
- **Integration** — one real sweep against a single throwaway host, end to end
  through Paimon.

## Data model sketch

LocalIRS schema, PostgreSQL:

- `hosts` — id, name, vmid, node, kind (guest / node / standalone), enabled.
- `findings` — the fields listed under Finding model, keyed by `finding_id`.
- `finding_events` — append-only lifecycle transitions, for flap detection and
  history.
- `suppressions` — host, check, subject pattern, condition, expiry, note.
- `reports` — rendered report, generated_at, the Paimon dataset id it was
  pushed as.
- `sweeps` — sweep type, dataset id, received_at, host count, outcome.

## API surface

LocalIRS, bearer-token authenticated on the lab network only:

```
POST /webhooks/paimon                 dataset-complete subscription target
POST /webhooks/kuma                   Uptime Kuma down/up events
GET  /api/v1/findings                 filterable by host, check, status, severity
POST /api/v1/findings/<id>/ack
POST /api/v1/findings/<id>/suppress
GET  /api/v1/reports/latest
GET  /healthz
```

## Open items

- **Notification channel.** Deferred to phase 2; ntfy is the presumed choice.
  Phase 1 produces the report file and the Paimon source, and nothing pings the
  operator.

## Success criteria

Phase 1 is done when:

1. Both sweeps run on schedule and land in Paimon as datasets.
2. All thirteen checks produce findings from real fleet data.
3. Finding lifecycle survives a week of real sweeps without duplicate or
   spuriously resolved findings.
4. A daily report renders with and without the LLM available.
5. A Kuma down event produces an incident report within one minute.
6. The report is quiet enough that a day with no real problems produces a
   report with nothing in its `changed` section.
