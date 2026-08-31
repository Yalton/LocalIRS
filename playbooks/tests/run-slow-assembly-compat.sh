#!/bin/sh
set -eu

repo_root="$(CDPATH= cd -- "$(dirname -- "$0")/../.." && pwd)"
inventory="$repo_root/playbooks/tests/inventory-slow-compat.yml"
playbook="$repo_root/playbooks/tests/slow_sweep_assembly_compat.yml"
ansible_playbook="$(command -v ansible-playbook)"
compat_root="$(mktemp -d)"
trap 'rm -rf "$compat_root"' EXIT

mkdir -p "$compat_root/bin"

write_fake_docker() {
    cat <<'EOF' > "$compat_root/bin/docker"
#!/bin/sh
set -eu

case "${1:-}" in
    info)
        exit 0
        ;;
    ps)
        if [ "$#" -eq 3 ] && [ "$2" = "--format" ] && [ "$3" = "{{.Image}}" ]; then
            exit 0
        fi
        ;;
esac

printf '%s\n' "unexpected docker invocation: $*" >&2
exit 64
EOF
    chmod +x "$compat_root/bin/docker"
}

write_fake_skopeo() {
    cat <<'EOF' > "$compat_root/bin/skopeo"
#!/bin/sh
set -eu

printf '%s\n' "unexpected skopeo invocation: $*" >&2
exit 65
EOF
    chmod +x "$compat_root/bin/skopeo"
}

write_fake_trivy() {
    cat <<'EOF' > "$compat_root/bin/trivy"
#!/bin/sh
set -eu

printf '%s\n' "unexpected trivy invocation: $*" >&2
exit 66
EOF
    chmod +x "$compat_root/bin/trivy"
}

run_case() {
    cache_usable="$1"
    expect_eol="$2"
    output_file="$compat_root/output-$cache_usable.json"

    PATH="$compat_root/bin:/usr/bin:/bin" \
        LOCALIRS_SLOW_COMPAT_ROOT="$compat_root" \
        "$ansible_playbook" \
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

    (
        cd "$repo_root"
        GOWORK=off go run ./cmd/slow-compat-validate "$output_file"
    )
}

write_fake_docker
write_fake_skopeo
write_fake_trivy

run_case true true
run_case false false
