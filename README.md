# LocalIRS

LocalIRS watches the machines of a homelab. Every five minutes it looks at each
machine over Ansible, and once a day it looks more closely. What is wrong
becomes a *finding*, which agents and tools read over an API. When something
important dies, LocalIRS sends a message to the phone through
[ntfy](https://ntfy.sh) or to an agent's mailbox, and another one when it is
over.

It is one Go program with a PostgreSQL database and a set of Ansible playbooks.

## Messages

**To change which services send a message, edit
[`playbooks/alerts.yml`](playbooks/alerts.yml).** It is a commented list: the
service's name, its machine, what to look for, on or off, who is told, and what
to do first.
Merge the change; the deploy carries it to the server and restarts LocalIRS. No
code changes. A typing mistake, or a machine that is not in the inventory,
fails the checks on the pull request.

What sends a message:

- **An important service is down.** One of its containers or systemd units is
  missing, stopped, failing its own health check, or restarting over and over.
- **A machine does not answer.** This holds for every machine in the inventory.
  The message names the important services on it, and those send nothing of
  their own meanwhile.
- **LocalIRS cannot look.** Docker or systemd on a machine has not answered for
  an hour (`blind_after`), so its services may be fine or down.
- **Another critical finding:** a disk or storage pool that is 92 % full, a pool
  that is not healthy, or a machine that ran out of memory.

Each message says what is wrong, since when, on which machine and what to do
first. A second message says when it is over. While it is not, one reminder a
day follows. A program that was stopped because the memory ran out is an event
and not a state, so it has neither. More than five messages at once go out as
one summary.

### Phone or agent

`send_to` on a service says who is told: `phone` (the default), `agent` or
`both`. Only services have this choice. Everything else goes to the phone: a
machine that does not answer, or one LocalIRS cannot look at, may have taken the
agent or its mail with it. When a message cannot be mailed, the phone gets it
instead, and the agent gets it once its mail works again. Whoever was told that
something is wrong is also told when it is over. The settings are in
[docs/configuration.md](docs/configuration.md).

What never sends a message:

- **A short restart or a deploy.** A service or machine must be found down twice
  in a row and for five minutes (`wait`).
- **A planned restart**; see below.
- Findings that are only a warning, and findings that someone acknowledged or
  silenced.
- Container images with known vulnerabilities, waiting updates, and everything
  else the daily sweep finds, except storage pools. Those are for the reports.

### Planned restarts

A restart that comes back regularly goes in
[`playbooks/maintenance.yml`](playbooks/maintenance.yml). For a single one,
silence the machine until a time:

```sh
curl -fsS -X POST http://127.0.0.1:8090/api/v1/suppressions \
  -H "Authorization: Bearer $LOCALIRS_AUTH_TOKEN" \
  -d '{"host":"web1","check":"*","subject":"*","until":"2027-01-01T05:00:00Z","note":"planned restart"}'
```

Name every check (`*`), as here. A rule for `host_unreachable` alone does not
silence the services on that machine. What is still down when the time ends is
then sent.

### What LocalIRS cannot tell you

LocalIRS cannot report the loss of something it needs itself.

| What is down | What you get |
|---|---|
| The machine LocalIRS runs on (ansibleBox), or the Proxmox server under it | Nothing from LocalIRS |
| The home network, the internet connection, or the whole rack | Nothing from LocalIRS |
| The ntfy server | Nothing on the phone until it is back; then what is still wrong is sent |
| The agent's mail service | The phone gets those messages |
| LocalIRS itself, or its database | Nothing from LocalIRS |

So something on another machine has to watch LocalIRS, and send its message
another way. `GET /healthz/watch` is made for that. It answers `200` with
`"ok": true` while LocalIRS does its job, and `503` with the reasons when the
sweeps are late, the database cannot be read or the ntfy server does not
answer. It needs no token and shows nothing about the fleet. `watch_address` in
`alerts.yml` makes it reachable from other machines. In this homelab the
watcher is meant to be `rack-watch`, on the VPN Pi.

The VPN is seen from inside only: LocalIRS checks that WireGuard and its network
interface are up on `node00`, not that a phone outside can connect.

### Machines that are not covered

LocalIRS covers what is in
[`playbooks/inventory.yml`](playbooks/inventory.yml), and nothing else. Left out
on purpose:

- the Proxmox servers `proxlink`, `godmachine` and `nexus`, which it does not
  log in to;
- `pi-one`, `pi-two`, `kasm` and `proxbox`, which are switched off.

Proxmox backups and Proxmox storage are not covered either. A separate checker
does that (`vzdump-freshness`).

## Findings

```sh
curl -fsS -H "Authorization: Bearer $LOCALIRS_AUTH_TOKEN" \
  'http://127.0.0.1:8090/api/v1/findings?status=new,ongoing'
```

Agents read the same over MCP (`POST /mcp`, tool `list_findings`). Vulnerable
and outdated container images have a report of their own,
`GET /api/v1/reports/images` (tool `image_report`), and are not in this list
unless `check` names them. [docs/api.md](docs/api.md) has every route and tool,
and [docs/sweeps.md](docs/sweeps.md) says what each check looks for.

To keep a container that is stopped on purpose out of the list, name it under
`stopped_on_purpose` in `alerts.yml`.

## Try it

You need Go 1.26, Docker and `curl`. This uses recorded sweeps, so no machine is
contacted:

```sh
docker compose up -d --wait postgres
cp .env.example .env
set -a; . ./.env; set +a
export LOCALIRS_SWEEP_FAST_COMMAND='cat testdata/sweep-fast-fixture.json'
export LOCALIRS_SWEEP_SLOW_COMMAND='cat testdata/sweep-slow-fixture.json'
go run ./cmd/localirs
```

Then, in a second terminal:

```sh
curl -fsS http://127.0.0.1:8090/healthz
curl -fsS -H 'Authorization: Bearer change-me' http://127.0.0.1:8090/api/v1/findings
```

`docker compose down` stops the database and keeps its data.

## Run it on your own machines

LocalIRS runs on the machine that holds your Ansible keys, as the account that
owns them.

1. Put your machines in `playbooks/inventory.yml`, in place of the ones listed
   there, and set `ansible_user` to your login. Each machine needs Python and a
   login that can use `sudo` without a password. Where the name alone does not
   reach a machine, copy `playbooks/inventory.local.example.yml` to
   `playbooks/inventory.local.yml` and put its address there. Git ignores that
   file. Check both with `ansible -i playbooks/inventory.yml -i
   playbooks/inventory.local.yml all -m ping`.
2. Put your services in `playbooks/alerts.yml`, in place of the ones listed
   there (a machine that is not in the inventory stops LocalIRS from starting),
   and your regular restarts in `playbooks/maintenance.yml`.
3. Copy `.env.example`, set `LOCALIRS_AUTH_TOKEN` to a long random value, and
   set `LOCALIRS_NTFY_URL` and `LOCALIRS_NTFY_TOPIC` for the messages. The
   `LOCALIRS_MAIL_` settings are for messages to an agent.
4. Set up the service and the settings of the daily sweep as
   [docs/operations.md](docs/operations.md) describes.
5. Let something on another machine watch `/healthz/watch`.

In this homelab a merge to `master` deploys itself.

## More

- [docs/configuration.md](docs/configuration.md) -- every setting
- [docs/sweeps.md](docs/sweeps.md) -- how sweeps run, and every check
- [docs/api.md](docs/api.md) -- routes, findings, the image report, MCP
- [docs/operations.md](docs/operations.md) -- the server, deploys, playbooks
- [docs/development.md](docs/development.md) -- tests and the architecture map
- [docs/history.md](docs/history.md) -- what changed, and rolling back
