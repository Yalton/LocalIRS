#!/usr/bin/env python3

from __future__ import annotations

import sys
from pathlib import Path

import yaml


ROOT = Path(__file__).resolve().parents[2]
PLAYBOOK = ROOT / "playbooks/tests/slow_sweep_compat.yml"

ROLE_TEXTS = {
    "security_updates": (ROOT / "playbooks/roles/security_updates/tasks/main.yml").read_text(),
    "reboot_required": (ROOT / "playbooks/roles/reboot_required/tasks/main.yml").read_text(),
    "image_inventory": (ROOT / "playbooks/roles/image_inventory/tasks/main.yml").read_text(),
    "zpool_health": (ROOT / "playbooks/roles/zpool_health/tasks/main.yml").read_text(),
}

COMPAT_TEXT = PLAYBOOK.read_text()


def fail(message: str) -> None:
    print(message, file=sys.stderr)
    raise SystemExit(1)


def require(condition: bool, message: str) -> None:
    if not condition:
        fail(message)


def main() -> None:
    plays = yaml.safe_load(COMPAT_TEXT)
    require(isinstance(plays, list) and plays, "slow_sweep_compat.yml did not parse as a play list")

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

    print("slow collector static checks passed")


if __name__ == "__main__":
    main()
