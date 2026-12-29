# API

Every route below needs `Authorization: Bearer <token>`. The operator token
(`LOCALIRS_AUTH_TOKEN`) may do everything. The reader token
(`LOCALIRS_READ_TOKEN`) may use the `GET` routes and `POST /mcp`, and nothing
else. `GET /healthz` and `GET /healthz/watch` need no token.

```text
GET    /api/v1/findings?host=&check=&status=&severity=&limit=&cursor=
GET    /api/v1/reports/images            the container images, worst first
GET    /api/v1/containers                latest container list per host
POST   /api/v1/findings/{id}/ack         {"note":"..."}
POST   /api/v1/findings/{id}/suppress    {"until":"RFC3339","note":"..."}
GET    /api/v1/suppressions
POST   /api/v1/suppressions              {"host":"*","check":"*","subject":"*","until":"RFC3339","note":"..."}
DELETE /api/v1/suppressions/{id}
POST   /mcp                              JSON-RPC 2.0, read-only tools
```

## Findings

A finding's identity is its host, check and subject. It is `new` in the first
sweep that sees it, then `ongoing`, then `resolved`. `acked` and `suppressed`
are what a person did about it.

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
`dataset_id` (the sweep run's id) as provenance.

Repeated resolve/reopen cycles trigger a 24-hour automatic suppression after
the fourth reopen. Manual suppression rules use simple `*` and `?` patterns
over host, check, and subject. Findings and their events are never
deleted.

`first_seen` is when the finding was first seen. `episode_started_at` is the
same time, except for `disk_pressure`: there it is when the finding last came
back after it had been resolved. `alert_state_event_id` is also filled for
`disk_pressure` only; it changes when such a finding starts, comes back or
changes severity.

## Container images

Findings about container images are not in the findings list unless `check`
names `image_cve` or `image_stale`. There are more of them than of everything
else together, and they do not need the same attention.

`GET /api/v1/reports/images` gathers them, one entry per image:

```json
{
  "images": [
    {"image": "app:1", "hosts": ["web1", "web2"], "critical": 3, "high": 9,
     "outdated": true, "since": "RFC3339"}
  ],
  "not_checked": [
    {"host": "web1", "check": "image_cve", "image": "own:1", "reason": "scan failed"}
  ],
  "as_of": "RFC3339"
}
```

`critical` and `high` count known vulnerabilities that have a fix. `outdated`
means the registry has a newer build under the same tag, so pulling the image
again is an update. `capped` appears when the scan found more than it lists.
What is in `not_checked` may be fine or not. For the single vulnerabilities,
ask the findings list with `check=image_cve` and a host.

## MCP

`POST /mcp` serves the same data to agents over the Model Context Protocol
(streamable HTTP, stateless). Each tool returns the JSON of the route it wraps:

| Tool | Route | Arguments |
|---|---|---|
| `list_findings` | `GET /api/v1/findings` | optional `status`, `host`, `check`, `severity` |
| `image_report` | `GET /api/v1/reports/images` | none |
| `list_containers` | `GET /api/v1/containers` | none |
| `list_suppressions` | `GET /api/v1/suppressions` | none |
| `health` | `GET /healthz` | none |

There is no tool -- and no route reachable through one -- that acks,
suppresses, creates or deletes: the endpoint is read-only by construction. A
smoke test with curl:

```bash
curl -s -H "Authorization: Bearer $LOCALIRS_READ_TOKEN" \
  -d '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_findings","arguments":{"status":"new,ongoing"}}}' \
  http://127.0.0.1:8090/mcp
```
