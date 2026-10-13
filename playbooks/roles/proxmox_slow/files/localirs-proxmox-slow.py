#!/usr/bin/env python3

from __future__ import annotations

import json
import math
import os
import re
import subprocess
import sys
import tempfile
import time
from datetime import UTC, datetime
from pathlib import Path
from typing import Any
from urllib.parse import quote, urlencode


VMID_MAPPING_UNAVAILABLE = "proxmox VMID mapping unavailable"
BACKUP_SCHEDULE_UNAVAILABLE = "proxmox backup schedule unavailable"
BACKUP_HISTORY_UNAVAILABLE = "proxmox backup history unavailable"
STORAGE_DATA_UNAVAILABLE = "proxmox storage data unavailable"
STORAGE_NODE_MISSING = "proxmox storage node missing from inventory"
STORAGE_PCT_UNAVAILABLE = "proxmox storage percentage unavailable"
# Added to a job's largest schedule gap to get a guest's allowed backup age.
# last_success_at is when the guest's own backup finished, so the grace has
# to absorb week-to-week drift in when a long all-guest job reaches it: the
# weekly godmachine job runs ~18h, so a guest late in it moves by hours
# whenever the job starts late or runs slower. Overridable per run with the
# backup_grace_seconds input (LOCALIRS_SLOW_PROXMOX_BACKUP_GRACE_SECONDS).
DEFAULT_BACKUP_GRACE_SECONDS = 26 * 60 * 60
DAY_INDEX = {
    "mon": 0,
    "tue": 1,
    "wed": 2,
    "thu": 3,
    "fri": 4,
    "sat": 5,
    "sun": 6,
}
DISABLED_STRINGS = {"0", "false", "no", "off", "disabled"}
HISTORY_PAGE_SIZE = 500
LOG_PAGE_SIZE = 5000
# Task history older than this many schedule windows is not read: a guest
# whose newest success is older than that is stale either way.
HISTORY_LOOKBACK_WINDOWS = 2
MIN_HISTORY_LOOKBACK_SECONDS = 14 * 24 * 60 * 60
FINISHED_BACKUP_RE = re.compile(r"Finished Backup of VM ([0-9]+) \(([0-9]+):([0-9]{2}):([0-9]{2})\)")
STARTING_BACKUP_RE = re.compile(r"Starting Backup of VM ([0-9]+) ")
BACKUP_STARTED_AT_RE = re.compile(r"Backup started at ([0-9]{4}-[0-9]{2}-[0-9]{2} [0-9]{2}:[0-9]{2}:[0-9]{2})")


class EndpointUnavailable(Exception):
    pass


def read_payload(path: Path) -> dict[str, Any]:
    payload = json.loads(path.read_text(encoding="utf-8"))
    if not isinstance(payload, dict):
        raise ValueError("payload must be a JSON object")
    return payload


def require_string(payload: dict[str, Any], key: str) -> str:
    value = payload.get(key)
    if not isinstance(value, str) or not value.strip():
        raise ValueError(f"{key} must be a non-empty string")
    return value.strip()


def require_positive_int(payload: dict[str, Any], key: str, *, default: int | None = None) -> int:
    value = payload.get(key, default)
    if not isinstance(value, int) or value <= 0:
        raise ValueError(f"{key} must be a positive integer")
    return value


def require_guest_vmid_map(payload: dict[str, Any]) -> dict[str, int]:
    value = payload.get("guest_vmid_by_host")
    if not isinstance(value, dict):
        raise ValueError("guest_vmid_by_host must be an object")
    guests: dict[str, int] = {}
    for host, vmid in value.items():
        if not isinstance(host, str) or not host.strip():
            raise ValueError("guest_vmid_by_host contains an invalid host")
        if not isinstance(vmid, int) or vmid <= 0:
            raise ValueError("guest_vmid_by_host contains an invalid vmid")
        guests[host] = vmid
    return guests


def require_node_hosts(payload: dict[str, Any]) -> list[str]:
    value = payload.get("node_hosts")
    if not isinstance(value, list):
        raise ValueError("node_hosts must be a list")
    nodes: list[str] = []
    for item in value:
        if not isinstance(item, str) or not item.strip():
            raise ValueError("node_hosts contains an invalid host")
        nodes.append(item.strip())
    return nodes


def make_unavailable_by_host(hosts: list[str], reason: str) -> dict[str, dict[str, str]]:
    return {host: {"status": "unavailable", "reason": reason} for host in hosts}


def endpoint_url(api_url: str, path: str, query: dict[str, Any] | None = None) -> str:
    base = api_url.rstrip("/")
    if not path.startswith("/"):
        path = "/" + path
    url = base + path
    if query:
        url = f"{url}?{urlencode(query)}"
    return url


def fetch_endpoint(
    *,
    api_url: str,
    token_id: str,
    token_secret: str,
    ca_file: str,
    timeout_seconds: int,
    connect_timeout_seconds: int,
    path: str,
    query: dict[str, Any] | None = None,
    unavailable_reason: str,
) -> Any:
    url = endpoint_url(api_url, path, query)
    config_path: str | None = None
    try:
        with tempfile.NamedTemporaryFile("w", encoding="utf-8", delete=False) as config_file:
            config_path = config_file.name
            os.fchmod(config_file.fileno(), 0o600)
            config_file.write("silent\n")
            config_file.write("fail\n")
            config_file.write(f"connect-timeout = {connect_timeout_seconds}\n")
            config_file.write(f"max-time = {timeout_seconds}\n")
            config_file.write(f"cacert = {json.dumps(ca_file)}\n")
            config_file.write(f'header = {json.dumps(f"Authorization: PVEAPIToken={token_id}={token_secret}")}\n')
            config_file.write(f"url = {json.dumps(url)}\n")
        result = subprocess.run(
            ["curl", "--config", config_path],
            check=False,
            capture_output=True,
            text=True,
        )
    except OSError as exc:
        raise EndpointUnavailable(unavailable_reason) from exc
    finally:
        if config_path is not None:
            try:
                os.unlink(config_path)
            except OSError:
                pass
    if result.returncode != 0:
        raise EndpointUnavailable(unavailable_reason)
    try:
        decoded = json.loads(result.stdout)
    except json.JSONDecodeError as exc:
        raise EndpointUnavailable(unavailable_reason) from exc
    if not isinstance(decoded, dict) or "data" not in decoded:
        raise EndpointUnavailable(unavailable_reason)
    return decoded["data"]


def coerce_int(value: Any) -> int | None:
    if isinstance(value, bool):
        return None
    if isinstance(value, int):
        return value
    if isinstance(value, float) and math.isfinite(value) and value.is_integer():
        return int(value)
    if isinstance(value, str) and re.fullmatch(r"[0-9]+", value.strip()):
        return int(value.strip())
    return None


def parse_time_token(raw: str) -> int | None:
    token = raw.strip()
    hour_only = re.fullmatch(r"([0-1]?[0-9]|2[0-3])", token)
    if hour_only is not None:
        return int(hour_only.group(1)) * 60
    match = re.fullmatch(r"([0-1]?[0-9]|2[0-3]):([0-5][0-9])", token)
    if match is None:
        return None
    return int(match.group(1)) * 60 + int(match.group(2))


def parse_minute_token(raw: str) -> int | None:
    token = raw.strip()
    match = re.fullmatch(r"([0-5]?[0-9])", token)
    if match is None:
        return None
    return int(match.group(1))


def parse_day_expr(raw: str) -> list[int] | None:
    token = raw.strip().lower()
    if token in {"daily", "*"}:
        return list(range(7))
    if token == "weekly":
        return [0]

    days: list[int] = []
    for part in token.split(","):
        part = part.strip()
        if not part:
            return None
        if ".." in part:
            start_raw, end_raw = part.split("..", 1)
            start = DAY_INDEX.get(start_raw)
            end = DAY_INDEX.get(end_raw)
            if start is None or end is None:
                return None
            index = start
            while True:
                days.append(index)
                if index == end:
                    break
                index = (index + 1) % 7
        else:
            day = DAY_INDEX.get(part)
            if day is None:
                return None
            days.append(day)
    return sorted(set(days))


def parse_schedule_window(schedule: str, grace_seconds: int = DEFAULT_BACKUP_GRACE_SECONDS) -> int | None:
    # Keep this evaluator intentionally narrow: it supports the Proxmox forms
    # LocalIRS relies on in fixtures and production (`daily`/`weekly`, explicit
    # day expressions like `mon..fri`, hour or HH:MM times, and same-day /N repeats).
    normalized = " ".join(schedule.strip().lower().split())
    if not normalized:
        return None

    if normalized in {"daily", "weekly", "*"}:
        day_values = parse_day_expr(normalized)
        if day_values is None:
            return None
        time_specs = "0:00"
    else:
        parts = normalized.split(" ", 1)
        if len(parts) == 1:
            day_values = list(range(7))
            time_specs = parts[0]
        else:
            day_values = parse_day_expr(parts[0])
            if day_values is None:
                return None
            time_specs = parts[1]

    time_values: set[int] = set()
    for raw_time in time_specs.split(","):
        spec = raw_time.strip()
        if not spec:
            return None
        base_time, separator, repeat_every = spec.partition("/")
        start_minute = parse_time_token(base_time)
        if not separator:
            if start_minute is None:
                return None
            time_values.add(start_minute)
            continue
        interval_minutes = coerce_int(repeat_every)
        if interval_minutes is None or interval_minutes <= 0:
            return None
        if ":" in base_time:
            if start_minute is None:
                return None
            next_hour = ((start_minute // 60) + 1) * 60
            minute = start_minute
            while minute < next_hour:
                time_values.add(minute)
                minute += interval_minutes
            continue

        start_minute_of_hour = parse_minute_token(base_time)
        if start_minute_of_hour is None:
            return None
        for hour in range(24):
            minute = hour * 60 + start_minute_of_hour
            next_hour = (hour + 1) * 60
            while minute < next_hour:
                time_values.add(minute)
                minute += interval_minutes

    offsets = sorted({day * 24 * 60 + minute for day in day_values for minute in time_values})
    if not offsets:
        return None

    full_cycle_minutes = 7 * 24 * 60
    gaps = []
    for index, current in enumerate(offsets):
        nxt = offsets[(index + 1) % len(offsets)]
        if index == len(offsets) - 1:
            nxt += full_cycle_minutes
        gaps.append(nxt - current)
    return max(gaps) * 60 + grace_seconds


def parse_vmid_set(value: Any) -> set[int]:
    if isinstance(value, bool):
        return set()
    if isinstance(value, int):
        return {value} if value > 0 else set()
    if isinstance(value, str):
        matches = set()
        for part in re.split(r"[\s,;]+", value.strip()):
            if not part:
                continue
            parsed = coerce_int(part)
            if parsed is not None and parsed > 0:
                matches.add(parsed)
        return matches
    if isinstance(value, list):
        matches: set[int] = set()
        for item in value:
            matches.update(parse_vmid_set(item))
        return matches
    return set()


def job_is_enabled(item: dict[str, Any]) -> bool:
    enabled = item.get("enabled")
    if enabled is None:
        return True
    if isinstance(enabled, bool):
        return enabled
    if isinstance(enabled, int):
        return enabled != 0
    if isinstance(enabled, str):
        return enabled.strip().lower() not in DISABLED_STRINGS
    return True


def parse_job_vmids(item: dict[str, Any], guest_vmids: set[int]) -> set[int]:
    if not job_is_enabled(item):
        return set()

    include_all = item.get("all") in (1, "1", True)
    matched_vmids = set(guest_vmids) if include_all else parse_vmid_set(item.get("vmid"))
    matched_vmids &= guest_vmids
    excluded_vmids = parse_vmid_set(item.get("exclude"))
    return matched_vmids - excluded_vmids


def normalize_vm_map(data: Any) -> dict[int, str]:
    if not isinstance(data, list):
        raise EndpointUnavailable(VMID_MAPPING_UNAVAILABLE)
    mapping: dict[int, str] = {}
    for item in data:
        if not isinstance(item, dict):
            continue
        vmid = coerce_int(item.get("vmid"))
        node = item.get("node")
        if vmid is None or vmid <= 0 or not isinstance(node, str) or not node.strip():
            continue
        mapping[vmid] = node.strip()
    return mapping


def normalize_schedule_windows(
    data: Any, guest_vmids: set[int], grace_seconds: int = DEFAULT_BACKUP_GRACE_SECONDS
) -> dict[int, int]:
    if not isinstance(data, list):
        raise EndpointUnavailable(BACKUP_SCHEDULE_UNAVAILABLE)
    windows: dict[int, int] = {}
    for item in data:
        if not isinstance(item, dict):
            continue
        matched_vmids = parse_job_vmids(item, guest_vmids)
        if not matched_vmids:
            continue
        schedule = item.get("schedule")
        if not isinstance(schedule, str):
            continue
        window = parse_schedule_window(schedule, grace_seconds)
        if window is None or window <= 0:
            continue
        for vmid in matched_vmids:
            current = windows.get(vmid)
            if current is None or window < current:
                windows[vmid] = window
    return windows


def format_epoch(seconds: int) -> str:
    return datetime.fromtimestamp(seconds, tz=UTC).replace(microsecond=0).isoformat().replace("+00:00", "Z")


def parse_task_vmid(item: dict[str, Any]) -> int | None:
    """Return the guest a single-guest vzdump task backed up.

    A scheduled job that covers several guests runs as one task whose id is
    empty; its per-guest results are only in the task log.
    """
    raw_id = item.get("id")
    if isinstance(raw_id, int) and raw_id > 0:
        return raw_id
    if isinstance(raw_id, str):
        text = raw_id.strip()
        if text.isdigit() and int(text) > 0:
            return int(text)
        match = re.fullmatch(r"(?:qemu|lxc)/([0-9]+)", text)
        if match is not None:
            return int(match.group(1))
    return None


def parse_log_successes(lines: list[str], task_start: int, task_end: int) -> dict[int, int]:
    """Map each guest the vzdump log reports as finished to its finish time.

    The log has no machine timestamps. Each guest's "Backup started at" line
    is node-local wall time; its offset from UTC is recovered from the first
    such line against the task's own start epoch (rounded to 15 minutes),
    and the guest's finish is its start plus the duration on its "Finished
    Backup" line. A guest without a start line falls back to the task end.
    A guest whose backup failed has no "Finished Backup" line and is skipped.
    """
    offset: int | None = None
    current_vmid: int | None = None
    started_local: dict[int, int] = {}
    finished: dict[int, int] = {}
    for line in lines:
        starting = STARTING_BACKUP_RE.search(line)
        if starting is not None:
            current_vmid = int(starting.group(1))
            continue
        started = BACKUP_STARTED_AT_RE.search(line)
        if started is not None and current_vmid is not None:
            naive = datetime.strptime(started.group(1), "%Y-%m-%d %H:%M:%S").replace(tzinfo=UTC)
            local_seconds = int(naive.timestamp())
            if offset is None:
                offset = round((local_seconds - task_start) / 900) * 900
            started_local[current_vmid] = local_seconds
            continue
        done = FINISHED_BACKUP_RE.search(line)
        if done is not None:
            vmid = int(done.group(1))
            duration = int(done.group(2)) * 3600 + int(done.group(3)) * 60 + int(done.group(4))
            if vmid in started_local and offset is not None:
                finished[vmid] = min(started_local[vmid] - offset + duration, task_end)
            else:
                finished[vmid] = task_end
    return finished


def fetch_task_log(*, node: str, upid: str, **api: Any) -> list[str]:
    lines: list[str] = []
    start = 0
    while True:
        data = fetch_endpoint(
            **api,
            path=f"/nodes/{quote(node, safe='')}/tasks/{quote(upid, safe='')}/log",
            query={"start": start, "limit": LOG_PAGE_SIZE},
            unavailable_reason=BACKUP_HISTORY_UNAVAILABLE,
        )
        if not isinstance(data, list):
            raise EndpointUnavailable(BACKUP_HISTORY_UNAVAILABLE)
        for item in data:
            if isinstance(item, dict) and isinstance(item.get("t"), str):
                lines.append(item["t"])
        if len(data) < LOG_PAGE_SIZE:
            return lines
        start += len(data)


def fetch_node_latest_backups(*, node: str, wanted: set[int], since: int, **api: Any) -> dict[int, int]:
    """Newest successful backup per wanted guest from one node's task history.

    /cluster/tasks takes no filters on PVE 9 and only returns recent tasks,
    so history comes from /nodes/{node}/tasks, newest first. A single-guest
    task with status OK counts for its guest; a multi-guest job task is
    resolved through its log, so one failed guest does not hide the others'
    successes. Paging stops once every wanted guest has a success.
    """
    latest: dict[int, int] = {}
    page_start = 0
    seen_pages: set[str] = set()
    while True:
        data = fetch_endpoint(
            **api,
            path=f"/nodes/{quote(node, safe='')}/tasks",
            query={
                "typefilter": "vzdump",
                "since": since,
                "start": page_start,
                "limit": HISTORY_PAGE_SIZE,
            },
            unavailable_reason=BACKUP_HISTORY_UNAVAILABLE,
        )
        if not isinstance(data, list):
            raise EndpointUnavailable(BACKUP_HISTORY_UNAVAILABLE)
        page_fingerprint = json.dumps(data, sort_keys=True, separators=(",", ":"))
        if page_fingerprint in seen_pages:
            raise EndpointUnavailable(BACKUP_HISTORY_UNAVAILABLE)
        seen_pages.add(page_fingerprint)

        for item in data:
            if not isinstance(item, dict):
                continue
            task_end = coerce_int(item.get("endtime"))
            task_start = coerce_int(item.get("starttime"))
            status = item.get("status")
            if task_end is None or task_end <= 0 or not isinstance(status, str):
                continue
            vmid = parse_task_vmid(item)
            if vmid is not None:
                if status == "OK" and vmid in wanted and task_end > latest.get(vmid, 0):
                    latest[vmid] = task_end
                continue
            upid = item.get("upid")
            if not isinstance(upid, str) or not upid or wanted <= set(latest):
                continue
            successes = parse_log_successes(
                fetch_task_log(node=node, upid=upid, **api),
                task_start if task_start is not None else task_end,
                task_end,
            )
            for guest, finished_at in successes.items():
                if guest in wanted and finished_at > latest.get(guest, 0):
                    latest[guest] = finished_at

        if wanted <= set(latest) or len(data) < HISTORY_PAGE_SIZE:
            return latest
        page_start += len(data)


def fetch_latest_backups(
    *,
    api_url: str,
    token_id: str,
    token_secret: str,
    ca_file: str,
    timeout_seconds: int,
    connect_timeout_seconds: int,
    vmids_by_node: dict[str, set[int]],
    lookback_seconds: int,
    now: int | None = None,
) -> dict[int, str]:
    api = {
        "api_url": api_url,
        "token_id": token_id,
        "token_secret": token_secret,
        "ca_file": ca_file,
        "timeout_seconds": timeout_seconds,
        "connect_timeout_seconds": connect_timeout_seconds,
    }
    since = (int(time.time()) if now is None else now) - lookback_seconds
    latest: dict[int, str] = {}
    for node in sorted(vmids_by_node):
        found = fetch_node_latest_backups(node=node, wanted=vmids_by_node[node], since=since, **api)
        for vmid, finished_at in found.items():
            latest[vmid] = format_epoch(finished_at)
    return latest


def coerce_pct(item: dict[str, Any]) -> int | None:
    direct = coerce_int(item.get("pct"))
    if direct is not None and 0 <= direct <= 100:
        return direct
    used = coerce_int(item.get("disk"))
    maxdisk = coerce_int(item.get("maxdisk"))
    if used is None or maxdisk is None or maxdisk <= 0:
        return None
    pct = math.floor((used * 100) / maxdisk)
    if 0 <= pct <= 100:
        return pct
    return None


def normalize_storage(
    data: Any,
    node_hosts: list[str],
) -> tuple[dict[str, dict[str, Any]], list[dict[str, str]]]:
    if not isinstance(data, list):
        raise EndpointUnavailable(STORAGE_DATA_UNAVAILABLE)

    storage_by_host: dict[str, dict[str, Any]] = {
        host: {"status": "ok", "data": {"applicable": True, "datastores": [], "unavailable": []}}
        for host in node_hosts
    }
    controller_unavailable: list[dict[str, str]] = []
    known_nodes = set(node_hosts)

    for item in data:
        if not isinstance(item, dict):
            continue
        node = item.get("node")
        storage = item.get("storage")
        if not isinstance(node, str) or not node.strip():
            continue
        node = node.strip()
        storage_name = storage.strip() if isinstance(storage, str) else ""

        if node not in known_nodes:
            controller_unavailable.append(
                {
                    "check": "proxmox_storage",
                    "node": node,
                    "storage": storage_name,
                    "reason": STORAGE_NODE_MISSING,
                }
            )
            continue

        pct = coerce_pct(item)
        if not storage_name or pct is None:
            storage_by_host[node]["data"]["unavailable"].append(
                {
                    "node": node,
                    "storage": storage_name,
                    "reason": STORAGE_PCT_UNAVAILABLE,
                }
            )
            continue

        storage_by_host[node]["data"]["datastores"].append(
            {
                "node": node,
                "storage": storage_name,
                "pct": pct,
            }
        )

    return storage_by_host, controller_unavailable


def collect(payload: dict[str, Any]) -> dict[str, Any]:
    api_url = require_string(payload, "api_url")
    if not api_url.startswith("https://"):
        raise ValueError("api_url must use https")
    token_id = require_string(payload, "token_id")
    token_secret = require_string(payload, "token_secret")
    ca_file = require_string(payload, "ca_file")
    timeout_seconds = require_positive_int(payload, "timeout_seconds")
    connect_timeout_seconds = require_positive_int(payload, "connect_timeout_seconds", default=5)
    backup_grace_seconds = require_positive_int(payload, "backup_grace_seconds", default=DEFAULT_BACKUP_GRACE_SECONDS)
    guest_vmid_by_host = require_guest_vmid_map(payload)
    node_hosts = require_node_hosts(payload)

    guest_hosts = list(guest_vmid_by_host.keys())
    guest_vmids = set(guest_vmid_by_host.values())

    backup_by_host: dict[str, dict[str, Any]]
    storage_by_host: dict[str, dict[str, Any]]
    controller_unavailable: list[dict[str, str]] = []

    try:
        vm_map = normalize_vm_map(
            fetch_endpoint(
                api_url=api_url,
                token_id=token_id,
                token_secret=token_secret,
                ca_file=ca_file,
                timeout_seconds=timeout_seconds,
                connect_timeout_seconds=connect_timeout_seconds,
                path="/cluster/resources",
                query={"type": "vm"},
                unavailable_reason=VMID_MAPPING_UNAVAILABLE,
            )
        )
    except EndpointUnavailable:
        backup_by_host = make_unavailable_by_host(guest_hosts, VMID_MAPPING_UNAVAILABLE)
    else:
        try:
            schedule_windows = normalize_schedule_windows(
                fetch_endpoint(
                    api_url=api_url,
                    token_id=token_id,
                    token_secret=token_secret,
                    ca_file=ca_file,
                    timeout_seconds=timeout_seconds,
                    connect_timeout_seconds=connect_timeout_seconds,
                    path="/cluster/backup",
                    unavailable_reason=BACKUP_SCHEDULE_UNAVAILABLE,
                ),
                guest_vmids,
                backup_grace_seconds,
            )
        except EndpointUnavailable:
            backup_by_host = make_unavailable_by_host(guest_hosts, BACKUP_SCHEDULE_UNAVAILABLE)
        else:
            # A guest's backup history lives on the PVE node that runs it.
            # That node need not be an inventory host: LocalIRS monitors the
            # guests, and the PVE nodes are reached only through the API.
            vmids_by_node: dict[str, set[int]] = {}
            for vmid in guest_vmids:
                node = vm_map.get(vmid)
                if node is not None and vmid in schedule_windows:
                    vmids_by_node.setdefault(node, set()).add(vmid)
            lookback_seconds = max(
                [MIN_HISTORY_LOOKBACK_SECONDS, *(HISTORY_LOOKBACK_WINDOWS * w for w in schedule_windows.values())]
            )
            try:
                latest_backups = fetch_latest_backups(
                    api_url=api_url,
                    token_id=token_id,
                    token_secret=token_secret,
                    ca_file=ca_file,
                    timeout_seconds=timeout_seconds,
                    connect_timeout_seconds=connect_timeout_seconds,
                    vmids_by_node=vmids_by_node,
                    lookback_seconds=lookback_seconds,
                )
            except EndpointUnavailable:
                backup_by_host = make_unavailable_by_host(guest_hosts, BACKUP_HISTORY_UNAVAILABLE)
            else:
                backup_by_host = {}
                for host, vmid in guest_vmid_by_host.items():
                    node = vm_map.get(vmid)
                    if node is None:
                        backup_by_host[host] = {"status": "unavailable", "reason": VMID_MAPPING_UNAVAILABLE}
                        continue
                    expected_within_seconds = schedule_windows.get(vmid)
                    if expected_within_seconds is None:
                        backup_by_host[host] = {"status": "unavailable", "reason": BACKUP_SCHEDULE_UNAVAILABLE}
                        continue
                    backup_by_host[host] = {
                        "status": "ok",
                        "data": {
                            "applicable": True,
                            "vmid": vmid,
                            "node": node,
                            "last_success_at": latest_backups.get(vmid, ""),
                            "expected_within_seconds": expected_within_seconds,
                        },
                    }

    try:
        storage_by_host, controller_unavailable = normalize_storage(
            fetch_endpoint(
                api_url=api_url,
                token_id=token_id,
                token_secret=token_secret,
                ca_file=ca_file,
                timeout_seconds=timeout_seconds,
                connect_timeout_seconds=connect_timeout_seconds,
                path="/cluster/resources",
                query={"type": "storage"},
                unavailable_reason=STORAGE_DATA_UNAVAILABLE,
            ),
            node_hosts,
        )
    except EndpointUnavailable:
        storage_by_host = make_unavailable_by_host(node_hosts, STORAGE_DATA_UNAVAILABLE)
        controller_unavailable = []

    return {
        "backup_by_host": backup_by_host,
        "storage_by_host": storage_by_host,
        "controller_unavailable": controller_unavailable,
    }


def main() -> int:
    if len(sys.argv) != 2:
        print("usage: localirs-proxmox-slow.py <input-json>", file=sys.stderr)
        return 2
    try:
        payload = read_payload(Path(sys.argv[1]))
        result = collect(payload)
    except Exception:
        print("proxmox controller processing failed", file=sys.stderr)
        return 1
    json.dump(result, sys.stdout, separators=(",", ":"))
    sys.stdout.write("\n")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
