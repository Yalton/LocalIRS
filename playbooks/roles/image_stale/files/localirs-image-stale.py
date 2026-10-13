#!/usr/bin/env python3

from __future__ import annotations

import json
import os
import signal
import subprocess
import sys
from collections import OrderedDict
from pathlib import Path


INVENTORY_UNAVAILABLE_REASON = "image inventory unavailable"
ENTRY_INVALID_REASON = "image inventory entry missing required fields"
SKOPEO_FAILED_REASON = "skopeo inspect failed"
SKOPEO_TIMEOUT_REASON = "skopeo inspect timed out"
SKOPEO_MALFORMED_REASON = "skopeo inspect returned malformed JSON"
SKOPEO_MISSING_DIGEST_REASON = "skopeo inspect missing remote digest"
DEFAULT_TIMEOUT_SECONDS = 300
MAX_TIMEOUT_SECONDS = 300
TIMEOUT_KILL_GRACE_SECONDS = 0.2


def normalize_platform(entry: dict[str, object]) -> tuple[str, str, str]:
    return (
        str(entry.get("os", "") or "").strip().lower(),
        str(entry.get("architecture", "") or "").strip().lower(),
        str(entry.get("variant", "") or "").strip().lower(),
    )


def run_command(command: list[str], env: dict[str, str], timeout_seconds: int) -> subprocess.CompletedProcess[str] | None:
    try:
        process = subprocess.Popen(
            command,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
            env=env,
            start_new_session=True,
        )
    except OSError:
        return None

    try:
        stdout, stderr = process.communicate(timeout=timeout_seconds)
        return subprocess.CompletedProcess(command, process.returncode, stdout, stderr)
    except subprocess.TimeoutExpired:
        try:
            os.killpg(process.pid, signal.SIGTERM)
        except ProcessLookupError:
            pass
        try:
            stdout, stderr = process.communicate(timeout=TIMEOUT_KILL_GRACE_SECONDS)
        except subprocess.TimeoutExpired:
            try:
                os.killpg(process.pid, signal.SIGKILL)
            except ProcessLookupError:
                pass
            stdout, stderr = process.communicate()
        return subprocess.CompletedProcess(command, 124, stdout or "", stderr or "")


def run_skopeo(reference: str, platform: tuple[str, str, str], auth_file: str, ca_file: str, timeout_seconds: int) -> dict[str, str]:
    target = f"docker://{reference}"
    command = [
        "skopeo",
        "inspect",
        "--tls-verify=true",
    ]
    if auth_file:
        command.extend(["--authfile", auth_file])
    platform_os, platform_arch, platform_variant = platform
    if platform_os:
        command.extend(["--override-os", platform_os])
    if platform_arch:
        command.extend(["--override-arch", platform_arch])
    if platform_variant:
        command.extend(["--override-variant", platform_variant])
    command.append(target)

    env = os.environ.copy()
    if ca_file:
        env["SSL_CERT_FILE"] = ca_file

    result = run_command(command, env, timeout_seconds)
    if result is None:
        return {"reason": SKOPEO_FAILED_REASON}

    if result.returncode == 124:
        return {"reason": SKOPEO_TIMEOUT_REASON}
    if result.returncode != 0:
        return {"reason": SKOPEO_FAILED_REASON}

    try:
        payload = json.loads(result.stdout)
    except json.JSONDecodeError:
        return {"reason": SKOPEO_MALFORMED_REASON}
    if not isinstance(payload, dict):
        return {"reason": SKOPEO_MALFORMED_REASON}

    remote_digest = str(payload.get("Digest", "") or "").strip()
    if not remote_digest:
        return {"reason": SKOPEO_MISSING_DIGEST_REASON}
    return {"remote_digest": remote_digest}


def normalize_timeout_seconds(value: object) -> int:
    if value in (None, ""):
        return DEFAULT_TIMEOUT_SECONDS
    timeout_seconds = int(value)
    if timeout_seconds <= 0:
        raise ValueError("timeout_seconds must be positive")
    return min(timeout_seconds, MAX_TIMEOUT_SECONDS)


def host_result_for_inventory(status: dict[str, object]) -> dict[str, object] | None:
    if not status:
        return None

    if status.get("status") != "ok":
        return {"status": "unavailable", "reason": INVENTORY_UNAVAILABLE_REASON}

    data = status.get("data")
    if not isinstance(data, dict):
        return {"status": "unavailable", "reason": INVENTORY_UNAVAILABLE_REASON}

    if not bool(data.get("applicable", False)):
        return {"status": "ok", "data": {"applicable": False, "images": [], "unavailable": []}}

    return None


def main() -> int:
    try:
        input_path = Path(sys.argv[1])
        payload = json.loads(input_path.read_text(encoding="utf-8"))
        if not isinstance(payload, dict):
            return 2
        hosts = payload.get("hosts", {})
        auth_file = str(payload.get("auth_file", "") or "")
        ca_file = str(payload.get("ca_file", "") or "")
        timeout_seconds = normalize_timeout_seconds(payload.get("timeout_seconds", DEFAULT_TIMEOUT_SECONDS))
    except (IndexError, OSError, TypeError, ValueError, json.JSONDecodeError):
        return 2

    inspections: dict[tuple[str, str, str, str], dict[str, str]] = {}
    output: OrderedDict[str, object] = OrderedDict()

    for host_name, inventory in hosts.items():
        if not isinstance(inventory, dict):
            continue

        passthrough = host_result_for_inventory(inventory)
        if passthrough is not None:
            output[host_name] = passthrough
            continue

        data = inventory.get("data", {})
        images = data.get("images", []) if isinstance(data, dict) else []
        host_images: list[dict[str, object]] = []
        host_unavailable: list[dict[str, str]] = []
        # Containers on one tag can run different image digests (an older
        # container not yet recreated), so each (reference, digest) pair is
        # compared; the registry lookup is still cached per reference.
        seen_images: set[tuple[str, str]] = set()

        for image in images:
            if not isinstance(image, dict):
                host_unavailable.append({"reference": "", "reason": ENTRY_INVALID_REASON})
                continue

            reference = str(image.get("reference", "") or "").strip()
            local_digest = str(image.get("local_digest", "") or "").strip()
            if not reference or not local_digest:
                host_unavailable.append({"reference": reference, "reason": ENTRY_INVALID_REASON})
                continue
            if (reference, local_digest) in seen_images:
                continue
            seen_images.add((reference, local_digest))

            platform = normalize_platform(image)
            cache_key = (reference, platform[0], platform[1], platform[2])
            if cache_key not in inspections:
                inspections[cache_key] = run_skopeo(reference, platform, auth_file, ca_file, timeout_seconds)
            inspection = inspections[cache_key]

            if "remote_digest" in inspection:
                host_images.append(
                    {
                        "reference": reference,
                        "local_digest": local_digest,
                        "remote_digest": inspection["remote_digest"],
                        "stale": local_digest != inspection["remote_digest"],
                    }
                )
                continue

            host_unavailable.append({"reference": reference, "reason": inspection["reason"]})

        host_images.sort(key=lambda item: (str(item["reference"]), str(item["local_digest"])))
        host_unavailable.sort(key=lambda item: (item["reference"], item["reason"]))
        output[host_name] = {
            "status": "ok",
            "data": {
                "applicable": True,
                "images": host_images,
                "unavailable": host_unavailable,
            },
        }

    json.dump(output, sys.stdout, separators=(",", ":"))
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
