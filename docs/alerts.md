# Alerts and maintenance

LocalIRS sends notifications for important service outages, unreachable hosts,
collection blind spots, and selected critical findings.

## Configuring watched services

Edit `playbooks/alerts.yml` to declare which services alert, how long they must
be down before alerting, and who is notified. LocalIRS reads this file once at
startup (`LOCALIRS_ALERTS_PATH`). A syntax error or a service referencing a
machine missing from `playbooks/inventory.yml` stops startup so typos do not
leave services unwatched.

Top-level keys:

- `timezone` -- IANA timezone used for timestamps in alert messages.
- `wait` -- how long a service or host must remain down before an alert fires
  (default `5m`, which is two consecutive fast sweeps).
- `blind_after` -- how long Docker or systemd on a host may be unavailable
  before LocalIRS alerts that it cannot inspect the services there (default
  `1h`).
- `remind_every` -- how often to repeat an alert while the problem remains open
  (default `24h`).
- `watch_address` -- optional listen address (for example `0.0.0.0:8091`) that
  exposes `GET /healthz/watch` on its own listener for an external watcher.
- `services` -- list of watched services, each with:
  - `name`: display name used in alert messages.
  - `machine`: host name as spelled in `playbooks/inventory.yml`.
  - `look_for`: one or more `container <name>` or `unit <name>.service`
    entries. The service is considered down if any entry is missing, stopped,
    failing its health check, or restarting repeatedly.
  - `alert`: `on` or `off`.
  - `send_to`: optional routing target (`phone`, `agent`, or `both`; default
    `phone`).
  - `first_step`: short runbook instruction included in the alert message.
  - `wait`: optional per-service override for services that start slowly.
- `stopped_on_purpose` -- list of container names that are expected to stay
  stopped and should not open `container_state` findings.

## What sends a message

- **An important service is down.** One of its containers or systemd units is
  missing, stopped, failing its health check, or restarting repeatedly.
- **A machine does not answer.** Applies to every host in
  `playbooks/inventory.yml`. The alert names the important services on that
  host, and those services do not send separate alerts while the host is down.
- **LocalIRS cannot inspect a host.** Docker or systemd has been unavailable
  for `blind_after`, so services on that host cannot be verified.
- **Critical findings in `LOCALIRS_NTFY_CHECKS`.** By default:
  `host_unreachable`, `disk_pressure` (92% full), `oom_kill`, and
  `zpool_health` (unhealthy pool or 92% full).

Each message includes what is wrong, when it started, which machine is
affected, and `first_step`. A recovery message is sent when the condition
clears, and one reminder is sent every `remind_every` while it remains open.
OOM kills are point-in-time events rather than ongoing states, so they have
neither recovery messages nor reminders. More than five alerts at once are
combined into a single summary.

## Phone or agent delivery

`send_to` on a service controls who receives its alerts:

- `phone` (default) -- sent through ntfy (`LOCALIRS_NTFY_*`).
- `agent` -- sent to a configured agent mailbox (`LOCALIRS_MAIL_*`).
- `both` -- sent to both channels.

Only named services support `send_to`. Host-unreachable and blind-spot alerts
always go to the phone, because a host outage may also take down the agent or
its mail service. If an agent mailbox message cannot be delivered, LocalIRS
falls back to the phone and delivers to the agent once mail recovers. Whoever
received the outage alert receives the recovery alert. See
[configuration.md](configuration.md) for the `LOCALIRS_NTFY_*` and
`LOCALIRS_MAIL_*` settings.

## What never sends a message

- **Short restarts or deploys.** A service or host must stay down across two
  consecutive sweeps and at least `wait`.
- **Planned restarts** covered by a maintenance window or manual suppression.
- **Warning-level, acknowledged, or suppressed findings.**
- **Container image findings** (`image_cve`, `image_stale`) and other daily
  sweep findings except `zpool_health`. Those belong in reports rather than
  pages.

## Planned restarts

Recurring planned restarts go in `playbooks/maintenance.yml` (see
[configuration.md](configuration.md#maintenance-windows) for schedule syntax).
During an open window, `host_unreachable` findings and watched service alerts
on matching hosts are recorded as suppressed; anything still down after the
window closes alerts on the next sweep.

For a one-off restart, create a temporary suppression through the API:

```bash
curl -fsS -X POST http://127.0.0.1:8090/api/v1/suppressions \
  -H "Authorization: Bearer $LOCALIRS_AUTH_TOKEN" \
  -d '{"host":"web1","check":"*","subject":"*","until":"2027-01-01T05:00:00Z","note":"planned restart"}'
```

Use `*` for both `check` and `subject`. Suppressing `host_unreachable` alone
does not silence alerts for the services running on that host.

## Watching LocalIRS itself

LocalIRS cannot alert on the failure of a component it depends on:

| What is down | What you get |
| --- | --- |
| The controller host or its hypervisor | Nothing from LocalIRS |
| The local network or internet connection | Nothing from LocalIRS |
| The ntfy server | No phone alerts until it returns; open alerts are sent once reachable |
| The agent mail service | Phone receives those alerts instead |
| LocalIRS itself or its PostgreSQL database | Nothing from LocalIRS |

Point an external watcher on another machine at `GET /healthz/watch`. It
requires no bearer token, exposes no fleet data, and returns `200` with
`"ok": true` while sweeps are current, the database is readable, and phone
alerts are working. It returns `503` with a `problems` array when a sweep is
overdue, PostgreSQL cannot be queried, or ntfy delivery has been failing for
more than 10 minutes. Set `watch_address` in `playbooks/alerts.yml` to expose
only `/healthz/watch` on a separate port while keeping the findings API on
loopback.
