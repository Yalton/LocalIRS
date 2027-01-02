# Operations

## What the machines need

`ansibleBox` must provide these controller-side tools where the account
LocalIRS runs as can execute them: `ansible-playbook`, POSIX `sh`, `curl`,
`/usr/bin/python3`, `skopeo`, and `trivy`. The remote hosts provide the
check-local tools as applicable: `apt` or `dnf` plus `needs-restarting` for
package/reboot checks, `docker` for image inventory on hosts expected to have
Docker workloads, and `zpool` only on hosts marked
`localirs_zpool_health: true`. The slow wrapper and controller helpers do not
run Docker or `zpool` on `ansibleBox`; they consume remote facts and then run
controller-local registry, Trivy and EOL enrichment there.
Those are separate prerequisite sets: controller binaries live on
`ansibleBox`; target binaries and privileged collection paths live on the
inventory hosts themselves.

Every host in `playbooks/inventory.yml` needs a working Python for Ansible's
modules, and an `ansible_admin` login that can use `sudo` without a password.
A host where `sudo` fails stays reachable; the checks that need it are
`unavailable` with the reason.

## The inventory

`playbooks/inventory.yml` says which hosts are looked at. Ansible and LocalIRS
both read it, and every merge to `master` deploys it. Connection details that
belong to one controller, such as addresses, go in
`playbooks/inventory.local.yml` on that controller; copy
`playbooks/inventory.local.example.yml` to start one, or let the deploy
[fetch it from a private place](#the-private-inventory-from-a-private-place).
That file is never committed, `run-sweep.sh` merges it over the deployed inventory, and LocalIRS
itself does not read it, so a host that is only there shows up as drift.

## The slow sweep's settings

The protected controller file is `/etc/localirs/slow.env`. The wrapper rejects
the run unless the file exists, is readable by the account running the
sweep (the LocalIRS service account), is owned by that same account, and has no group or other
permission bits set. In practice that means an owner-only mode such as `0400`
or `0600`; tests pin `0600`. The required names are:

- `LOCALIRS_SLOW_EOL_CACHE`
- `LOCALIRS_SLOW_EOL_PRODUCTS`

These are the only required slow sweep settings. Two more are optional:

- `LOCALIRS_SLOW_REGISTRY_AUTH_FILE`: the login for private registries. Without
  it, images that need one may be unavailable to the scans.
- `LOCALIRS_SLOW_REGISTRY_CA_FILE`: the CA file that signs the registry's
  certificate. When it is not set, the older name
  `LOCALIRS_SLOW_PROXMOX_CA_FILE` is still read.

`LOCALIRS_SLOW_ENV_FILE` and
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

Registry TLS verification is mandatory. The registry auth file named by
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

## The service

LocalIRS needs its database and the network. The lines of the unit that
matter are:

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

## Deploys

Merges to `master` deploy themselves. Jenkins `stack-deploy` (target
`ansiblebox` in `.deploy.json`) detaches the checkout at
`/opt/deploy/LocalIRS` on ansibleBox, as the `deploy` user, and runs
`scripts/deploy.sh`:

1. It builds `build/localirs` in a pinned `golang` container, so the host
   needs no Go toolchain.
2. It runs `sudo -n /usr/local/sbin/localirs-install`, a root-owned copy of
   `deploy/localirs-install.sh`. That copies the binary and all of
   `playbooks/` -- `inventory.yml` included -- into `/opt/localirs`, so a
   merge is what changes the audited fleet. It prints the names of the hosts
   that change, without their addresses, and keeps the previous file as
   `inventory.yml.prev`. The installer refuses a checkout that carries
   `playbooks/inventory.local.yml`: host-only overrides live there, and
   `run-sweep.sh` merges it over the deployed inventory as a second Ansible
   `-i` when it exists. See the header of `playbooks/inventory.yml`.
3. The installer restarts `localirs` and waits up to 60 s for `/healthz`. If
   that fails, it restores the previous binary and the previous
   `inventory.yml`, `alerts.yml` and `maintenance.yml`, and the previous
   `inventory.local.yml` when that came from a private source.

The installer replaces itself first when the checkout carries a newer copy.
Only the first installer has to be put in place by hand, as root:

```sh
install -m 755 -o root -g root deploy/localirs-install.sh /usr/local/sbin/localirs-install
```

Sudo allows the `deploy` user that exact path and nothing else.

### The private inventory from a private place

Without further settings a deploy leaves `playbooks/inventory.local.yml` on the
host as it is. To keep it in a private repository instead, write a command that
prints the file into `/etc/localirs/deploy.env` (owned by root, mode `0644`):

```sh
LOCALIRS_LOCAL_INVENTORY_COMMAND='git --git-dir=/srv/private-config.git show main:localirs/inventory.local.yml'
```

Every deploy then runs it as the service account, with the unit's `PATH`, and
installs the result readable by root and the service account's group only. When
the command fails or prints nothing, or Ansible is missing or cannot read the
two inventories together, nothing is deployed. Keeping the private repository up to date on the
host is not part of LocalIRS, and a change there arrives with the next deploy.

## Checking the playbooks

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
```

The slow assembly playbook against fakes, from any checkout with Ansible:

```sh
export ANSIBLE_ROLES_PATH="$PWD/playbooks/roles"
playbooks/tests/run-slow-assembly-compat.sh
```

## Capturing a sweep by hand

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

Read the capture before you share it. It holds host names, container names and
image names, and must never hold a password or token.
