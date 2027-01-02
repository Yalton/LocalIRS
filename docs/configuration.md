# Configuration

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
  [alerts.md](alerts.md#planned-restarts).
- `LOCALIRS_ALERTS_PATH` -- the alerts file, read once at startup. Defaults to
  `playbooks/alerts.yml`, which ships with the deploy. Without the file no
  service is watched by name, and the start log says so. A file that does not
  parse, or that names a machine the inventory does not have, stops startup.
  See [alerts.md](alerts.md).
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
  with an error that names the setting. See [sweeps.md](sweeps.md).

## Phone messages

Settings, all off unless both `LOCALIRS_NTFY_URL` and `LOCALIRS_NTFY_TOPIC` are
set (one alone logs a warning at start):

- `LOCALIRS_NTFY_URL` -- the ntfy server, such as `https://ntfy.example.com`.
- `LOCALIRS_NTFY_TOPIC` -- the topic to publish to.
- `LOCALIRS_NTFY_TOKEN` -- optional access token, sent as
  `Authorization: Bearer`. Never logged.
- `LOCALIRS_NTFY_CHECKS` -- comma-separated checks whose critical findings
  alert. Default:
  `host_unreachable,disk_pressure,oom_kill,zpool_health`.
  Important services do not depend on it.
- `LOCALIRS_NTFY_INTERVAL` -- how often to look, a Go duration of at least
  `1s`. Default `60s`.
- `LOCALIRS_NTFY_COOLDOWN` -- the least time between two messages for the same
  host and check, so that 50 killed processes in an hour are one message.
  Default `6h`; `0` sends every finding. What it holds back is sent, as one
  message, when it ends. It never applies to a service or a machine that is
  down.

## Messages to an agent

A service in `playbooks/alerts.yml` with `send_to: agent` or `send_to: both`
tells an agent through the mail service of Vapula. Settings, off unless all
three are set (some of them, or none while a service asks for an agent, logs a
warning at start):

- `LOCALIRS_MAIL_URL` -- the mail service's MCP address, such as
  `http://mail.example.com:8800/mail-mcp`.
- `LOCALIRS_MAIL_MAILBOX` -- the mailbox that receives the messages.
- `LOCALIRS_MAIL_TOKEN` -- the token of a Vapula client of its own, which needs
  one standing mailbox and no other rights. Never logged. To make one, run
  `vapula client-token localirs --repo localirs/none` on the Vapula server and
  add the client `localirs` to its `api-clients.json`.

The ntfy settings above must be there too, because the phone is told when a
message cannot be mailed. To reach an agent another way, write another
`notify.Sender` (`internal/notify/notifier.go`); Vapula's is in
`internal/notify/vapula.go`.

## Maintenance windows

Each window declares a host glob (the same `*`/`?` semantics as suppression
rules), the wall-clock time it opens in an IANA timezone, and when it
recurs: either `every_days` N from an `anchor` date, or a `days` day-of-month
rule (`odd`, `even`, or a list like `1,15` -- cron's day-of-month semantics,
so `odd` matches cron's `*/2` and restarts at 1 each month). `duration` (Go
duration, default `1h`) is how long it stays open. The file is read once at
startup (`LOCALIRS_MAINTENANCE_PATH`); editing it takes effect on the next
restart.

A setting that this build does not read is ignored, so an old environment file
still starts the service.
