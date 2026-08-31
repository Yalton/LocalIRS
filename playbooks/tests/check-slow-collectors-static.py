#!/usr/bin/env python3

from __future__ import annotations

import sys
from pathlib import Path

import yaml


ROOT = Path(__file__).resolve().parents[2]
PLAYBOOK = ROOT / "playbooks/tests/slow_sweep_compat.yml"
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


def fail(message: str) -> None:
    print(message, file=sys.stderr)
    raise SystemExit(1)


def require(condition: bool, message: str) -> None:
    if not condition:
        fail(message)


def main() -> None:
    require(SLOW_SWEEP.is_file(), "slow_sweep.yml is missing")
    plays = yaml.safe_load(COMPAT_TEXT)
    require(isinstance(plays, list) and plays, "slow_sweep_compat.yml did not parse as a play list")
    slow_plays = yaml.safe_load(SLOW_SWEEP.read_text())
    require(isinstance(slow_plays, list) and len(slow_plays) == 2, "slow_sweep.yml did not parse as a two-play list")
    for role_name in ("image_stale", "image_cve", "proxmox_slow"):
        tasks = yaml.safe_load(ROLE_TEXTS[role_name])
        require(isinstance(tasks, list) and tasks, f"{role_name} tasks did not parse as a task list")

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
    require("image stale controller processing failed" in ROLE_TEXTS["image_stale"], "image_stale missing controller failure reason")
    require("image inventory unavailable" in HELPER_TEXTS["image_cve"], "image_cve missing inventory passthrough reason")
    require("trivy image payload exceeded 2000 vulnerabilities" in HELPER_TEXTS["image_cve"], "image_cve helper missing payload cap reason")
    require('"timeout",' not in HELPER_TEXTS["image_cve"], "image_cve helper still shells out through timeout")
    require("start_new_session=True" in HELPER_TEXTS["image_cve"], "image_cve helper missing isolated process-group timeout handling")
    require("signal.SIGKILL" in HELPER_TEXTS["image_cve"], "image_cve helper missing forced timeout termination")
    require("if not isinstance(payload, dict):" in HELPER_TEXTS["image_cve"], "image_cve helper missing top-level payload shape validation")
    require("image CVE controller processing failed" in ROLE_TEXTS["image_cve"], "image_cve missing controller failure reason")
    require("'architecture'" in ROLE_TEXTS["image_inventory"], "image_inventory missing architecture normalization")
    require("'variant'" in ROLE_TEXTS["image_inventory"], "image_inventory missing variant normalization")
    require("termhang" in HARNESS_TEXT, "fake tool harness missing SIGTERM-resistant timeout coverage")
    require("ghcr.io/example/array" in HARNESS_TEXT, "fake tool harness missing malformed top-level payload coverage")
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

    inventory = yaml.safe_load(INVENTORY.read_text())
    require(isinstance(inventory, dict), "inventory.yml did not parse as a mapping")
    fixture = yaml.safe_load(SLOW_FIXTURE.read_text())
    require(isinstance(fixture, dict), "sweep-slow-fixture.json did not parse as an object")
    hosts = fixture.get("hosts")
    require(isinstance(hosts, dict) and hosts, "sweep-slow-fixture.json missing hosts")

    inventory_hosts: list[str] = []
    children = (((inventory.get("all") or {}).get("children")) or {})
    require(isinstance(children, dict) and children, "inventory.yml missing all.children")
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
