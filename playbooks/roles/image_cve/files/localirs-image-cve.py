#!/usr/bin/env python3

from __future__ import annotations

import json
import os
import signal
import shutil
import subprocess
import sys
import tempfile
from collections import OrderedDict
from pathlib import Path


INVENTORY_UNAVAILABLE_REASON = "image inventory unavailable"
ENTRY_INVALID_REASON = "image inventory entry missing required fields"
TRIVY_FAILED_REASON = "trivy image scan failed"
TRIVY_TIMEOUT_REASON = "trivy image scan timed out"
TRIVY_MALFORMED_REASON = "trivy image scan returned malformed JSON"
TRIVY_LIMIT_REASON = "trivy image payload exceeded 2000 vulnerabilities"
DEFAULT_TIMEOUT_SECONDS = 300
LIMIT = 2000
MAX_TIMEOUT_SECONDS = 300
SEVERITY_ORDER = {"critical": 0, "high": 1, "medium": 2, "low": 3, "unknown": 4}
TIMEOUT_KILL_GRACE_SECONDS = 0.2


def normalize_severity(raw: object) -> str:
    value = str(raw or "").strip().lower()
    return value if value in SEVERITY_ORDER else "unknown"


def repository_from_reference(reference: str) -> str:
    without_digest = reference.split("@", 1)[0]
    last_slash = without_digest.rfind("/")
    last_colon = without_digest.rfind(":")
    if last_colon > last_slash:
        return without_digest[:last_colon]
    return without_digest


def normalize_vulnerabilities(payload: dict[str, object]) -> tuple[list[dict[str, str]], str | None]:
    results = payload.get("Results", [])
    if not isinstance(results, list):
        return [], TRIVY_MALFORMED_REASON

    seen: set[tuple[str, str]] = set()
    vulnerabilities: list[dict[str, str]] = []
    for result in results:
        if not isinstance(result, dict):
            return [], TRIVY_MALFORMED_REASON
        entries = result.get("Vulnerabilities", [])
        if entries in (None, ""):
            continue
        if not isinstance(entries, list):
            return [], TRIVY_MALFORMED_REASON
        for vuln in entries:
            if not isinstance(vuln, dict):
                return [], TRIVY_MALFORMED_REASON
            vuln_id = str(vuln.get("VulnerabilityID", "") or "").strip()
            package = str(vuln.get("PkgName", "") or "").strip()
            key = (vuln_id, package)
            if key in seen:
                continue
            seen.add(key)
            vulnerabilities.append(
                {
                    "id": vuln_id,
                    "package": package,
                    "severity": normalize_severity(vuln.get("Severity")),
                    "fixed_version": str(vuln.get("FixedVersion", "") or "").strip(),
                }
            )

    if len(vulnerabilities) > LIMIT:
        return [], TRIVY_LIMIT_REASON

    vulnerabilities.sort(key=lambda item: (SEVERITY_ORDER[item["severity"]], item["id"], item["package"]))
    return vulnerabilities, None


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


def run_trivy(target: str, auth_file: str, ca_file: str, timeout_seconds: int) -> dict[str, object]:
    env = os.environ.copy()
    auth_dir = None
    try:
        if ca_file:
            env["SSL_CERT_FILE"] = ca_file
        if auth_file:
            auth_dir = tempfile.mkdtemp(prefix="localirs-trivy-auth-")
            shutil.copyfile(auth_file, os.path.join(auth_dir, "config.json"))
            env["DOCKER_CONFIG"] = auth_dir

        command = [
            "trivy",
            "image",
            "--quiet",
            "--format",
            "json",
            "--timeout",
            "5m0s",
            "--image-src",
            "remote",
            target,
        ]
        result = run_command(command, env, timeout_seconds)
    except OSError:
        return {"reason": TRIVY_FAILED_REASON}
    finally:
        if auth_dir:
            shutil.rmtree(auth_dir, ignore_errors=True)

    if result is None:
        return {"reason": TRIVY_FAILED_REASON}
    if result.returncode == 124:
        return {"reason": TRIVY_TIMEOUT_REASON}
    if result.returncode != 0:
        return {"reason": TRIVY_FAILED_REASON}

    try:
        payload = json.loads(result.stdout)
    except json.JSONDecodeError:
        return {"reason": TRIVY_MALFORMED_REASON}
    if not isinstance(payload, dict):
        return {"reason": TRIVY_MALFORMED_REASON}

    vulnerabilities, error = normalize_vulnerabilities(payload)
    if error:
        return {"reason": error}
    return {"vulnerabilities": vulnerabilities}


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

    scans: dict[str, dict[str, object]] = {}
    targets: dict[str, str] = {}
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
        seen_digests: set[str] = set()

        for image in images:
            if not isinstance(image, dict):
                host_unavailable.append({"reference": "", "digest": "", "reason": ENTRY_INVALID_REASON})
                continue

            reference = str(image.get("reference", "") or "").strip()
            digest = str(image.get("local_digest", "") or "").strip()
            if not reference or not digest:
                host_unavailable.append({"reference": reference, "digest": digest, "reason": ENTRY_INVALID_REASON})
                continue
            if digest in seen_digests:
                continue
            seen_digests.add(digest)

            if digest not in targets:
                targets[digest] = f"{repository_from_reference(reference)}@{digest}"
            if digest not in scans:
                scans[digest] = run_trivy(targets[digest], auth_file, ca_file, timeout_seconds)
            scan = scans[digest]

            if "vulnerabilities" in scan:
                host_images.append(
                    {
                        "reference": reference,
                        "digest": digest,
                        "vulnerabilities": scan["vulnerabilities"],
                    }
                )
                continue

            host_unavailable.append({"reference": reference, "digest": digest, "reason": str(scan["reason"])})

        host_images.sort(key=lambda item: (str(item["digest"]), str(item["reference"])))
        host_unavailable.sort(key=lambda item: (item["reference"], item["digest"], item["reason"]))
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
