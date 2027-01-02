# LocalIRS

LocalIRS is an Ansible-driven fleet audit service that checks your servers on two schedules, tracks findings in PostgreSQL, and sends alerts over [ntfy](https://ntfy.sh) or an agent mailbox when important services or hosts fail.

```text
  Ansible sweeps (5m fast / 24h slow)
                 |
                 v
     +-----------------------+       +---------------+
     |  LocalIRS (Go daemon) | <---> |  PostgreSQL   |
     +-----------------------+       +---------------+
        |        |        |
        v        v        v
    HTTP API    ntfy /   /healthz/watch
    & POST /mcp mailbox  (external watcher)
```

## Who it is for

LocalIRS is for operators running a small fleet of Linux (and optional FreeBSD) machines who already use Ansible and want push-button health checks, container vulnerability reporting, and low-noise outage alerts without installing a monitoring agent on every host. Every five minutes it inspects reachability, disk and inode usage, Docker containers, failed systemd units, OOM kills, and named services; once a day it checks OS end-of-life dates, pending security updates, reboot flags, ZFS pools, and container image CVEs and updates.

**When not to use it:** if you need sub-minute metrics, time-series graphs, or log aggregation, use Prometheus, Grafana, or Loki. If you only need to check whether a few HTTP endpoints respond, a simple uptime checker is lighter and easier to run.

## Quick start

Prerequisites: Go 1.26+, Docker with Compose (for PostgreSQL), and `curl`.

This runs LocalIRS locally against the bundled fixture sweeps so you can explore the API without setting up SSH or Ansible first:

```bash
git clone https://github.com/Yalton/LocalIRS.git
cd LocalIRS
docker compose up -d --wait postgres
cp .env.example .env
set -a; . ./.env; set +a
export LOCALIRS_SWEEP_FAST_COMMAND='cat testdata/sweep-fast-fixture.json'
export LOCALIRS_SWEEP_SLOW_COMMAND='cat testdata/sweep-slow-fixture.json'
go run ./cmd/localirs
```

Run `docker compose down` when finished to stop PostgreSQL while keeping its data (`docker compose down -v` removes the volume).

> [!TIP]
> **Running on your own machines:** Replace `playbooks/inventory.yml` and `playbooks/alerts.yml` with your own hosts and services (putting host-local addresses in the git-ignored `playbooks/inventory.local.yml`), set `LOCALIRS_AUTH_TOKEN`, `LOCALIRS_NTFY_URL`, and `LOCALIRS_NTFY_TOPIC` in `.env`, and follow [docs/operations.md](docs/operations.md) for controller prerequisites (`ansible-playbook`, `skopeo`, `trivy`) and systemd setup.

### Connect a client

- **HTTP API:** Send `Authorization: Bearer <token>` on `/api/v1/*`. Use `LOCALIRS_AUTH_TOKEN` for operator routes (including ack and suppression) or the optional `LOCALIRS_READ_TOKEN` for read-only list routes. `GET /healthz` and `GET /healthz/watch` require no token.
- **MCP clients:** Point read-only agent tooling at `POST /mcp` (stateless streamable HTTP, JSON-RPC 2.0) with either bearer token. Available tools: `list_findings`, `image_report`, `list_containers`, `list_suppressions`, and `health`.

> [!IMPORTANT]
> LocalIRS listens on `127.0.0.1:8090` by default and is built for loopback or private-LAN access only. Do not expose it directly to the public internet.

## An example

With LocalIRS running from the quick start, open a second terminal to check sweep health and inspect open findings:

```bash
curl -fsS http://127.0.0.1:8090/healthz
```

```json
{
  "status": "ok",
  "sweeps": [
    {
      "sweep": "fast",
      "last_received_at": "2026-08-30T12:00:00Z",
      "last_run": {
        "started_at": "2026-08-30T11:59:58Z",
        "finished_at": "2026-08-30T12:00:00Z",
        "status": "ok"
      },
      "stale": false
    },
    {
      "sweep": "slow",
      "last_received_at": "2026-08-30T12:00:01Z",
      "last_run": {
        "started_at": "2026-08-30T11:59:58Z",
        "finished_at": "2026-08-30T12:00:01Z",
        "status": "ok"
      },
      "stale": false
    }
  ]
}
```

Query open findings with cursor pagination (sample host shown):

```bash
curl -fsS -H 'Authorization: Bearer change-me' \
  'http://127.0.0.1:8090/api/v1/findings?status=new,ongoing&limit=1'
```

```json
{
  "items": [
    {
      "finding_id": "a1b2c3d4e5f6...",
      "host_id": "00000000-0000-0000-0000-000000000001",
      "host": "web1",
      "check": "disk_pressure",
      "subject": "/var",
      "severity": "warning",
      "status": "new",
      "first_seen": "2026-08-30T12:00:00Z",
      "episode_started_at": "2026-08-30T12:00:00Z",
      "alert_state_event_id": 1,
      "last_seen": "2026-08-30T12:00:00Z",
      "resolved_at": null,
      "evidence": {"mount": "/var", "pct": 91, "inode_pct": 4},
      "dataset_id": "00000000-0000-0000-0000-000000000002"
    }
  ],
  "total": 4,
  "next_cursor": "opaque-cursor-token",
  "as_of": "2026-08-30T12:00:02Z"
}
```

## Configuration

LocalIRS is configured with `LOCALIRS_*` environment variables (`.env.example` lists every option with defaults) plus four YAML/env files:

| File or variable | Purpose |
| --- | --- |
| `playbooks/inventory.yml` | Audited hosts shared by Ansible and LocalIRS (`playbooks/inventory.local.yml` adds untracked local overrides) |
| `playbooks/alerts.yml` | Named services (`container` / `unit`), `wait`, `blind_after`, `remind_every`, `send_to`, `watch_address`, `stopped_on_purpose` |
| `playbooks/maintenance.yml` | Recurring planned-restart windows that suppress outage alerts |
| `/etc/localirs/slow.env` | Owner-only (`0600`) controller settings for EOL cache paths and optional private registry credentials |
| `LOCALIRS_DATABASE_URL`, `LOCALIRS_AUTH_TOKEN`, `LOCALIRS_READ_TOKEN` | PostgreSQL connection string (`search_path=localirs`) and bearer tokens |
| `LOCALIRS_NTFY_URL`, `LOCALIRS_NTFY_TOPIC`, `LOCALIRS_MAIL_*` | Optional phone alerts (ntfy) and agent mailbox delivery |
| `LOCALIRS_SWEEP_RETENTION` | Retention window for sweep history rows (default `30d`; `0` or `off` disables pruning) |

**Data, backups, and upgrades:** LocalIRS applies SQL migrations automatically on startup into the schema named by `search_path`. Old `sweeps`, `sweep_hosts`, and `sweep_runs` rows are pruned daily according to `LOCALIRS_SWEEP_RETENTION`; `findings` and `finding_events` are never pruned. Back up the database with `pg_dump` before major upgrades; schema rollback notes live in [docs/history.md](docs/history.md).

Full reference documentation:

- [docs/configuration.md](docs/configuration.md) — every environment variable and maintenance window syntax
- [docs/alerts.md](docs/alerts.md) — alerting rules, phone/agent delivery, planned restarts, and `/healthz/watch`
- [docs/sweeps.md](docs/sweeps.md) — sweep scheduler, JSON schema, retention, and every check
- [docs/api.md](docs/api.md) — HTTP routes, pagination, container image report, and MCP tools
- [docs/operations.md](docs/operations.md) — controller prerequisites, systemd unit, and playbook checks

## Status and known limits

LocalIRS is stable for small Linux fleets (with partial FreeBSD support) and its HTTP API (`/api/v1/*`) and sweep document schema (`localirs.sweep.v1`) are versioned.

> [!WARNING]
> **LocalIRS cannot monitor itself.** If the controller host, local network, PostgreSQL, or LocalIRS fails, no alert is sent. Point an external watcher on another machine at `GET /healthz/watch` (exposed on its own port via `watch_address` in `playbooks/alerts.yml`), which returns `200` with `"ok": true` when sweeps and phone alerts work and `503` otherwise, without exposing fleet details.

- **Platform scope:** Full checks target Linux hosts with Python and passwordless `sudo`. FreeBSD hosts (`localirs_platform: freebsd`) are supported with unprivileged collectors and a narrow `sudo` rule for service status, without Docker or package-update checks ([docs/sweeps.md](docs/sweeps.md#freebsd)).
- **Inside-out visibility only:** Checks inspect hosts over Ansible; LocalIRS does not test external network reachability (such as remote VPN connectivity) or hypervisor backup jobs.
- **Startup-loaded YAML:** `playbooks/alerts.yml` and `playbooks/maintenance.yml` are read once on startup. Invalid YAML or a service referencing a host absent from `playbooks/inventory.yml` aborts startup.
- **Separate image report:** `image_cve` and `image_stale` findings are excluded from `GET /api/v1/findings` unless filtered explicitly with `check=`; use `GET /api/v1/reports/images` instead.

## Development

Run the full check suite (Go tests, PostgreSQL integration tests, playbook shell/static checks, and architecture map verification):

```bash
gofmt -l .
go vet ./...
go test ./...
docker compose up -d --wait postgres
LOCALIRS_TEST_DATABASE_URL='postgres://localirs:localirs@127.0.0.1:55433/localirs?sslmode=disable' \
  go test -tags=integration ./...
sh playbooks/tests/run-slow-shell-tests.sh
sh playbooks/tests/run-deploy-shell-tests.sh
sh playbooks/tests/run-image-controller-fake-tool-tests.sh
python3 playbooks/tests/check-slow-collectors-static.py
python3 tests/test_architecture.py
```

See [docs/development.md](docs/development.md) for architecture map rules and ingest benchmarks, and [docs/history.md](docs/history.md) for migration history and rollback notes.

## License

MIT — see [LICENSE](LICENSE).
