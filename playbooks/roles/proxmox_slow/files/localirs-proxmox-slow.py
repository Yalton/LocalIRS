#!/usr/bin/env python3

from __future__ import annotations

import json
import math
import re
import subprocess
import sys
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
    command = [
        "curl",
        "--silent",
        "--fail",
        "--connect-timeout",
        str(connect_timeout_seconds),
        "--max-time",
        str(timeout_seconds),
        "--cacert",
        ca_file,
        "--header",
        f"Authorization: PVEAPIToken={token_id}={token_secret}",
        endpoint_url(api_url, path, query),
    ]
    try:
        result = subprocess.run(
            command,
            check=False,
            capture_output=True,
            text=True,
        )
    except OSError as exc:
        raise EndpointUnavailable(unavailable_reason) from exc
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
    match = re.fullmatch(r"([0-1]?[0-9]|2[0-3]):([0-5][0-9])", raw.strip())
    if match is None:
        return None
    return int(match.group(1)) * 60 + int(match.group(2))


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
    normalized = " ".join(schedule.strip().lower().split())
    if not normalized:
        return None

    if normalized == "daily":
        offsets = [0]
    elif normalized == "weekly":
        offsets = [0]
    else:
        parts = normalized.split(" ", 1)
        if len(parts) == 1:
            time_value = parse_time_token(parts[0])
            if time_value is None:
                return None
            day_values = list(range(7))
            time_values = [time_value]
        else:
            day_values = parse_day_expr(parts[0])
            if day_values is None:
                if parts[0] == "daily":
                    day_values = list(range(7))
                elif parts[0] == "weekly":
                    day_values = [0]
                else:
                    return None
            time_values = []
            for raw_time in parts[1].split(","):
                parsed_time = parse_time_token(raw_time)
                if parsed_time is None:
                    return None
                time_values.append(parsed_time)
        offsets = sorted({day * 24 * 60 + minute for day in day_values for minute in time_values})
        if not offsets:
            return None

    if len(offsets) == 1:
        interval_minutes = 7 * 24 * 60 if normalized == "weekly" or normalized.startswith("sat ") or normalized.startswith("sun ") or normalized.startswith("mon ") or normalized.startswith("tue ") or normalized.startswith("wed ") or normalized.startswith("thu ") or normalized.startswith("fri ") else 24 * 60
        if normalized not in {"daily", "weekly"} and " " in normalized:
            day_expr = normalized.split(" ", 1)[0]
            parsed_days = parse_day_expr(day_expr)
            if parsed_days is not None and len(parsed_days) > 1:
                ordered = sorted(parsed_days)
                offsets = [day * 24 * 60 for day in ordered]
            elif parsed_days is not None and len(parsed_days) == 1:
                interval_minutes = 7 * 24 * 60
        if len(offsets) == 1:
            return interval_minutes * 60 + SCHEDULE_GRACE_SECONDS

    full_cycle_minutes = 7 * 24 * 60
    gaps = []
    for index, current in enumerate(offsets):
        nxt = offsets[(index + 1) % len(offsets)]
        if index == len(offsets) - 1:
            nxt += full_cycle_minutes
        gaps.append(nxt - current)
    return max(gaps) * 60 + SCHEDULE_GRACE_SECONDS


def parse_job_vmids(item: dict[str, Any], guest_vmids: set[int]) -> set[int]:
    if item.get("all") in (1, "1", True):
        return set(guest_vmids)
    raw_vmid = item.get("vmid")
    if isinstance(raw_vmid, int):
        return {raw_vmid} if raw_vmid > 0 else set()
    if isinstance(raw_vmid, str):
        matches = set()
        for part in raw_vmid.split(","):
            parsed = coerce_int(part)
            if parsed is not None and parsed > 0:
                matches.add(parsed)
        return matches
    return set()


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
                latest_backups = normalize_latest_backups(
                    fetch_endpoint(
                        api_url=api_url,
                        token_id=token_id,
                        token_secret=token_secret,
                        ca_file=ca_file,
                        timeout_seconds=timeout_seconds,
                        connect_timeout_seconds=connect_timeout_seconds,
                        path="/cluster/tasks",
                        query={"typefilter": "vzdump", "statusfilter": "OK", "limit": 500},
                        unavailable_reason=BACKUP_HISTORY_UNAVAILABLE,
                    )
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
