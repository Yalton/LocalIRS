# LocalIRS Phase 1c Slow Collectors Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Collect the eight slow checks on ansibleBox, normalize them into the LocalIRS payload, and validate the real slow sweep without leaking controller credentials.

**Architecture:** Add a slow Ansible playbook that mirrors the fast playbook's reachability and assembly behavior. Remote roles collect host-local facts; localhost roles enrich them from a protected controller configuration using the EOL cache, Skopeo/registry access, Trivy, and one read-only Proxmox cluster API endpoint. Every reachable host receives all eight check keys, with explicit `applicable:false` data for non-applicable checks and `unavailable` plus a reason for failed integrations.

**Tech Stack:** Ansible on ansibleBox, POSIX shell wrapper, `curl`, `skopeo`, Trivy, Docker CLI, apt/dnf, `zpool`, Proxmox REST API, JSON payloads, and the existing Paimon shell connector.

**Spec:** `docs/superpowers/specs/2026-08-30-localirs-slow-sweep-design.md`

## Global Constraints

- Do not install or invoke Ansible on the development machine.
- `run-sweep.sh` accepts only `fast` and `slow`; an arbitrary playbook path or name is rejected.
- The payload is `localirs.sweep.v1`, contains no generated collection timestamp, and writes one entry for every inventory target.
- A host-level SSH failure remains `reachable:false` with an empty check map; a connected command/tool failure is an `unavailable` check with a non-empty reason.
- Controller secrets never appear in Git, inventory, Paimon source configuration, `-e` arguments, payloads, Ansible facts, or error output.
- Proxmox TLS verification is mandatory; no `--insecure` or equivalent bypass is allowed.
- Slow source timeout is 1,800 seconds; each Skopeo/Trivy image operation is bounded to 300 seconds.
- The endoflife cache uses the last valid copy for at most 14 days; missing, corrupt, or older data makes affected `os_eol` checks unavailable.
- `go test ./...`, `go vet ./...`, `gofmt -l .`, and `go build -o bin/localirs ./cmd/localirs` remain required for the repository.

---

## File Map

**Create:**

- `playbooks/slow_sweep.yml` — slow host plays, controller enrichment, and payload assembly.
- `playbooks/roles/os_eol/tasks/main.yml` — `/etc/os-release` collection and EOL join input.
- `playbooks/roles/security_updates/tasks/main.yml` — apt/dnf security update normalization.
- `playbooks/roles/reboot_required/tasks/main.yml` — Debian/RPM reboot detection.
- `playbooks/roles/image_inventory/tasks/main.yml` — Docker image reference/digest collection.
- `playbooks/roles/image_stale/tasks/main.yml` — controller-side Skopeo digest comparison.
- `playbooks/roles/image_cve/tasks/main.yml` — controller-side Trivy scans and normalization.
- `playbooks/roles/proxmox_slow/tasks/main.yml` — Proxmox backup and storage API enrichment.
- `playbooks/roles/zpool_health/tasks/main.yml` — TrueNAS pool health normalization.
- `playbooks/bin/update-eol-cache.sh` — atomic endoflife.date cache refresh with stale-valid fallback.
- `playbooks/eol-products.yml` — non-secret OS product/cycle mapping.
- `playbooks/tests/run-slow-shell-tests.sh` — wrapper/cache regression harness with fake commands and temporary files.
- `playbooks/tests/inventory-slow-compat.yml` — localhost/fixture inventory for slow role regressions.
- `playbooks/tests/slow_sweep_compat.yml` — mocked/fixture-compatible role regression playbook.

**Modify:**

- `playbooks/bin/run-sweep.sh` — closed sweep-name validation and slow controller configuration loading.
- `playbooks/inventory.yml` — non-secret VMID and applicability variables.
- `README.md` — installation, credentials, cache, tool prerequisites, and ansibleBox gates.

---

### Task 1: Harden the wrapper and inventory metadata

- [ ] **Step 1: Write `playbooks/tests/run-slow-shell-tests.sh`.** Use `mktemp -d`, a fake `ansible-playbook` that records invocation and emits a valid temporary payload, and a fake `curl`/`python3` path to prove `run-sweep.sh bad` exits non-zero before invoking Ansible, `run-sweep.sh slow` preserves payload-only stdout, and `sh -n` passes for both shell scripts.
- [ ] **Step 2: Restrict the wrapper to the closed sweep vocabulary.** Replace the unconstrained `${sweep}_sweep.yml` interpolation with a `case` accepting only `fast` and `slow`; preserve stdout as payload-only and stderr as Ansible progress.
- [ ] **Step 3: Add non-secret inventory variables.** Add `localirs_vmid` to the 14 guest entries from the approved spec, and `localirs_zpool_health: true` to `truenas`. Do not change the inventory groups or add credentials; `inventory.Parse` must continue to see the same host names/kinds.
- [ ] **Step 4: Run YAML and wrapper gates.** Run `sh -n playbooks/bin/run-sweep.sh`, the repository's YAML parser over every playbook, and `git diff --check`.
- [ ] **Step 5: Commit the wrapper/inventory slice.** Use `git add playbooks/bin/run-sweep.sh playbooks/inventory.yml` and commit with `fix(playbooks): constrain slow sweep inputs`.

### Task 2: Add controller cache configuration and EOL refresh

**Controller file:** `/etc/localirs/slow.env`, readable only by the Paimon/collector service account, supplies these names:

```sh
LOCALIRS_SLOW_EOL_CACHE=/var/lib/localirs/eol-cache.json
LOCALIRS_SLOW_EOL_PRODUCTS=/opt/localirs/playbooks/eol-products.yml
LOCALIRS_SLOW_PROXMOX_API_URL=https://pve.example/api2/json
LOCALIRS_SLOW_PROXMOX_TOKEN_ID=localirs@pam!readonly
LOCALIRS_SLOW_PROXMOX_TOKEN_SECRET=deployment-secret
LOCALIRS_SLOW_PROXMOX_CA_FILE=/etc/ssl/certs/ca-certificates.crt
LOCALIRS_SLOW_REGISTRY_AUTH_FILE=/etc/localirs/containers-auth.json
```

- [ ] **Step 1: Write cache refresh tests using temporary paths.** Cover a successful fetch that writes valid JSON via temp-file-plus-rename, a failed refresh that retains a valid cache younger than 14 days, and missing/corrupt/older cache rejection.
- [ ] **Step 2: Implement `update-eol-cache.sh`.** Read the non-secret product mapping, fetch only configured endoflife.date products with a bounded `curl --fail --max-time 30`, validate the response shape with `/usr/bin/python3`, and atomically replace the cache only after all products validate. Never print controller secrets.
- [ ] **Step 3: Load the controller file only for slow runs.** In `run-sweep.sh`, source `/etc/localirs/slow.env` after validating ownership/permissions and invoke the refresh helper before Ansible. A failed refresh may continue only when the old cache is valid under the 14-day rule; otherwise the playbook emits `os_eol` unavailable.
- [ ] **Step 4: Run shell syntax and fake-cache tests.** Run `sh -n playbooks/bin/update-eol-cache.sh`, `sh -n playbooks/tests/run-slow-shell-tests.sh`, and `playbooks/tests/run-slow-shell-tests.sh`; ensure no cache write can expose a partially downloaded document.
- [ ] **Step 5: Commit the cache slice.** Use `git add playbooks/bin/update-eol-cache.sh playbooks/eol-products.yml playbooks/bin/run-sweep.sh` and commit with `feat(playbooks): cache OS lifecycle data`.

### Task 3: Collect host-local slow facts

- [ ] **Step 1: Add regression scenarios before roles.** Extend `playbooks/tests/slow_sweep_compat.yml` with fake command paths for Debian apt output, RPM dnf output, reboot marker presence/absence, Docker image inventory, missing Docker, and ZFS JSON output.
- [ ] **Step 2: Implement `os_eol`.** Read only `/etc/os-release`, normalize `ID` and `VERSION_ID`, and leave the controller join to the assembly role. Missing or malformed fields become `status: unavailable` with a reason.
- [ ] **Step 3: Implement `security_updates`.** Detect apt versus dnf without assuming a distro family from the hostname; normalize package/advisory name, source, and severity to `critical|high|medium|low|unknown`. Use `failed_when:false`, never include passwords or full command errors in data, and report unsupported package managers unavailable.
- [ ] **Step 4: Implement `reboot_required`.** Check `/var/run/reboot-required` on Debian-family hosts and `needs-restarting -r` on RPM-family hosts. Normalize to `{applicable:true,required:<bool>,reasons:[]}`; a missing optional marker is a successful negative result, while a failed detector is unavailable.
- [ ] **Step 5: Implement `image_inventory`.** Query Docker only after a successful daemon probe, normalize each referenced image and immutable local digest, and mark a host with no Docker workload as `applicable:false`. A daemon/permission/inspect failure is unavailable.
- [ ] **Step 6: Implement `zpool_health`.** Run `zpool status -j` only when `localirs_zpool_health` is true; normalize pool name, health, and scrub error count. Other hosts emit `applicable:false` and no command is attempted.
- [ ] **Step 7: Run role regression tests and syntax checks.** On ansibleBox run `ansible-playbook --syntax-check playbooks/slow_sweep.yml` plus `ansible-playbook -i playbooks/tests/inventory-slow-compat.yml playbooks/tests/slow_sweep_compat.yml`; locally run YAML parsing only, never Ansible.
- [ ] **Step 8: Commit the host-role slice.** Use `git add playbooks/roles/os_eol playbooks/roles/security_updates playbooks/roles/reboot_required playbooks/roles/image_inventory playbooks/roles/zpool_health playbooks/tests/slow_sweep_compat.yml` and commit with `feat(playbooks): collect slow host facts`.

### Task 4: Add image registry and CVE enrichment

- [ ] **Step 1: Write controller-side fake command tests.** Use a temporary `PATH` containing fake `skopeo` and `trivy` programs to prove one shared digest is scanned once, a command timeout becomes an unavailable image, and a non-zero tool result does not abort other images.
- [ ] **Step 2: Implement `image_stale`.** For each unique image reference, compare the local immutable digest with the current tag digest using Skopeo and the configured auth file/CA settings. Use host OS/architecture overrides where available; no tag-only or creation-time comparison is accepted.
- [ ] **Step 3: Implement `image_cve`.** Scan each unique `repo@digest` with Trivy, normalize vulnerability ID/package/severity/fixed version, preserve all results up to 2,000 per image, and mark larger outputs unavailable rather than truncating them. Deduplicate by immutable digest.
- [ ] **Step 4: Preserve partial availability.** Attach successful image results and an `unavailable` list to each host. Do not turn one private image into a failed fleet play; the Go evaluator will withhold image coverage while retaining available findings.
- [ ] **Step 5: Run fake-tool tests and shell/Ansible syntax checks.** Verify the configured 300-second per-image timeout is enforced and auth material never appears in captured stdout/stderr.
- [ ] **Step 6: Commit the image slice.** Use `git add playbooks/roles/image_stale playbooks/roles/image_cve playbooks/roles/image_inventory` and commit with `feat(playbooks): enrich slow image checks`.

### Task 5: Add Proxmox API enrichment

- [ ] **Step 1: Write fake-API fixture tests.** Cover one successful cluster response, missing VMID mapping, missing backup schedule, no successful backup, stale backup, datastore percentages at 84/85/91/92/100, invalid JSON, HTTP failure, and TLS/CA configuration.
- [ ] **Step 2: Implement read-only API requests.** Use `curl` with the token header, configured CA file, bounded timeouts, and `--fail`; mark credential-bearing tasks `no_log:true`. Query the configured cluster endpoint for backup jobs/task history and node datastore status.
- [ ] **Step 3: Normalize backup results per guest.** Map inventory `localirs_vmid` values to node, latest successful backup timestamp, and expected schedule window. Missing schedule or incomplete response becomes unavailable; no arbitrary default window is allowed.
- [ ] **Step 4: Normalize storage results per Proxmox node.** Emit `{node,storage,pct}` records attached to matching inventory node names, including `local-lvm` and `truenas-nfs` when returned by the API. Unknown nodes are reported as controller-side unavailable evidence rather than silently dropped.
- [ ] **Step 5: Run fake API tests and inspect redacted errors.** Confirm token IDs/secrets, Authorization headers, and response bodies containing secrets cannot enter payloads or logs.
- [ ] **Step 6: Commit the Proxmox slice.** Use `git add playbooks/roles/proxmox_slow` and commit with `feat(playbooks): collect proxmox slow state`.

### Task 6: Assemble, validate, and capture the slow sweep

- [ ] **Step 1: Write assembly tests for reachability and applicability.** Prove every inventory host is seeded, unreachable hosts keep empty checks, reachable hosts receive all eight check names, and non-applicable checks are explicit `ok` values.
- [ ] **Step 2: Implement `slow_sweep.yml`.** Mirror the fast playbook's non-privileged connection probe, `ignore_unreachable`, privileged rescue, and localhost `groups['all']` assembly. Run controller roles only on localhost, merge their per-host facts, and write JSON with `to_json` and mode `0600`.
- [ ] **Step 3: Ensure all check failures are visible.** A role command failure becomes `status: unavailable` with a non-empty reason; a missing cache or external integration never removes the host from the document.
- [ ] **Step 4: Capture and parse a real slow payload on ansibleBox.** Run `ansible-playbook --syntax-check playbooks/slow_sweep.yml`, then `./bin/run-sweep.sh slow` from the deployed playbook directory with the protected controller file. Validate it with the LocalIRS parser and save only a sanitized fixture in Git.
- [ ] **Step 5: Measure runtime.** Record the slow run duration and prove it is below 1,800 seconds; if an image scan times out, the payload must still be valid and the image marked unavailable.
- [ ] **Step 6: Commit the playbook and fixture slice.** Use `git add playbooks/slow_sweep.yml playbooks/roles playbooks/tests testdata/sweep-slow-fixture.json` and commit with `feat(playbooks): add daily slow sweep`.

### Task 7: Document deployment and complete the collector gate

- [ ] **Step 1: Update README.** Document required ansibleBox binaries, `/etc/localirs/slow.env` ownership/mode, read-only Proxmox token permissions, registry auth file, EOL cache behavior, no-TLS-bypass policy, slow source timeout, and exact syntax/real-run commands.
- [ ] **Step 2: Run repository gates.** Run `go test ./...`, `go vet ./...`, `gofmt -l .`, `go build -o bin/localirs ./cmd/localirs`, `git diff --check`, and YAML parsing for every playbook.
- [ ] **Step 3: Run ansibleBox gates.** Run syntax checks for both fast and slow playbooks, all focused regression playbooks, a real slow payload capture, and a secret-leak scan over payload/output artifacts.
- [ ] **Step 4: Confirm source activation prerequisites.** Verify `PAIMON_ENABLE_EXEC_CONNECTORS=true`, both wrapper arguments work, the two Paimon sources are idempotently registered, and both `/healthz` entries become fresh after their datasets land.
- [ ] **Step 5: Commit the documentation/verification slice.** Use `git add README.md` and commit with `docs(localirs): document slow sweep operations`.
