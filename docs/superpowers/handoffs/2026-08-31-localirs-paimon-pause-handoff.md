# LocalIRS — Pause Handoff After Phase 1c

**Date:** 2026-08-31  
**State:** LocalIRS phase 1c is merged into `master` and pushed as `1d5b0b9`.  
**Reason for pause:** Resume the remaining operational work after Paimon is in a
stable, verified state. Read this file first when returning to the project.

---

## Repository and deployment

| Item | Value |
|---|---|
| Local repo | `/data/fast/Projects/Tech/Homelab/LocalIRS` |
| Remote | `git@repo.billbert.co:yalt/LocalIRS.git` |
| Main branch | `master` = `origin/master` at `1d5b0b9` |
| Feature branch | `origin/localirs/phase1c` still exists at `8c30eb0` |
| Ansible controller | `ansible_admin@192.168.50.126` (`ansibleBox`) |
| Deployed tree | `/opt/localirs` on `ansibleBox` |
| Paimon repo | `/data/fast/Projects/Tech/ProgramsBots/Paimon` |

The feature branch was developed in a separate worktree to keep `master` isolated
during implementation and review. It has now been merged; continue from `master`.

## What is complete

- LocalIRS has fast and slow sweep collection, parsing, finding evaluation, and
  persistence wired together.
- Production inventory now targets these 12 guests only:

  `serviceStore`, `flowController`, `databox`, `mediabox`,
  `securityMonitoring`, `truenas`, `botbox`, `gameServers`, `webBox`,
  `mlbox`, `ansibleBox`, `LLCBox`.

- Offline hosts are excluded: `pi-one`, `pi-two`, `devbox`, `kasm`, `proxbox`.
- Proxmox hosts are excluded from SSH sweeps: `proxlink`, `godmachine`, `nexus`.
  There is no production `nodes` group. Do not add these hosts back unless scope
  is explicitly changed.
- `truenas` is retained as an in-scope host with
  `localirs_platform: openbsd`. Linux-only host collectors are skipped there and
  publish explained `unavailable` statuses instead of making unsupported claims.
- The real fast sweep on `ansibleBox` passed: 12 hosts targeted, 11 reachable,
  1 unreachable, and no excluded hosts present in the payload.
- The local and remote syntax/compatibility gates passed.

## What is deliberately not complete

The production slow sweep has not run yet. At the last validation,
`/etc/localirs/slow.env` was missing on `ansibleBox`; the slow wrapper correctly
refuses to run without it. The controller had the required image tools available,
but secret/configuration setup remains an operator task.

TrueNAS/OpenBSD support is also intentionally incomplete. Both sweep playbooks
currently skip Linux host-local collectors on TrueNAS and report pending checks.
The dedicated OpenBSD/TrueNAS collector is the next code slice.

## Open issues

1. [Issue #1 — Add dedicated TrueNAS/OpenBSD collectors](https://repo.billbert.co/yalt/LocalIRS/issues/1)
2. [Issue #2 — Configure production slow-sweep prerequisites on ansibleBox](https://repo.billbert.co/yalt/LocalIRS/issues/2)
3. [Issue #3 — Run and validate the first production slow sweep](https://repo.billbert.co/yalt/LocalIRS/issues/3)

Issue #3 depends on issue #2. No issue was opened for merging/pushing because that
work is already complete.

## Recommended resume order

1. **Validate Paimon first.** Inspect its current `master`, run its test suite,
   and verify the capabilities LocalIRS needs: source labels, source-filtered
   subscriptions, dataset catch-up, shell/exec connectors, and webhook delivery.
   The previous handoff flagged a combined Paimon `master` tree as not yet tested;
   do not assume that old result still describes current Paimon.
2. **Implement issue #1.** Add platform-specific TrueNAS/OpenBSD collection for
   useful fast/slow checks, especially ZFS pool health. Preserve the contract:
   unsupported or unavailable checks must have a reason and must not resolve old
   findings.
3. **Complete issue #2.** Configure `/etc/localirs/slow.env` on `ansibleBox`
   using secure owner-only permissions. Never put secret values in Git, inventory,
   command arguments, or issue comments.
4. **Complete issue #3.** Run the real slow sweep from `/opt/localirs`, verify the
   active 12-host inventory, confirm Proxmox/offline exclusions, validate the
   payload and findings, and document any remaining host-specific failures.

## Verification commands

From the repository root:

```sh
git switch master
git pull --ff-only origin master
go test ./...
go test -tags=integration ./tests/integration
python3 playbooks/tests/check-slow-collectors-static.py
sh -n playbooks/bin/run-sweep.sh playbooks/bin/update-eol-cache.sh playbooks/tests/run-slow-shell-tests.sh
playbooks/tests/run-slow-shell-tests.sh
```

On `ansibleBox`, after Paimon and slow-sweep prerequisites are ready:

```sh
cd /opt/localirs
ansible-playbook --syntax-check playbooks/fast_sweep.yml
ansible-playbook --syntax-check playbooks/slow_sweep.yml
playbooks/bin/run-sweep.sh fast
playbooks/bin/run-sweep.sh slow
```

Capture production output securely with `umask 077`; do not paste credentials or
the contents of `/etc/localirs/slow.env` into the chat or issue tracker.

## Guardrails to preserve

- LocalIRS diagnoses; it does not remediate.
- The committed Ansible inventory is the source of truth for SSH sweep targets.
- Do not touch `proxlink`, `godmachine`, or `nexus`; they are Proxmox hosts outside
  this sweep's scope.
- Do not re-add offline hosts merely to make the fleet count look complete.
- `unavailable` is not `ok`, and unavailable data must not resolve an existing
  finding.
- Ansible is run on `ansibleBox`, not installed as a development dependency on the
  workstation.
- If the code and an old plan disagree, trust the merged code and current tests;
  the earlier implementation plans contain historical snippets and unchecked
  assumptions.

## Useful prior context

The original collection-spine handoff is
`docs/superpowers/handoffs/2026-08-30-localirs-phase1a-handoff.md`. The current
operational details are documented in `README.md`, especially the inventory and
slow-sweep operations sections.
