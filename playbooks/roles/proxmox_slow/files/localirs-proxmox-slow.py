#!/usr/bin/env python3

from __future__ import annotations

import json
import math
import os
import re
import subprocess
import sys
import tempfile
from datetime import UTC, datetime
from pathlib import Path
from typing import Any
from urllib.parse import urlencode


VMID_MAPPING_UNAVAILABLE = "proxmox VMID mapping unavailable"
BACKUP_SCHEDULE_UNAVAILABLE = "proxmox backup schedule unavailable"
BACKUP_HISTORY_UNAVAILABLE = "proxmox backup history unavailable"
STORAGE_DATA_UNAVAILABLE = "proxmox storage data unavailable"
STORAGE_NODE_MISSING = "proxmox storage node missing from inventory"
STORAGE_PCT_UNAVAILABLE = "proxmox storage percentage unavailable"
SCHEDULE_GRACE_SECONDS = 2 * 60 * 60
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


def parse_schedule_window(schedule: str) -> int | None:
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
    return max(gaps) * 60 + SCHEDULE_GRACE_SECONDS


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


def normalize_schedule_windows(data: Any, guest_vmids: set[int]) -> dict[int, int]:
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
        window = parse_schedule_window(schedule)
        if window is None or window <= 0:
            continue
        for vmid in matched_vmids:
            current = windows.get(vmid)
            if current is None or window < current:
                windows[vmid] = window
    return windows


def parse_task_vmid(item: dict[str, Any]) -> int | None:
    explicit = coerce_int(item.get("vmid"))
    if explicit is not None and explicit > 0:
        return explicit
    raw_id = item.get("id")
    if isinstance(raw_id, str):
        match = re.search(r"(?:qemu|lxc)/([0-9]+)", raw_id)
        if match is not None:
            return int(match.group(1))
    return None


def parse_task_endtime(item: dict[str, Any]) -> str | None:
    endtime = item.get("endtime")
    seconds = coerce_int(endtime)
    if seconds is not None and seconds >= 0:
        return datetime.fromtimestamp(seconds, tz=UTC).replace(microsecond=0).isoformat().replace("+00:00", "Z")
    if isinstance(endtime, str):
        text = endtime.strip()
        if not text:
            return None
        try:
            parsed = datetime.fromisoformat(text.replace("Z", "+00:00"))
        except ValueError:
            return None
        return parsed.astimezone(UTC).replace(microsecond=0).isoformat().replace("+00:00", "Z")
    return None


def normalize_latest_backups(data: Any) -> dict[int, str]:
    if not isinstance(data, list):
        raise EndpointUnavailable(BACKUP_HISTORY_UNAVAILABLE)
    latest: dict[int, str] = {}
    for item in data:
        if not isinstance(item, dict):
            continue
        vmid = parse_task_vmid(item)
        endtime = parse_task_endtime(item)
        if vmid is None or endtime is None:
            continue
        current = latest.get(vmid)
        if current is None or endtime > current:
            latest[vmid] = endtime
    return latest


def fetch_latest_backups(
    *,
    api_url: str,
    token_id: str,
    token_secret: str,
    ca_file: str,
    timeout_seconds: int,
    connect_timeout_seconds: int,
) -> dict[int, str]:
    latest: dict[int, str] = {}
    page_start = 0
    seen_pages: set[str] = set()

    while True:
        data = fetch_endpoint(
            api_url=api_url,
            token_id=token_id,
            token_secret=token_secret,
            ca_file=ca_file,
            timeout_seconds=timeout_seconds,
            connect_timeout_seconds=connect_timeout_seconds,
            path="/cluster/tasks",
            query={
                "typefilter": "vzdump",
                "statusfilter": "OK",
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

        for vmid, endtime in normalize_latest_backups(data).items():
            current = latest.get(vmid)
            if current is None or endtime > current:
                latest[vmid] = endtime

        if len(data) < HISTORY_PAGE_SIZE:
            return latest
        page_start += len(data)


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
            )
        except EndpointUnavailable:
            backup_by_host = make_unavailable_by_host(guest_hosts, BACKUP_SCHEDULE_UNAVAILABLE)
        else:
            try:
                latest_backups = fetch_latest_backups(
                    api_url=api_url,
                    token_id=token_id,
                    token_secret=token_secret,
                    ca_file=ca_file,
                    timeout_seconds=timeout_seconds,
                    connect_timeout_seconds=connect_timeout_seconds,
                )
            except EndpointUnavailable:
                backup_by_host = make_unavailable_by_host(guest_hosts, BACKUP_HISTORY_UNAVAILABLE)
            else:
                backup_by_host = {}
                known_nodes = set(node_hosts)
                for host, vmid in guest_vmid_by_host.items():
                    node = vm_map.get(vmid)
                    if node is None or node not in known_nodes:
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
