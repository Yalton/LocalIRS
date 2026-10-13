#!/usr/bin/env python3

from __future__ import annotations

import json
import os
import re
import signal
import shutil
import subprocess
import sys
import tempfile
import time
from collections import OrderedDict
from pathlib import Path


INVENTORY_UNAVAILABLE_REASON = "image inventory unavailable"
ENTRY_INVALID_REASON = "image inventory entry missing required fields"
TRIVY_FAILED_REASON = "trivy image scan failed"
TRIVY_TIMEOUT_REASON = "trivy image scan timed out"
LOCAL_ONLY_REASON = "locally built image has no registry digest; not scanned"
TRIVY_MALFORMED_REASON = "trivy image scan returned malformed JSON"
DEFAULT_TIMEOUT_SECONDS = 300
LIMIT = 2000
MAX_TIMEOUT_SECONDS = 300
SEVERITY_ORDER = {"critical": 0, "high": 1, "medium": 2, "low": 3, "unknown": 4}
# Only these are reported. The operator acts on critical and high CVEs; the
# medium, low and unknown long tail of base-image packages was most of the
# volume and none of the signal.
REPORTED_SEVERITIES = frozenset({"critical", "high"})
# Kernel packages in an image are build headers; a container runs on its
# host's kernel, so their CVEs are the host's (security_updates), not the
# image's.
KERNEL_PACKAGE_PREFIXES = ("linux-headers", "linux-image", "linux-modules", "linux-kbuild")
KERNEL_PACKAGES = frozenset({"linux-libc-dev", "kernel-headers", "kernel-devel"})
TIMEOUT_KILL_GRACE_SECONDS = 0.2

# Locally built images (no registry digest) are exported from their host with
# `docker save` over SSH, turned into a CycloneDX SBOM on the controller, and
# the SBOM is cached by image ID. Every sweep scans the cached SBOMs with the
# current vulnerability DB; an image is exported again only when its ID
# changes. New exports per sweep are capped (count, bytes, seconds) so the
# first runs stay bounded; the rest are reported as pending.
LOCAL_PENDING_REASON = "pending export"
LOCAL_DISK_REASON = "pending export: not enough free disk on the controller"
LOCAL_CACHE_REASON = "pending export: local image cache unavailable"
LOCAL_EXPORT_FAILED_REASON = "local image export failed"
LOCAL_EXPORT_TIMEOUT_REASON = "local image export timed out"
LOCAL_SBOM_FAILED_REASON = "local image SBOM generation failed"
LOCAL_SBOM_TIMEOUT_REASON = "local image SBOM generation timed out"
SBOM_SCAN_FAILED_REASON = "trivy SBOM scan failed"
SBOM_SCAN_TIMEOUT_REASON = "trivy SBOM scan timed out"
SBOM_SCAN_MALFORMED_REASON = "trivy SBOM scan returned malformed JSON"
DEFAULT_LOCAL_MAX_EXPORTS = 8
DEFAULT_LOCAL_MAX_EXPORT_BYTES = 8 * 1024**3
DEFAULT_LOCAL_BUDGET_SECONDS = 600
DEFAULT_LOCAL_EXPORT_TIMEOUT_SECONDS = 600
DEFAULT_LOCAL_MIN_FREE_BYTES = 4 * 1024**3
LOCAL_MIN_STEP_SECONDS = 30
LOCAL_CACHE_PRUNE_SECONDS = 14 * 24 * 3600
LOCAL_TMP_STALE_SECONDS = 3 * 3600
LOCAL_TMP_PREFIX = ".tmp-export-"
IMAGE_ID_PATTERN = re.compile(r"^sha256:[0-9a-f]{64}$")
SSH_TOKEN_PATTERN = re.compile(r"^[A-Za-z0-9._-]+$")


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


def is_kernel_package(package: str) -> bool:
    return package in KERNEL_PACKAGES or package.startswith(KERNEL_PACKAGE_PREFIXES)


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
            severity = normalize_severity(vuln.get("Severity"))
            if severity not in REPORTED_SEVERITIES:
                continue
            vuln_id = str(vuln.get("VulnerabilityID", "") or "").strip()
            package = str(vuln.get("PkgName", "") or "").strip()
            fixed_version = str(vuln.get("FixedVersion", "") or "").strip()
            # Only what the operator can fix by updating the image is reported:
            # a CVE with no fixed version has no action yet.
            if not fixed_version or is_kernel_package(package):
                continue
            key = (vuln_id, package)
            if key in seen:
                continue
            seen.add(key)
            vulnerabilities.append(
                {
                    "id": vuln_id,
                    "package": package,
                    "severity": severity,
                    "fixed_version": fixed_version,
                }
            )

    vulnerabilities.sort(key=lambda item: (SEVERITY_ORDER[item["severity"]], item["id"], item["package"]))
    return vulnerabilities, None


def run_command(
    command: list[str], env: dict[str, str], timeout_seconds: float, stdout_path: str | None = None
) -> subprocess.CompletedProcess[str] | None:
    stdout_handle = None
    try:
        if stdout_path is not None:
            stdout_handle = open(stdout_path, "wb")
        process = subprocess.Popen(
            command,
            stdout=stdout_handle if stdout_handle is not None else subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
            env=env,
            start_new_session=True,
        )
    except OSError:
        if stdout_handle is not None:
            stdout_handle.close()
        return None
    try:
        return wait_command(process, command, timeout_seconds)
    finally:
        if stdout_handle is not None:
            stdout_handle.close()


def wait_command(
    process: subprocess.Popen[str], command: list[str], timeout_seconds: float
) -> subprocess.CompletedProcess[str]:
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

    return scan_result(result, TRIVY_FAILED_REASON, TRIVY_TIMEOUT_REASON, TRIVY_MALFORMED_REASON)


def scan_result(
    result: subprocess.CompletedProcess[str] | None, failed_reason: str, timeout_reason: str, malformed_reason: str
) -> dict[str, object]:
    if result is None:
        return {"reason": failed_reason}
    if result.returncode == 124:
        return {"reason": timeout_reason}
    if result.returncode != 0:
        return {"reason": failed_reason}

    try:
        payload = json.loads(result.stdout)
    except json.JSONDecodeError:
        return {"reason": malformed_reason}
    if not isinstance(payload, dict):
        return {"reason": malformed_reason}

    vulnerabilities, error = normalize_vulnerabilities(payload)
    if error:
        return {"reason": malformed_reason if error == TRIVY_MALFORMED_REASON else error}
    # Past the cap only the most severe LIMIT are kept (the list is sorted by
    # severity), and the image is marked capped with its full reported count
    # (critical and high only), so one
    # huge image stays scanned instead of blanking the host's coverage.
    if len(vulnerabilities) > LIMIT:
        return {"vulnerabilities": vulnerabilities[:LIMIT], "capped": True, "total": len(vulnerabilities)}
    return {"vulnerabilities": vulnerabilities}


def positive_int(value: object, default: int) -> int:
    if value in (None, ""):
        return default
    number = int(value)
    if number <= 0:
        raise ValueError("value must be positive")
    return number


def local_settings(raw: object) -> dict[str, object] | None:
    """The local-image scan settings, or None when local scanning is off."""
    if not isinstance(raw, dict) or not raw.get("enabled", False):
        return None
    cache_dir = str(raw.get("cache_dir", "") or "").strip()
    if not cache_dir:
        return None
    return {
        "cache_dir": cache_dir,
        "max_exports": positive_int(raw.get("max_exports"), DEFAULT_LOCAL_MAX_EXPORTS),
        "max_export_bytes": positive_int(raw.get("max_export_bytes"), DEFAULT_LOCAL_MAX_EXPORT_BYTES),
        "budget_seconds": positive_int(raw.get("budget_seconds"), DEFAULT_LOCAL_BUDGET_SECONDS),
        "export_timeout_seconds": positive_int(raw.get("export_timeout_seconds"), DEFAULT_LOCAL_EXPORT_TIMEOUT_SECONDS),
        "min_free_bytes": positive_int(raw.get("min_free_bytes"), DEFAULT_LOCAL_MIN_FREE_BYTES),
    }


def local_image_size(image: dict[str, object]) -> int:
    try:
        return max(0, int(image.get("size", 0) or 0))
    except (TypeError, ValueError):
        return 0


def host_cache_dir(cache_dir: str, host_name: str) -> Path:
    return Path(cache_dir) / host_name


def sbom_path(cache_dir: str, host_name: str, image_id: str) -> Path:
    return host_cache_dir(cache_dir, host_name) / f"{image_id}.cdx.json"


def failure_path(cache_dir: str, host_name: str, image_id: str) -> Path:
    return host_cache_dir(cache_dir, host_name) / f"{image_id}.failed.json"


def clean_local_cache(cache_dir: str) -> None:
    """Remove export scratch dirs a killed run left behind, and cache files
    no sweep has used for LOCAL_CACHE_PRUNE_SECONDS. Age-based pruning keeps a
    test run or one failed inventory from discarding a good cache."""
    root = Path(cache_dir)
    if not root.is_dir():
        return
    now = time.time()
    for entry in root.iterdir():
        try:
            if entry.name.startswith(LOCAL_TMP_PREFIX):
                if entry.is_dir() and now - entry.stat().st_mtime > LOCAL_TMP_STALE_SECONDS:
                    shutil.rmtree(entry, ignore_errors=True)
                continue
            if not entry.is_dir():
                continue
            for cached in entry.iterdir():
                if cached.is_file() and now - cached.stat().st_mtime > LOCAL_CACHE_PRUNE_SECONDS:
                    cached.unlink()
        except OSError:
            continue


def ssh_export_command(connection: dict[str, object], host_name: str, image_id: str) -> list[str] | None:
    address = str(connection.get("host", "") or host_name).strip()
    user = str(connection.get("user", "") or "").strip()
    port = str(connection.get("port", "") or "").strip()
    if not SSH_TOKEN_PATTERN.match(address) or (user and not SSH_TOKEN_PATTERN.match(user)):
        return None
    if port and not port.isdigit():
        return None
    if not IMAGE_ID_PATTERN.match(image_id):
        return None
    command = [
        "ssh",
        "-o",
        "BatchMode=yes",
        "-o",
        "ConnectTimeout=15",
        "-o",
        "ServerAliveInterval=15",
        "-o",
        "ServerAliveCountMax=4",
    ]
    if port:
        command += ["-p", port]
    if user:
        command += ["-l", user]
    # Read-only on the host: docker save streams to stdout, nothing is
    # written there. The image ID is validated above, so it is safe in the
    # remote shell command.
    command += ["--", address, f"sudo -n nice -n 19 ionice -c 3 docker save {image_id}"]
    return command


def export_local_image(
    settings: dict[str, object],
    connection: dict[str, object],
    host_name: str,
    image_id: str,
    deadline: float,
) -> str | None:
    """Export one image and cache its SBOM. Returns None on success, or the
    reason it failed. The tar is deleted before returning either way."""
    cache_dir = str(settings["cache_dir"])
    command = ssh_export_command(connection, host_name, image_id)
    if command is None:
        return LOCAL_EXPORT_FAILED_REASON
    step_limit = int(settings["export_timeout_seconds"])
    work_dir = tempfile.mkdtemp(prefix=LOCAL_TMP_PREFIX, dir=cache_dir)
    try:
        tar_path = os.path.join(work_dir, "image.tar")
        timeout = max(1.0, min(step_limit, deadline - time.monotonic()))
        result = run_command(command, os.environ.copy(), timeout, stdout_path=tar_path)
        if result is None:
            return LOCAL_EXPORT_FAILED_REASON
        if result.returncode == 124:
            return LOCAL_EXPORT_TIMEOUT_REASON
        if result.returncode != 0 or not os.path.isfile(tar_path) or os.path.getsize(tar_path) == 0:
            return LOCAL_EXPORT_FAILED_REASON

        work_sbom = os.path.join(work_dir, "sbom.cdx.json")
        timeout = max(1.0, min(step_limit, deadline - time.monotonic()))
        # ansibleBox has 2 GB of RAM shared with Postgres; a soft Go heap
        # limit keeps Trivy's GC tight on multi-GB images.
        trivy_env = os.environ.copy()
        trivy_env.setdefault("GOMEMLIMIT", "640MiB")
        result = run_command(
            [
                "trivy",
                "image",
                "--quiet",
                "--input",
                tar_path,
                "--format",
                "cyclonedx",
                "--output",
                work_sbom,
                "--cache-backend",
                "memory",
                "--skip-db-update",
                "--timeout",
                f"{int(timeout)}s",
            ],
            trivy_env,
            timeout,
        )
        if result is None:
            return LOCAL_SBOM_FAILED_REASON
        if result.returncode == 124:
            return LOCAL_SBOM_TIMEOUT_REASON
        if result.returncode != 0:
            return LOCAL_SBOM_FAILED_REASON
        try:
            sbom = json.loads(Path(work_sbom).read_text(encoding="utf-8"))
        except (OSError, ValueError):
            return LOCAL_SBOM_FAILED_REASON
        if not isinstance(sbom, dict) or sbom.get("bomFormat") != "CycloneDX":
            return LOCAL_SBOM_FAILED_REASON

        target = sbom_path(cache_dir, host_name, image_id)
        target.parent.mkdir(parents=True, exist_ok=True)
        os.replace(work_sbom, target)
        return None
    finally:
        shutil.rmtree(work_dir, ignore_errors=True)


def record_export_failure(cache_dir: str, host_name: str, image_id: str, reason: str) -> None:
    try:
        path = failure_path(cache_dir, host_name, image_id)
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(json.dumps({"reason": reason, "at": int(time.time())}), encoding="utf-8")
    except OSError:
        pass


def export_pending_local_images(
    settings: dict[str, object] | None,
    local_by_host: dict[str, list[dict[str, object]]],
    connections: dict[str, object],
) -> dict[tuple[str, str], str]:
    """Export images with no cached SBOM, smallest first, within the per-run
    caps. Returns the not-scanned reason for each image still without an
    SBOM; images missing from the result have a cached SBOM."""
    reasons: dict[tuple[str, str], str] = {}
    pending: list[tuple[bool, int, str, str]] = []
    if settings is None or not any(local_by_host.values()):
        return reasons
    cache_dir = str(settings["cache_dir"])
    try:
        Path(cache_dir).mkdir(parents=True, exist_ok=True)
        clean_local_cache(cache_dir)
    except OSError:
        for host_name, images in local_by_host.items():
            for image in images:
                reasons[(host_name, str(image["image_id"]))] = LOCAL_CACHE_REASON
        return reasons

    for host_name, images in local_by_host.items():
        for image in images:
            image_id = str(image["image_id"])
            if sbom_path(cache_dir, host_name, image_id).is_file():
                continue
            failed_before = failure_path(cache_dir, host_name, image_id).is_file()
            pending.append((failed_before, local_image_size(image), host_name, image_id))
            reasons[(host_name, image_id)] = LOCAL_PENDING_REASON

    # Never-tried images go before ones that failed on an earlier night, so a
    # persistently failing image cannot starve the rest; then smallest first.
    pending.sort()
    deadline = time.monotonic() + int(settings["budget_seconds"])
    exported = 0
    exported_bytes = 0
    for _failed_before, size, host_name, image_id in pending:
        if exported >= int(settings["max_exports"]):
            break
        if deadline - time.monotonic() < LOCAL_MIN_STEP_SECONDS:
            break
        # The byte cap bounds the run, but the first export of a run may
        # exceed it on its own, so an image larger than the cap is still
        # exported eventually (on a night when it comes first).
        if exported and exported_bytes + size > int(settings["max_export_bytes"]):
            continue
        try:
            free = shutil.disk_usage(cache_dir).free
        except OSError:
            free = 0
        if free - size < int(settings["min_free_bytes"]):
            reasons[(host_name, image_id)] = LOCAL_DISK_REASON
            continue
        connection = connections.get(host_name, {})
        try:
            failure = export_local_image(
                settings, connection if isinstance(connection, dict) else {}, host_name, image_id, deadline
            )
        except OSError:
            failure = LOCAL_EXPORT_FAILED_REASON
        exported += 1
        exported_bytes += size
        if failure is None:
            reasons.pop((host_name, image_id), None)
            try:
                failure_path(cache_dir, host_name, image_id).unlink(missing_ok=True)
            except OSError:
                pass
        else:
            reasons[(host_name, image_id)] = failure
            record_export_failure(cache_dir, host_name, image_id, failure)
    return reasons


def scan_cached_sbom(path: Path, timeout_seconds: int) -> dict[str, object]:
    try:
        os.utime(path)  # mark the cache entry used, so pruning keeps it
    except OSError:
        pass
    result = run_command(
        ["trivy", "sbom", "--quiet", "--format", "json", "--timeout", "5m0s", str(path)],
        os.environ.copy(),
        timeout_seconds,
    )
    return scan_result(result, SBOM_SCAN_FAILED_REASON, SBOM_SCAN_TIMEOUT_REASON, SBOM_SCAN_MALFORMED_REASON)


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
    # A bad local-scan setting turns local scanning off; it must not fail the
    # registry scans for every host.
    try:
        settings = local_settings(payload.get("local_scan"))
    except (TypeError, ValueError):
        settings = None
    connections = payload.get("connections", {})
    if not isinstance(connections, dict):
        connections = {}

    # Valid local-only images per host whose inventory is usable, keyed for
    # the export pass, which runs before any host is assembled.
    local_by_host: dict[str, list[dict[str, object]]] = {}
    for host_name, inventory in hosts.items():
        if not isinstance(inventory, dict) or host_result_for_inventory(inventory) is not None:
            continue
        data = inventory.get("data", {})
        local_only = data.get("local_only", []) if isinstance(data, dict) else []
        seen_ids: set[str] = set()
        for image in local_only if isinstance(local_only, list) else []:
            if not isinstance(image, dict):
                continue
            image_id = str(image.get("image_id", "") or "").strip()
            if not IMAGE_ID_PATTERN.match(image_id) or image_id in seen_ids:
                continue
            seen_ids.add(image_id)
            local_by_host.setdefault(host_name, []).append(image)
    local_reasons = export_pending_local_images(settings, local_by_host, connections)
    sbom_scans: dict[tuple[str, str], dict[str, object]] = {}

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
                host_image: dict[str, object] = {
                    "reference": reference,
                    "digest": digest,
                    "vulnerabilities": scan["vulnerabilities"],
                }
                if scan.get("capped"):
                    host_image["capped"] = True
                    host_image["total"] = scan["total"]
                host_images.append(host_image)
                continue

            host_unavailable.append({"reference": reference, "digest": digest, "reason": str(scan["reason"])})

        # Locally built images are not in the registry. With local scanning
        # on, each one with a cached SBOM is scanned like a registry image,
        # its image ID standing in for the digest. One not exported yet (per-
        # run cap, or the export failed) is listed as not scanned, without
        # withholding coverage: it has no earlier findings to keep open. A
        # failed scan of a cached SBOM is unavailable, as for a registry
        # image, so that image's open findings are not resolved by mistake.
        local_only = data.get("local_only", []) if isinstance(data, dict) else []
        host_not_scanned: list[dict[str, str]] = []
        seen_local_ids: set[str] = set()
        for image in local_only if isinstance(local_only, list) else []:
            if not isinstance(image, dict):
                continue
            reference = str(image.get("reference", "") or "").strip()
            image_id = str(image.get("image_id", "") or "").strip()
            if image_id in seen_local_ids:
                continue
            seen_local_ids.add(image_id)
            if settings is None:
                reason = LOCAL_ONLY_REASON
            elif not IMAGE_ID_PATTERN.match(image_id):
                reason = ENTRY_INVALID_REASON
            else:
                reason = local_reasons.get((host_name, image_id), "")
            if reason:
                host_not_scanned.append({"reference": reference, "image_id": image_id, "reason": reason})
                continue

            key = (host_name, image_id)
            if key not in sbom_scans:
                sbom_scans[key] = scan_cached_sbom(
                    sbom_path(str(settings["cache_dir"]), host_name, image_id), timeout_seconds
                )
            scan = sbom_scans[key]
            display_reference = reference or image_id
            if "vulnerabilities" in scan:
                local_image: dict[str, object] = {
                    "reference": display_reference,
                    "digest": image_id,
                    "vulnerabilities": scan["vulnerabilities"],
                }
                if scan.get("capped"):
                    local_image["capped"] = True
                    local_image["total"] = scan["total"]
                host_images.append(local_image)
                continue
            host_unavailable.append({"reference": display_reference, "digest": image_id, "reason": str(scan["reason"])})

        host_images.sort(key=lambda item: (str(item["digest"]), str(item["reference"])))
        host_unavailable.sort(key=lambda item: (item["reference"], item["digest"], item["reason"]))
        host_not_scanned.sort(key=lambda item: (item["reference"], item["image_id"]))
        output[host_name] = {
            "status": "ok",
            "data": {
                "applicable": True,
                "images": host_images,
                "unavailable": host_unavailable,
                "not_scanned": host_not_scanned,
            },
        }

    json.dump(output, sys.stdout, separators=(",", ":"))
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
