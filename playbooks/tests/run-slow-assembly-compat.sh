#!/bin/sh
set -eu

repo_root="$(CDPATH= cd -- "$(dirname -- "$0")/../.." && pwd)"
inventory="$repo_root/playbooks/tests/inventory-slow-compat.yml"
playbook="$repo_root/playbooks/tests/slow_sweep_assembly_compat.yml"
compat_root="$(mktemp -d)"
trap 'rm -rf "$compat_root"' EXIT

mkdir -p "$compat_root/bin"

run_case() {
    cache_usable="$1"
    expect_eol="$2"
    output_file="$compat_root/output-$cache_usable.json"

    PATH="$compat_root/bin:$PATH" \
        LOCALIRS_SLOW_COMPAT_ROOT="$compat_root" \
        ansible-playbook \
        -i "$inventory" \
        -e "localirs_eol_cache_path=$compat_root/eol-cache.json" \
        -e "localirs_eol_products_path=$compat_root/eol-products.json" \
        -e "localirs_image_registry_auth_file=$compat_root/registry-auth.json" \
        -e "localirs_image_registry_ca_file=$compat_root/registry-ca.pem" \
        -e "localirs_image_tool_timeout_seconds=301" \
        -e "localirs_os_eol_cache_usable=$cache_usable" \
        -e "localirs_output=$output_file" \
        -e "localirs_proxmox_api_timeout_seconds=30" \
        -e "localirs_proxmox_api_url=https://compat.example/api2/json" \
        -e "localirs_proxmox_ca_file=$compat_root/proxmox-ca.pem" \
        -e "localirs_proxmox_connect_timeout_seconds=5" \
        -e "localirs_proxmox_token_id=compat@pam!readonly" \
        -e "localirs_proxmox_token_secret=compat-secret" \
        -e "localirs_slow_compat_expect_eol_available=$expect_eol" \
        -e "localirs_slow_compat_root=$compat_root" \
        -e "localirs_sweep=slow" \
        "$playbook"
}

run_case true true
run_case false false
