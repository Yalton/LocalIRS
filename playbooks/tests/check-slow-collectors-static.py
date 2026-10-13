#!/usr/bin/env python3

from __future__ import annotations

import sys
from pathlib import Path

import yaml


ROOT = Path(__file__).resolve().parents[2]
PLAYBOOK = ROOT / "playbooks/tests/slow_sweep_compat.yml"
ASSEMBLY_INVENTORY = ROOT / "playbooks/tests/inventory-slow-compat.yml"
ASSEMBLY_PLAYBOOK = ROOT / "playbooks/tests/slow_sweep_assembly_compat.yml"
ASSEMBLY_RUNNER = ROOT / "playbooks/tests/run-slow-assembly-compat.sh"
FAST_SWEEP = ROOT / "playbooks/fast_sweep.yml"
SLOW_SWEEP = ROOT / "playbooks/slow_sweep.yml"
INVENTORY = ROOT / "playbooks/inventory.yml"
SLOW_FIXTURE = ROOT / "testdata/sweep-slow-fixture.json"

ROLE_TEXTS = {
    "security_updates": (ROOT / "playbooks/roles/security_updates/tasks/main.yml").read_text(),
    "reboot_required": (ROOT / "playbooks/roles/reboot_required/tasks/main.yml").read_text(),
    "image_inventory": (ROOT / "playbooks/roles/image_inventory/tasks/main.yml").read_text(),
    "image_stale": (ROOT / "playbooks/roles/image_stale/tasks/main.yml").read_text(),
    "image_cve": (ROOT / "playbooks/roles/image_cve/tasks/main.yml").read_text(),
    "proxmox_slow": (ROOT / "playbooks/roles/proxmox_slow/tasks/main.yml").read_text(),
    "zpool_health": (ROOT / "playbooks/roles/zpool_health/tasks/main.yml").read_text(),
}
HELPER_TEXTS = {
    "image_stale": (ROOT / "playbooks/roles/image_stale/files/localirs-image-stale.py").read_text(),
    "image_cve": (ROOT / "playbooks/roles/image_cve/files/localirs-image-cve.py").read_text(),
    "proxmox_slow": (ROOT / "playbooks/roles/proxmox_slow/files/localirs-proxmox-slow.py").read_text(),
}
HARNESS_TEXT = (ROOT / "playbooks/tests/run-image-controller-fake-tool-tests.sh").read_text()
PROXMOX_HARNESS_TEXT = (ROOT / "playbooks/tests/run-proxmox-controller-fake-api-tests.sh").read_text()

COMPAT_TEXT = PLAYBOOK.read_text()
FAST_SWEEP_TEXT = FAST_SWEEP.read_text()
SLOW_SWEEP_TEXT = SLOW_SWEEP.read_text()


def find_named_task(tasks: object, name: str) -> dict[str, object] | None:
    if not isinstance(tasks, list):
        return None
    for task in tasks:
        if isinstance(task, dict) and task.get("name") == name:
            return task
    return None


def find_named_task_recursive(tasks: object, name: str) -> dict[str, object] | None:
    if not isinstance(tasks, list):
        return None
    for task in tasks:
        if not isinstance(task, dict):
            continue
        if task.get("name") == name:
            return task
        for child_key in ("block", "rescue", "always"):
            nested = find_named_task_recursive(task.get(child_key), name)
            if nested is not None:
                return nested
    return None


def fail(message: str) -> None:
    print(message, file=sys.stderr)
    raise SystemExit(1)


def require(condition: bool, message: str) -> None:
    if not condition:
        fail(message)


def main() -> None:
    require(SLOW_SWEEP.is_file(), "slow_sweep.yml is missing")
    require(ASSEMBLY_INVENTORY.is_file(), "inventory-slow-compat.yml is missing")
    require(ASSEMBLY_PLAYBOOK.is_file(), "slow_sweep_assembly_compat.yml is missing")
    require(ASSEMBLY_RUNNER.is_file(), "run-slow-assembly-compat.sh is missing")
    plays = yaml.safe_load(COMPAT_TEXT)
    require(isinstance(plays, list) and plays, "slow_sweep_compat.yml did not parse as a play list")
    slow_plays = yaml.safe_load(SLOW_SWEEP_TEXT)
    require(isinstance(slow_plays, list) and len(slow_plays) == 2, "slow_sweep.yml did not parse as a two-play list")
    assembly_items = yaml.safe_load(ASSEMBLY_PLAYBOOK.read_text())
    require(isinstance(assembly_items, list) and len(assembly_items) >= 3, "slow_sweep_assembly_compat.yml did not parse as a setup/import/assert playbook")
    assembly_inventory = yaml.safe_load(ASSEMBLY_INVENTORY.read_text())
    require(isinstance(assembly_inventory, dict), "inventory-slow-compat.yml did not parse as a mapping")
    for role_name in ("image_stale", "image_cve", "proxmox_slow"):
        tasks = yaml.safe_load(ROLE_TEXTS[role_name])
        require(isinstance(tasks, list) and tasks, f"{role_name} tasks did not parse as a task list")

    protected_image_tasks = {
        "image_stale": (
            "Write the image_stale controller input file",
            "Execute the image_stale helper",
        ),
        "image_cve": (
            "Write the image_cve controller input file",
            "Execute the image_cve helper",
        ),
    }
    for role_name, task_names in protected_image_tasks.items():
        tasks = yaml.safe_load(ROLE_TEXTS[role_name])
        for task_name in task_names:
            task = find_named_task_recursive(tasks, task_name)
            require(
                isinstance(task, dict) and task.get("no_log") is True,
                f"{role_name} task {task_name!r} must set no_log: true",
            )

    for idx, play in enumerate(plays, start=1):
        env = play.get("environment", {})
        if not isinstance(env, dict):
            continue
        path_value = env.get("PATH")
        if isinstance(path_value, str):
            require("/bin" not in path_value, f"play {idx} PATH still includes /bin: {path_value}")

    for role_name, text in ROLE_TEXTS.items():
        require("stderr" not in text, f"{role_name} still references stderr in reason handling")
        require("module_stderr" not in text, f"{role_name} still references module_stderr in reason handling")
        require("msg" not in text, f"{role_name} still references msg in reason handling")

    rescue_task = find_named_task((slow_plays[0] or {}).get("tasks"), "Run privileged slow host-local checks")
    require(isinstance(rescue_task, dict), "slow_sweep.yml missing the privileged slow host-local block")
    rescue_steps = rescue_task.get("rescue")
    sanitize_task = find_named_task(rescue_steps, "Report host-local slow checks unavailable after privileged collection failed")
    require(isinstance(sanitize_task, dict), "slow_sweep.yml missing the sanitized privileged rescue task")
    rescue_vars = sanitize_task.get("vars", {})
    require(isinstance(rescue_vars, dict), "slow_sweep.yml privileged rescue vars must stay structured")
    require(rescue_vars.get("localirs_slow_failure_reason") == "privileged slow checks failed", "slow_sweep.yml privileged rescue reason must be fixed and non-secret")
    require("ansible_failed_result" not in SLOW_SWEEP_TEXT, "slow_sweep.yml still references raw ansible_failed_result data")
    require("module_stderr" not in SLOW_SWEEP_TEXT, "slow_sweep.yml still references raw module_stderr data")
    require("localirs_os_eol_cache_usable" in SLOW_SWEEP_TEXT, "slow_sweep.yml missing the wrapper-provided EOL cache usability flag")
    require("localirs_proxmox_controller_unavailable" in SLOW_SWEEP_TEXT, "slow_sweep.yml missing the proxmox controller unavailable join")
    require("'unavailable': (localirs_proxmox_storage_host_data.unavailable | default([])) + (localirs_proxmox_controller_unavailable | default([]))" in SLOW_SWEEP_TEXT, "slow_sweep.yml missing proxmox controller unavailable evidence wiring")

    require("reboot marker check failed" in ROLE_TEXTS["reboot_required"], "reboot_required missing fixed Debian marker failure reason")
    require("dict2items" in ROLE_TEXTS["zpool_health"], "zpool_health missing mapping normalization for zpool pools")
    require("item.scan_stats.errors" in ROLE_TEXTS["zpool_health"], "zpool_health missing direct scan_stats error handling")
    require("item.value.scan_stats.errors" in ROLE_TEXTS["zpool_health"], "zpool_health missing mapping scan_stats error handling")
    require("^[0-9]+$" in ROLE_TEXTS["zpool_health"], "zpool_health missing guarded numeric-string scrub error parsing")
    require('"pools":{"tank"' in COMPAT_TEXT, "slow_sweep_compat.yml missing mapping-shaped zpool fixture")
    require('"scan":{"function"' in COMPAT_TEXT, "slow_sweep_compat.yml missing structured zpool scan fixture")
    require('"scan_stats":{"errors":"3"}' in COMPAT_TEXT, "slow_sweep_compat.yml missing real scan_stats zpool error fixture")
    require('failing_marker_component: "{{ \'x\' * 300 }}"' in COMPAT_TEXT, "slow_sweep_compat.yml missing deterministic failed stat fixture")
    require('mode: "0000"' not in COMPAT_TEXT, "slow_sweep_compat.yml still uses privilege-dependent failed stat fixture")
    require('localirs_check_reboot_required.reason == "reboot marker check failed"' in COMPAT_TEXT, "slow_sweep_compat.yml missing Debian marker failure assertion")
    require('localirs_check_security_updates.reason == "apt security query failed"' in COMPAT_TEXT, "slow_sweep_compat.yml missing apt failure reason assertion")
    require('localirs_image_inventory.reason == "docker daemon probe failed"' in COMPAT_TEXT, "slow_sweep_compat.yml missing Docker probe failure assertion")
    require('localirs_check_zpool_health.reason == "zpool status failed"' in COMPAT_TEXT, "slow_sweep_compat.yml missing zpool failure assertion")
    require("image inventory unavailable" in HELPER_TEXTS["image_stale"], "image_stale missing inventory passthrough reason")
    require("skopeo inspect failed" in HELPER_TEXTS["image_stale"], "image_stale helper missing fixed skopeo failure reason")
    require('"timeout",' not in HELPER_TEXTS["image_stale"], "image_stale helper still shells out through timeout")
    require("start_new_session=True" in HELPER_TEXTS["image_stale"], "image_stale helper missing isolated process-group timeout handling")
    require("signal.SIGKILL" in HELPER_TEXTS["image_stale"], "image_stale helper missing forced timeout termination")
    require("if not isinstance(payload, dict):" in HELPER_TEXTS["image_stale"], "image_stale helper missing top-level payload shape validation")
    require("normalize_timeout_seconds" in HELPER_TEXTS["image_stale"], "image_stale helper missing timeout normalization")
    require("MAX_TIMEOUT_SECONDS = 300" in HELPER_TEXTS["image_stale"], "image_stale helper missing the 300-second timeout clamp")
    require("image stale controller processing failed" in ROLE_TEXTS["image_stale"], "image_stale missing controller failure reason")
    require("image inventory unavailable" in HELPER_TEXTS["image_cve"], "image_cve missing inventory passthrough reason")
    require('"capped": True' in HELPER_TEXTS["image_cve"] and "LIMIT = 2000" in HELPER_TEXTS["image_cve"], "image_cve helper missing the capped 2000-vulnerability payload limit")
    require('"timeout",' not in HELPER_TEXTS["image_cve"], "image_cve helper still shells out through timeout")
    require("start_new_session=True" in HELPER_TEXTS["image_cve"], "image_cve helper missing isolated process-group timeout handling")
    require("signal.SIGKILL" in HELPER_TEXTS["image_cve"], "image_cve helper missing forced timeout termination")
    require("if not isinstance(payload, dict):" in HELPER_TEXTS["image_cve"], "image_cve helper missing top-level payload shape validation")
    require("normalize_timeout_seconds" in HELPER_TEXTS["image_cve"], "image_cve helper missing timeout normalization")
    require("MAX_TIMEOUT_SECONDS = 300" in HELPER_TEXTS["image_cve"], "image_cve helper missing the 300-second timeout clamp")
    require("image CVE controller processing failed" in ROLE_TEXTS["image_cve"], "image_cve missing controller failure reason")
    require("sudo -n nice -n 19 ionice -c 3 docker save" in HELPER_TEXTS["image_cve"], "image_cve local export must run docker save under nice/ionice")
    require('"--cache-backend",\n                "memory"' in HELPER_TEXTS["image_cve"], "image_cve SBOM generation must not grow the controller's Trivy layer cache")
    require("shutil.rmtree(work_dir, ignore_errors=True)" in HELPER_TEXTS["image_cve"], "image_cve must delete each exported tar after its SBOM is made")
    require("'local_scan'" in ROLE_TEXTS["image_cve"] and "'connections'" in ROLE_TEXTS["image_cve"], "image_cve role missing local-image scan input")
    require("'size'" in ROLE_TEXTS["image_inventory"], "image_inventory local_only missing image size")
    clamped_timeout = "[300, [1, (localirs_image_tool_timeout_seconds | default(300) | int)] | max] | min"
    require(clamped_timeout in ROLE_TEXTS["image_stale"], "image_stale role missing the timeout clamp before helper input")
    require(clamped_timeout in ROLE_TEXTS["image_cve"], "image_cve role missing the timeout clamp before helper input")
    require("'architecture'" in ROLE_TEXTS["image_inventory"], "image_inventory missing architecture normalization")
    require("'variant'" in ROLE_TEXTS["image_inventory"], "image_inventory missing variant normalization")
    require("termhang" in HARNESS_TEXT, "fake tool harness missing SIGTERM-resistant timeout coverage")
    require("ghcr.io/example/array" in HARNESS_TEXT, "fake tool harness missing malformed top-level payload coverage")
    require("normalize_timeout_seconds(301) != 300" in HARNESS_TEXT, "fake tool harness missing the >300 timeout clamp regression")
    require("localirs_proxmox_backup_by_host" in ROLE_TEXTS["proxmox_slow"], "proxmox_slow missing backup output fact")
    require("localirs_proxmox_storage_by_host" in ROLE_TEXTS["proxmox_slow"], "proxmox_slow missing storage output fact")
    require("localirs_proxmox_controller_unavailable" in ROLE_TEXTS["proxmox_slow"], "proxmox_slow missing controller unavailable fact")
    require("no_log: true" in ROLE_TEXTS["proxmox_slow"], "proxmox_slow missing no_log protection on credential-bearing tasks")
    require("proxmox controller processing failed" in ROLE_TEXTS["proxmox_slow"], "proxmox_slow missing controller failure reason")
    require("if not isinstance(payload, dict):" in HELPER_TEXTS["proxmox_slow"], "proxmox_slow helper missing top-level payload shape validation")
    require("NamedTemporaryFile" in HELPER_TEXTS["proxmox_slow"], "proxmox_slow helper missing temporary curl config handling")
    require("--config" in HELPER_TEXTS["proxmox_slow"], "proxmox_slow helper missing curl config-file invocation")
    require("0o600" in HELPER_TEXTS["proxmox_slow"], "proxmox_slow helper missing mode-0600 curl config protection")
    require("cacert =" in HELPER_TEXTS["proxmox_slow"], "proxmox_slow helper missing CA enforcement")
    require('config_file.write("fail\\n")' in HELPER_TEXTS["proxmox_slow"], "proxmox_slow helper missing curl --fail")
    require("connect-timeout =" in HELPER_TEXTS["proxmox_slow"], "proxmox_slow helper missing curl connect timeout")
    require("max-time =" in HELPER_TEXTS["proxmox_slow"], "proxmox_slow helper missing curl max-time")
    require("--insecure" not in HELPER_TEXTS["proxmox_slow"], "proxmox_slow helper still attempts to disable TLS verification")
    require("config_path = config_file.name" in HELPER_TEXTS["proxmox_slow"], "proxmox_slow helper missing early curl config path assignment")
    require(
        "'timeout_seconds': (localirs_proxmox_api_timeout_seconds | default(30) | int)" in ROLE_TEXTS["proxmox_slow"],
        "proxmox_slow role must serialize API timeout as an integer",
    )
    require(
        "'connect_timeout_seconds': (localirs_proxmox_connect_timeout_seconds | default(5) | int)" in ROLE_TEXTS["proxmox_slow"],
        "proxmox_slow role must serialize connect timeout as an integer",
    )
    require(
        "'backup_grace_seconds': (localirs_proxmox_backup_grace_seconds | default(lookup('ansible.builtin.env', 'LOCALIRS_SLOW_PROXMOX_BACKUP_GRACE_SECONDS'), true) | default(93600, true) | int)"
        in ROLE_TEXTS["proxmox_slow"],
        "proxmox_slow role must serialize the backup grace as an integer with the 26h default",
    )
    require("proxmox VMID mapping unavailable" in HELPER_TEXTS["proxmox_slow"], "proxmox_slow helper missing fixed mapping failure reason")
    require("proxmox backup schedule unavailable" in HELPER_TEXTS["proxmox_slow"], "proxmox_slow helper missing fixed schedule failure reason")
    require("proxmox backup history unavailable" in HELPER_TEXTS["proxmox_slow"], "proxmox_slow helper missing fixed history failure reason")
    require("proxmox storage data unavailable" in HELPER_TEXTS["proxmox_slow"], "proxmox_slow helper missing fixed storage failure reason")
    require("proxmox storage node missing from inventory" in HELPER_TEXTS["proxmox_slow"], "proxmox_slow helper missing unknown-node evidence reason")
    require("CONFIG_MODE=600" in PROXMOX_HARNESS_TEXT, "proxmox fake API harness missing curl config mode assertions")
    require("curl-cmdline.log" in PROXMOX_HARNESS_TEXT, "proxmox fake API harness missing argv sentinel capture")
    require('assert_not_contains "$cmdline_file" "$token_id"' in PROXMOX_HARNESS_TEXT, "proxmox fake API harness missing token-id argv redaction coverage")
    require("run_config_write_cleanup_test" in PROXMOX_HARNESS_TEXT, "proxmox fake API harness missing deterministic curl-config write-failure cleanup coverage")
    require("run_config_fchmod_cleanup_test" in PROXMOX_HARNESS_TEXT, "proxmox fake API harness missing deterministic curl-config chmod-failure cleanup coverage")
    require("secret-response-body" in PROXMOX_HARNESS_TEXT, "proxmox fake API harness missing secret body leak coverage")
    require("roguebox" in PROXMOX_HARNESS_TEXT, "proxmox fake API harness missing unknown storage node coverage")
    require("store-84" in PROXMOX_HARNESS_TEXT, "proxmox fake API harness missing storage threshold coverage")
    require("local-lvm" in PROXMOX_HARNESS_TEXT, "proxmox fake API harness missing local-lvm coverage")
    require("truenas-nfs" in PROXMOX_HARNESS_TEXT, "proxmox fake API harness missing truenas-nfs coverage")
    require("mon..fri 22" in PROXMOX_HARNESS_TEXT, "proxmox fake API harness missing weekday calendar schedule coverage")
    require("8/15" in PROXMOX_HARNESS_TEXT, "proxmox fake API harness missing minute-only repeated schedule coverage")
    require("8:00/60" in PROXMOX_HARNESS_TEXT, "proxmox fake API harness missing >=60 repeated schedule coverage")
    require('"expected_within_seconds": 8100' in PROXMOX_HARNESS_TEXT, "proxmox fake API harness missing minute-only repeated schedule window coverage")
    require('"expected_within_seconds": 93600' in PROXMOX_HARNESS_TEXT, "proxmox fake API harness missing >=60 repeated schedule window coverage")
    require('"enabled":"0"' in PROXMOX_HARNESS_TEXT, "proxmox fake API harness missing disabled-string schedule coverage")
    require('"enabled":false' in PROXMOX_HARNESS_TEXT, "proxmox fake API harness missing disabled-bool schedule coverage")
    require('"exclude":["207"]' in PROXMOX_HARNESS_TEXT, "proxmox fake API harness missing exclude-list coverage")
    require('"exclude":"205,206,207"' in PROXMOX_HARNESS_TEXT, "proxmox fake API harness missing exclude-string coverage")
    require("backup-history-500.json" in PROXMOX_HARNESS_TEXT, "proxmox fake API harness missing paginated backup-history coverage")
    slow_text = SLOW_SWEEP.read_text()
    require("fast collector pending" in FAST_SWEEP_TEXT, "fast_sweep.yml missing the pending OpenBSD collector guard")
    require("slow collector pending" in slow_text, "slow_sweep.yml missing the pending OpenBSD collector guard")
    require("localirs_platform" in FAST_SWEEP_TEXT and "localirs_platform" in slow_text, "platform guards are missing from a sweep playbook")
    require("ignore_unreachable: true" in slow_text, "slow_sweep.yml missing ignore_unreachable")
    require("groups['all']" in slow_text, "slow_sweep.yml must assemble from groups['all']")
    require("localirs.sweep.v1" in slow_text, "slow_sweep.yml missing payload schema")
    require("to_json" in slow_text, "slow_sweep.yml missing JSON payload encoding")
    require('mode: "0600"' in slow_text, "slow_sweep.yml missing 0600 output mode")
    require("collected_at" not in slow_text, "slow_sweep.yml must not emit a generated collection timestamp")
    require("generated_at" not in slow_text, "slow_sweep.yml must not emit a generated collection timestamp")
    require("localirs_proxmox_backup_by_host" in slow_text, "slow_sweep.yml missing proxmox backup join")
    require("localirs_proxmox_storage_by_host" in slow_text, "slow_sweep.yml missing proxmox storage join")
    require("localirs_image_stale_by_host" in slow_text, "slow_sweep.yml missing image_stale join")
    require("localirs_image_cve_by_host" in slow_text, "slow_sweep.yml missing image_cve join")
    require("LOCALIRS_SLOW_EOL_CACHE" in slow_text, "slow_sweep.yml missing EOL cache input")
    require("LOCALIRS_SLOW_EOL_PRODUCTS" in slow_text, "slow_sweep.yml missing EOL products input")

    assembly_setup = assembly_items[0]
    assembly_import = assembly_items[1]
    assembly_assert = assembly_items[2]
    require(isinstance(assembly_setup, dict) and assembly_setup.get("hosts") == "localhost", "slow_sweep_assembly_compat.yml must set up fixtures on localhost")
    require(isinstance(assembly_import, dict) and assembly_import.get("import_playbook") == "../slow_sweep.yml", "slow_sweep_assembly_compat.yml must import slow_sweep.yml")
    require(isinstance(assembly_assert, dict) and assembly_assert.get("hosts") == "localhost", "slow_sweep_assembly_compat.yml must assert results on localhost")
    assembly_text = ASSEMBLY_PLAYBOOK.read_text()
    require("unreachablebox" in assembly_text, "slow_sweep_assembly_compat.yml must assert the unreachable-host case")
    require("proxmox storage node missing from inventory" in assembly_text, "slow_sweep_assembly_compat.yml must assert proxmox unknown-node evidence")
    require("os lifecycle data unavailable" in assembly_text, "slow_sweep_assembly_compat.yml must assert the unusable EOL cache result")
    require('localirs_slow_compat_expect_eol_available' in assembly_text, "slow_sweep_assembly_compat.yml must cover both EOL cache usability scenarios")

    compat_children = ((assembly_inventory.get("all") or {}).get("children")) or {}
    require(isinstance(compat_children, dict), "inventory-slow-compat.yml missing all.children")
    for group_name in ("guests", "nodes", "standalone"):
        require(group_name in compat_children, f"inventory-slow-compat.yml missing {group_name}")
    require("unreachablebox" in (((compat_children.get("standalone") or {}).get("hosts")) or {}), "inventory-slow-compat.yml missing the unreachable compat host")

    assembly_runner_text = ASSEMBLY_RUNNER.read_text()
    require("ansible-playbook" in assembly_runner_text, "run-slow-assembly-compat.sh must invoke ansible-playbook")
    require("inventory-slow-compat.yml" in assembly_runner_text, "run-slow-assembly-compat.sh must use inventory-slow-compat.yml")
    require("slow_sweep_assembly_compat.yml" in assembly_runner_text, "run-slow-assembly-compat.sh must run the assembly compat playbook")
    require("run_case true true" in assembly_runner_text, "run-slow-assembly-compat.sh missing the cache-usable scenario")
    require("run_case false false" in assembly_runner_text, "run-slow-assembly-compat.sh missing the cache-unusable scenario")

    inventory = yaml.safe_load(INVENTORY.read_text())
    require(isinstance(inventory, dict), "inventory.yml did not parse as a mapping")
    fixture = yaml.safe_load(SLOW_FIXTURE.read_text())
    require(isinstance(fixture, dict), "sweep-slow-fixture.json did not parse as an object")
    hosts = fixture.get("hosts")
    require(isinstance(hosts, dict) and hosts, "sweep-slow-fixture.json missing hosts")

    inventory_hosts: list[str] = []
    children = (((inventory.get("all") or {}).get("children")) or {})
    require(isinstance(children, dict) and children, "inventory.yml missing all.children")
    guests = children.get("guests") or {}
    truenas = (guests.get("hosts") or {}).get("truenas") if isinstance(guests, dict) else None
    require(isinstance(truenas, dict) and truenas.get("localirs_platform") == "freebsd", "inventory.yml must mark truenas as openbsd")
    for group in children.values():
        if not isinstance(group, dict):
            continue
        group_hosts = group.get("hosts", {})
        if not isinstance(group_hosts, dict):
            continue
        inventory_hosts.extend(group_hosts.keys())

    inventory_hosts = sorted(set(inventory_hosts))
    require(sorted(hosts.keys()) == inventory_hosts, "slow fixture hosts do not match inventory hosts")

    slow_check_names = sorted(
        [
            "os_eol",
            "security_updates",
            "reboot_required",
            "image_stale",
            "image_cve",
            "proxmox_backup_stale",
            "proxmox_storage",
            "zpool_health",
        ]
    )
    unreachable_seen = False
    not_applicable_seen = False
    for host_name, result in hosts.items():
        require(isinstance(result, dict), f"{host_name} result is not an object")
        reachable = result.get("reachable")
        checks = result.get("checks")
        require(isinstance(reachable, bool), f"{host_name} reachable is not a boolean")
        require(isinstance(checks, dict), f"{host_name} checks is not an object")
        if not reachable:
            unreachable_seen = True
            require(checks == {}, f"{host_name} is unreachable but still reports checks")
            continue
        require(sorted(checks.keys()) == slow_check_names, f"{host_name} reachable checks do not match the eight-check contract")
        for check_name, check_result in checks.items():
            require(isinstance(check_result, dict), f"{host_name}/{check_name} is not an object")
            require(check_result.get("status") == "ok" or check_result.get("status") == "unavailable", f"{host_name}/{check_name} has invalid status")
            if check_result.get("status") == "ok":
                data = check_result.get("data")
                require(isinstance(data, dict), f"{host_name}/{check_name} ok result missing object data")
                applicable = data.get("applicable")
                require(isinstance(applicable, bool), f"{host_name}/{check_name} missing applicable boolean")
                if not applicable:
                    not_applicable_seen = True

    require(unreachable_seen, "slow fixture must exercise at least one unreachable host")
    require(not_applicable_seen, "slow fixture must exercise at least one not-applicable slow check")

    print("slow collector static checks passed")


if __name__ == "__main__":
    main()
