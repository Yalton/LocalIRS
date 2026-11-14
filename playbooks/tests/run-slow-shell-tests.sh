#!/bin/sh
set -eu

repo_root="$(CDPATH= cd -- "$(dirname -- "$0")/../.." && pwd)"
run_sweep="$repo_root/playbooks/bin/run-sweep.sh"
update_eol_cache="$repo_root/playbooks/bin/update-eol-cache.sh"

workdir="$(mktemp -d)"
trap 'rm -rf "$workdir"' EXIT

fail() {
    echo "$1" >&2
    exit 1
}

assert_contains() {
    file="$1"
    pattern="$2"
    message="$3"

    if ! grep -q -- "$pattern" "$file"; then
        fail "$message"
    fi
}

assert_not_contains() {
    file="$1"
    pattern="$2"
    message="$3"

    if grep -q -- "$pattern" "$file"; then
        fail "$message"
    fi
}

assert_line_count() {
    file="$1"
    expected="$2"
    message="$3"
    actual="$(wc -l <"$file" | tr -d ' ')"

    if [ "$actual" -ne "$expected" ]; then
        fail "$message"
    fi
}

write_fake_ansible() {
    bin_dir="$1"

    cat <<'EOF' > "$bin_dir/ansible-playbook"
#!/bin/sh
set -eu

log_file="${LOCALIRS_TEST_LOG:?}"
ansible_args="${LOCALIRS_TEST_ARGS:?}"
payload_file="${LOCALIRS_TEST_PAYLOAD:?}"

printf 'ansible-playbook\n' >>"$log_file"
printf '%s\n' "$@" >"$ansible_args"

if [ "${LOCALIRS_TEST_ANSIBLE_MODE:-}" = "hang" ]; then
    # A stalled sweep: a long-lived grandchild (standing in for an ssh
    # client) plus a playbook that never finishes.
    sleep 600 &
    printf '%s\n' "$!" >"${LOCALIRS_TEST_GRANDCHILD_PID:?}"
    wait
fi

output=""
while [ "$#" -gt 0 ]; do
    case "$1" in
        -e)
            case "$2" in
                localirs_output=*)
                    output="${2#localirs_output=}"
                    ;;
            esac
            shift 2
            ;;
        *)
            shift
            ;;
    esac
done

printf '%s\n' "ansible progress" >&2
cp "$payload_file" "$output"
EOF
    chmod +x "$bin_dir/ansible-playbook"
}

write_fake_eol_helper() {
    helper_path="$1"

    cat <<'EOF' > "$helper_path"
#!/bin/sh
set -eu
printf 'update-eol-cache\n' >>"${LOCALIRS_TEST_LOG:?}"
if [ "${LOCALIRS_TEST_EOL_HELPER_MODE:-success}" = "fail" ]; then
    exit 1
fi
EOF
    chmod +x "$helper_path"
}

write_fake_curl() {
    bin_dir="$1"

    cat <<'EOF' > "$bin_dir/curl"
#!/bin/sh
set -eu

log_file="${LOCALIRS_TEST_LOG:?}"
responses_dir="${LOCALIRS_TEST_CURL_RESPONSES:?}"
mode="${LOCALIRS_TEST_CURL_MODE:-success}"
fail_product="${LOCALIRS_TEST_CURL_FAIL_PRODUCT:-}"

printf 'curl %s\n' "$*" >>"$log_file"

url=""
for arg in "$@"; do
    url="$arg"
done

product="${url##*/}"
product="${product%.json}"
selected_mode="success"
if [ -n "$fail_product" ] && [ "$product" = "$fail_product" ]; then
    selected_mode="$mode"
fi

case "$selected_mode" in
    success)
        cat "$responses_dir/$product.json"
        ;;
    invalid)
        cat "$responses_dir/$product.invalid"
        ;;
    partial_fail)
        cat "$responses_dir/$product.partial"
        exit 22
        ;;
    fail)
        exit 22
        ;;
    *)
        echo "unknown LOCALIRS_TEST_CURL_MODE=$selected_mode" >&2
        exit 2
        ;;
esac
EOF
    chmod +x "$bin_dir/curl"
}

write_payload() {
    payload_file="$1"

    cat <<'EOF' > "$payload_file"
{"schema":"localirs.sweep.v1","sweep":"slow","hosts":{"serviceStore":{"reachable":true,"checks":{}},"flowController":{"reachable":true,"checks":{}},"databox":{"reachable":true,"checks":{}},"mediabox":{"reachable":true,"checks":{}},"securityMonitoring":{"reachable":true,"checks":{}},"truenas":{"reachable":true,"checks":{}},"botbox":{"reachable":true,"checks":{}},"gameServers":{"reachable":true,"checks":{}},"webBox":{"reachable":true,"checks":{}},"mlbox":{"reachable":true,"checks":{}},"ansibleBox":{"reachable":true,"checks":{}},"LLCBox":{"reachable":true,"checks":{}}}}
EOF
}

write_products_file() {
    products_file="$1"

    cat <<'EOF' > "$products_file"
{
  "products": [
    {"product": "debian", "os_ids": ["debian"]},
    {"product": "ubuntu", "os_ids": ["ubuntu"]},
    {"product": "centos", "os_ids": ["centos", "centos-stream"]}
  ]
}
EOF
}

write_path_traversal_products_file() {
    products_file="$1"

    cat <<'EOF' > "$products_file"
{
  "products": [
    {"product": "../eol-cache", "os_ids": ["debian"]}
  ]
}
EOF
}

write_response_fixtures() {
    responses_dir="$1"

    mkdir -p "$responses_dir"

    cat <<'EOF' > "$responses_dir/debian.json"
[{"cycle":"12","eol":"2028-06-10"}]
EOF
    cat <<'EOF' > "$responses_dir/ubuntu.json"
[{"cycle":"24.04","eol":"2029-04-25"}]
EOF
    cat <<'EOF' > "$responses_dir/centos.json"
[{"cycle":"7","eol":"2024-06-30"}]
EOF
    cat <<'EOF' > "$responses_dir/ubuntu.invalid"
{"cycle":"24.04"}
EOF
    cat <<'EOF' > "$responses_dir/ubuntu.partial"
[{"cycle":"24.04"
EOF
}

write_valid_cache() {
    cache_file="$1"

    cat <<'EOF' > "$cache_file"
{"debian":[{"cycle":"12","eol":"2028-06-10"}],"ubuntu":[{"cycle":"24.04","eol":"2029-04-25"}],"centos":[{"cycle":"7","eol":"2024-06-30"}]}
EOF
}

run_helper_success_test() {
    helper_dir="$workdir/helper-success"
    bin_dir="$helper_dir/bin"
    responses_dir="$helper_dir/responses"
    products_file="$helper_dir/eol-products.yml"
    cache_file="$helper_dir/eol-cache.json"
    log_file="$helper_dir/commands.log"
    mkdir -p "$bin_dir"

    write_fake_curl "$bin_dir"
    write_products_file "$products_file"
    write_response_fixtures "$responses_dir"
    printf '%s\n' '{"outdated":true}' > "$cache_file"

    old_inode="$(stat -c '%i' "$cache_file")"
    PATH="$bin_dir:$PATH" \
        LOCALIRS_TEST_LOG="$log_file" \
        LOCALIRS_TEST_CURL_RESPONSES="$responses_dir" \
        LOCALIRS_SLOW_EOL_PRODUCTS="$products_file" \
        LOCALIRS_SLOW_EOL_CACHE="$cache_file" \
        "$update_eol_cache"

    new_inode="$(stat -c '%i' "$cache_file")"
    if [ "$old_inode" = "$new_inode" ]; then
        fail "successful refresh did not replace cache via rename"
    fi

    /usr/bin/python3 - "$cache_file" <<'PY'
import json
import sys

with open(sys.argv[1], encoding="utf-8") as handle:
    payload = json.load(handle)

expected = {"debian", "ubuntu", "centos"}
if set(payload) != expected:
    raise SystemExit("cache payload keys mismatch")

for product, entries in payload.items():
    if not isinstance(entries, list) or not entries:
        raise SystemExit(f"{product} entries missing")
    if "cycle" not in entries[0]:
        raise SystemExit(f"{product} cycle missing")
PY

    assert_line_count "$log_file" 3 "refresh did not fetch each configured product exactly once"
    assert_contains "$log_file" 'curl --fail --max-time 30' "refresh did not bound curl requests"
    assert_contains "$log_file" 'https://endoflife.date/api/debian.json' "refresh did not fetch debian"
    assert_contains "$log_file" 'https://endoflife.date/api/ubuntu.json' "refresh did not fetch ubuntu"
    assert_contains "$log_file" 'https://endoflife.date/api/centos.json' "refresh did not fetch centos"
}

run_helper_fallback_test() {
    helper_dir="$workdir/helper-fallback"
    bin_dir="$helper_dir/bin"
    responses_dir="$helper_dir/responses"
    products_file="$helper_dir/eol-products.yml"
    cache_file="$helper_dir/eol-cache.json"
    log_file="$helper_dir/commands.log"
    expected_cache="$helper_dir/expected-cache.json"
    mkdir -p "$bin_dir"

    write_fake_curl "$bin_dir"
    write_products_file "$products_file"
    write_response_fixtures "$responses_dir"
    write_valid_cache "$cache_file"
    cp "$cache_file" "$expected_cache"

    old_inode="$(stat -c '%i' "$cache_file")"
    PATH="$bin_dir:$PATH" \
        LOCALIRS_TEST_LOG="$log_file" \
        LOCALIRS_TEST_CURL_RESPONSES="$responses_dir" \
        LOCALIRS_TEST_CURL_MODE="partial_fail" \
        LOCALIRS_TEST_CURL_FAIL_PRODUCT="ubuntu" \
        LOCALIRS_SLOW_EOL_PRODUCTS="$products_file" \
        LOCALIRS_SLOW_EOL_CACHE="$cache_file" \
        "$update_eol_cache"

    new_inode="$(stat -c '%i' "$cache_file")"
    if [ "$old_inode" != "$new_inode" ]; then
        fail "fallback refresh replaced a fresh valid cache"
    fi

    if ! cmp -s "$expected_cache" "$cache_file"; then
        fail "fallback refresh changed the fresh valid cache"
    fi
}

run_helper_path_traversal_test() {
    helper_dir="$workdir/helper-path-traversal"
    bin_dir="$helper_dir/bin"
    responses_dir="$helper_dir/responses"
    products_file="$helper_dir/eol-products.yml"
    cache_file="$helper_dir/eol-cache.json"
    expected_cache="$helper_dir/expected-cache.json"
    log_file="$helper_dir/commands.log"
    mkdir -p "$bin_dir"

    write_fake_curl "$bin_dir"
    write_path_traversal_products_file "$products_file"
    write_response_fixtures "$responses_dir"
    printf '%s\n' '{"../eol-cache":[{"cycle":"12","eol":"2028-06-10"}]}' > "$cache_file"
    cp "$cache_file" "$expected_cache"

    old_inode="$(stat -c '%i' "$cache_file")"
    if PATH="$bin_dir:$PATH" \
        LOCALIRS_TEST_LOG="$log_file" \
        LOCALIRS_TEST_CURL_RESPONSES="$responses_dir" \
        LOCALIRS_SLOW_EOL_PRODUCTS="$products_file" \
        LOCALIRS_SLOW_EOL_CACHE="$cache_file" \
        "$update_eol_cache" >"$helper_dir/stdout.txt" 2>"$helper_dir/stderr.txt"; then
        fail "path-traversal product unexpectedly succeeded"
    fi

    new_inode="$(stat -c '%i' "$cache_file")"
    if [ "$old_inode" != "$new_inode" ]; then
        fail "path-traversal product replaced the valid cache"
    fi
    if ! cmp -s "$expected_cache" "$cache_file"; then
        fail "path-traversal product changed the valid cache"
    fi
    if [ -s "$log_file" ]; then
        fail "path-traversal product reached curl before validation"
    fi
}

run_helper_rejection_tests() {
    helper_dir="$workdir/helper-reject"
    bin_dir="$helper_dir/bin"
    responses_dir="$helper_dir/responses"
    products_file="$helper_dir/eol-products.yml"
    cache_file="$helper_dir/eol-cache.json"
    stderr_file="$helper_dir/stderr.txt"
    mkdir -p "$bin_dir"

    write_fake_curl "$bin_dir"
    write_products_file "$products_file"
    write_response_fixtures "$responses_dir"

    if PATH="$bin_dir:$PATH" \
        LOCALIRS_TEST_CURL_RESPONSES="$responses_dir" \
        LOCALIRS_TEST_CURL_MODE="fail" \
        LOCALIRS_TEST_CURL_FAIL_PRODUCT="debian" \
        LOCALIRS_SLOW_EOL_PRODUCTS="$products_file" \
        LOCALIRS_SLOW_EOL_CACHE="$cache_file" \
        "$update_eol_cache" >"$helper_dir/missing.stdout" 2>"$stderr_file"; then
        fail "refresh without a cache unexpectedly succeeded"
    fi
    assert_contains "$stderr_file" "valid cached EOL data is unavailable" "missing cache rejection did not explain the failure"

    printf '%s\n' 'not json' > "$cache_file"
    if PATH="$bin_dir:$PATH" \
        LOCALIRS_TEST_CURL_RESPONSES="$responses_dir" \
        LOCALIRS_TEST_CURL_MODE="invalid" \
        LOCALIRS_TEST_CURL_FAIL_PRODUCT="ubuntu" \
        LOCALIRS_SLOW_EOL_PRODUCTS="$products_file" \
        LOCALIRS_SLOW_EOL_CACHE="$cache_file" \
        "$update_eol_cache" >"$helper_dir/corrupt.stdout" 2>"$stderr_file"; then
        fail "refresh with a corrupt cache unexpectedly succeeded"
    fi
    assert_contains "$stderr_file" "valid cached EOL data is unavailable" "corrupt cache rejection did not explain the failure"

    write_valid_cache "$cache_file"
    touch -d '15 days ago' "$cache_file"
    if PATH="$bin_dir:$PATH" \
        LOCALIRS_TEST_CURL_RESPONSES="$responses_dir" \
        LOCALIRS_TEST_CURL_MODE="fail" \
        LOCALIRS_TEST_CURL_FAIL_PRODUCT="debian" \
        LOCALIRS_SLOW_EOL_PRODUCTS="$products_file" \
        LOCALIRS_SLOW_EOL_CACHE="$cache_file" \
        "$update_eol_cache" >"$helper_dir/old.stdout" 2>"$stderr_file"; then
        fail "refresh with a stale cache unexpectedly succeeded"
    fi
    assert_contains "$stderr_file" "valid cached EOL data is unavailable" "stale cache rejection did not explain the failure"
}

assert_process_gone() {
    pid_file="$1"
    message="$2"
    attempts=0

    [ -s "$pid_file" ] || fail "$message (no grandchild pid recorded)"
    pid="$(cat "$pid_file")"
    while kill -0 "$pid" 2>/dev/null; do
        attempts=$((attempts + 1))
        if [ "$attempts" -gt 30 ]; then
            kill -9 "$pid" 2>/dev/null || true
            fail "$message"
        fi
        sleep 0.1
    done
}

run_timeout_tests() {
    timeout_dir="$workdir/timeout"
    bin_dir="$timeout_dir/bin"
    log_file="$timeout_dir/commands.log"
    ansible_args="$timeout_dir/ansible-args.txt"
    payload_file="$timeout_dir/payload.json"
    stderr_file="$timeout_dir/stderr.txt"
    grandchild_pid="$timeout_dir/grandchild.pid"

    mkdir -p "$bin_dir"
    write_fake_ansible "$bin_dir"
    write_payload "$payload_file"

    if PATH="$bin_dir:$PATH" \
        LOCALIRS_TEST_LOG="$log_file" \
        LOCALIRS_TEST_ARGS="$ansible_args" \
        LOCALIRS_TEST_PAYLOAD="$payload_file" \
        LOCALIRS_TEST_ANSIBLE_MODE=hang \
        LOCALIRS_TEST_GRANDCHILD_PID="$grandchild_pid" \
        LOCALIRS_SWEEP_TIMEOUT_SECONDS=1 \
        "$run_sweep" fast >"$timeout_dir/stdout.txt" 2>"$stderr_file"; then
        fail "a hung fast sweep unexpectedly succeeded"
    fi
    assert_contains "$stderr_file" "timed out after 1s" "a hung fast sweep did not report its timeout"
    assert_process_gone "$grandchild_pid" "a timed-out sweep left its playbook's children running"

    : >"$grandchild_pid"
    PATH="$bin_dir:$PATH" \
        LOCALIRS_TEST_LOG="$log_file" \
        LOCALIRS_TEST_ARGS="$ansible_args" \
        LOCALIRS_TEST_PAYLOAD="$payload_file" \
        LOCALIRS_TEST_ANSIBLE_MODE=hang \
        LOCALIRS_TEST_GRANDCHILD_PID="$grandchild_pid" \
        "$run_sweep" fast >"$timeout_dir/stdout.txt" 2>"$stderr_file" &
    sweep_pid=$!
    attempts=0
    until [ -s "$grandchild_pid" ]; do
        attempts=$((attempts + 1))
        [ "$attempts" -le 50 ] || fail "the hung sweep never started its playbook"
        sleep 0.1
    done
    # What the caller sends when its own timeout fires.
    kill -TERM "$sweep_pid"
    if wait "$sweep_pid"; then
        fail "a terminated sweep unexpectedly succeeded"
    fi
    assert_process_gone "$grandchild_pid" "SIGTERM to run-sweep.sh left its playbook's children running"

    if PATH="$bin_dir:$PATH" \
        LOCALIRS_TEST_LOG="$log_file" \
        LOCALIRS_TEST_ARGS="$ansible_args" \
        LOCALIRS_TEST_PAYLOAD="$payload_file" \
        LOCALIRS_SWEEP_TIMEOUT_SECONDS=soon \
        "$run_sweep" fast >"$timeout_dir/stdout.txt" 2>"$stderr_file"; then
        fail "a non-numeric sweep timeout was accepted"
    fi
    assert_contains "$stderr_file" "LOCALIRS_SWEEP_TIMEOUT_SECONDS must be a positive integer" "a bad sweep timeout was not explained"
}

# The trap that passes SIGTERM on to the playbook has to be in place before
# the playbook starts; set after it, a signal between the two lines ends the
# wrapper and leaves the playbook running. That window is a few instructions
# wide and cannot be hit on purpose, so the order is checked in the source.
run_trap_order_test() {
    trap_line="$(grep -n "^trap '.*' TERM INT HUP\$" "$run_sweep" | head -n 1 | cut -d: -f1)"
    start_line="$(grep -n '^timeout --kill-after=.* ansible-playbook .*&$' "$run_sweep" | head -n 1 | cut -d: -f1)"
    [ -n "$trap_line" ] || fail "run-sweep.sh has no TERM/INT/HUP trap"
    [ -n "$start_line" ] || fail "run-sweep.sh does not start the playbook as a background job under timeout"
    [ "$trap_line" -lt "$start_line" ] || fail "run-sweep.sh sets its signal trap after starting the playbook"
    trap_text="$(sed -n "${trap_line}p" "$run_sweep")"
    case "$trap_text" in
        *'[ -n "$playbook_pid" ]'*) ;;
        *) fail "run-sweep.sh's signal trap does not guard an unset playbook pid" ;;
    esac
    case "$trap_text" in
        *'stop_requested=1'*) ;;
        *) fail "run-sweep.sh's signal trap does not remember a signal that arrives before the playbook's pid is known" ;;
    esac
}

run_wrapper_tests() {
    wrapper_dir="$workdir/wrapper"
    bin_dir="$wrapper_dir/bin"
    helper_path="$wrapper_dir/update-eol-cache"
    log_file="$wrapper_dir/commands.log"
    ansible_args="$wrapper_dir/ansible-args.txt"
    payload_file="$wrapper_dir/payload.json"
    stdout_file="$wrapper_dir/stdout.txt"
    stderr_file="$wrapper_dir/stderr.txt"
  env_file="$wrapper_dir/slow.env"
  ansible_only_env="$wrapper_dir/slow-ansible-only.env"
    insecure_env="$wrapper_dir/slow-insecure.env"
    expected_hosts="serviceStore flowController databox mediabox securityMonitoring truenas botbox gameServers webBox mlbox ansibleBox LLCBox"
    expected_host_count=12

    mkdir -p "$bin_dir"
    write_fake_ansible "$bin_dir"
    write_fake_eol_helper "$helper_path"
    write_payload "$payload_file"

    cat <<EOF > "$env_file"
LOCALIRS_SLOW_EOL_CACHE=$wrapper_dir/eol-cache.json
LOCALIRS_SLOW_EOL_PRODUCTS=$wrapper_dir/eol-products.yml
LOCALIRS_SLOW_PROXMOX_API_URL=https://pve.example/api2/json
LOCALIRS_SLOW_PROXMOX_TOKEN_ID=localirs@pam!readonly
LOCALIRS_SLOW_PROXMOX_TOKEN_SECRET=deployment-secret
LOCALIRS_SLOW_PROXMOX_CA_FILE=/etc/ssl/certs/ca-certificates.crt
LOCALIRS_SLOW_REGISTRY_AUTH_FILE=/etc/localirs/containers-auth.json
EOF
  chmod 600 "$env_file"
  cat <<EOF > "$ansible_only_env"
LOCALIRS_SLOW_EOL_CACHE=$wrapper_dir/eol-cache.json
LOCALIRS_SLOW_EOL_PRODUCTS=$wrapper_dir/eol-products.yml
EOF
  chmod 600 "$ansible_only_env"
    cp "$env_file" "$insecure_env"
    chmod 644 "$insecure_env"

    if PATH="$bin_dir:$PATH" \
        LOCALIRS_TEST_LOG="$log_file" \
        LOCALIRS_TEST_ARGS="$ansible_args" \
        LOCALIRS_TEST_PAYLOAD="$payload_file" \
        LOCALIRS_UPDATE_EOL_CACHE_BIN="$helper_path" \
        "$run_sweep" bad >"$wrapper_dir/bad.stdout" 2>"$stderr_file"; then
        fail "run-sweep.sh bad unexpectedly succeeded"
    fi
    if [ -s "$log_file" ]; then
        fail "invalid sweep invoked helper commands"
    fi
    assert_contains "$stderr_file" "usage: run-sweep.sh <fast|slow>" "invalid sweep did not report usage"

    : > "$log_file"
    PATH="$bin_dir:$PATH" \
        LOCALIRS_TEST_LOG="$log_file" \
        LOCALIRS_TEST_ARGS="$ansible_args" \
        LOCALIRS_TEST_PAYLOAD="$payload_file" \
        LOCALIRS_UPDATE_EOL_CACHE_BIN="$helper_path" \
        "$run_sweep" fast >"$stdout_file" 2>"$stderr_file"

    if ! cmp -s "$payload_file" "$stdout_file"; then
        fail "fast sweep stdout did not match payload exactly"
    fi
    assert_line_count "$log_file" 1 "fast sweep should only invoke ansible-playbook"
    assert_not_contains "$log_file" "update-eol-cache" "fast sweep unexpectedly refreshed the EOL cache"
    assert_contains "$ansible_args" '^localirs_sweep=fast$' "fast sweep did not pass localirs_sweep=fast to ansible"

    : > "$log_file"
    PATH="$bin_dir:$PATH" \
        LOCALIRS_TEST_LOG="$log_file" \
        LOCALIRS_TEST_ARGS="$ansible_args" \
        LOCALIRS_TEST_PAYLOAD="$payload_file" \
        LOCALIRS_SLOW_ENV_FILE="$env_file" \
        LOCALIRS_UPDATE_EOL_CACHE_BIN="$helper_path" \
        "$run_sweep" slow >"$stdout_file" 2>"$stderr_file"

    if ! cmp -s "$payload_file" "$stdout_file"; then
        fail "slow sweep stdout did not match payload exactly"
    fi

    actual_host_count="$(grep -o '"reachable":true' "$stdout_file" | wc -l | tr -d ' ')"
    if [ "$actual_host_count" -ne "$expected_host_count" ]; then
        fail "slow payload had $actual_host_count hosts, expected $expected_host_count"
    fi

    for host in $expected_hosts; do
        if ! grep -q "\"$host\":{\"reachable\":true,\"checks\":{}}" "$stdout_file"; then
            fail "slow payload omitted inventory target $host"
        fi
    done

    assert_contains "$stderr_file" "ansible progress" "slow sweep did not preserve ansible stderr"
    assert_line_count "$log_file" 2 "slow sweep should invoke the cache helper before ansible-playbook"
    assert_contains "$log_file" '^update-eol-cache$' "slow sweep did not invoke the EOL cache helper"
    assert_contains "$log_file" '^ansible-playbook$' "slow sweep did not invoke ansible-playbook"
    assert_contains "$ansible_args" '^localirs_sweep=slow$' "slow sweep did not pass localirs_sweep=slow to ansible"
    assert_contains "$ansible_args" '^localirs_os_eol_cache_usable=true$' "slow sweep did not mark a usable EOL cache"
    assert_contains "$ansible_args" "slow_sweep.yml" "slow sweep did not target slow_sweep.yml"
    assert_not_contains "$ansible_args" "LOCALIRS_SLOW_" "slow sweep leaked controller env names into ansible arguments"
  assert_not_contains "$ansible_args" "deployment-secret" "slow sweep leaked a controller secret into ansible arguments"

  : > "$log_file"
  PATH="$bin_dir:$PATH" \
    LOCALIRS_TEST_LOG="$log_file" \
    LOCALIRS_TEST_ARGS="$ansible_args" \
    LOCALIRS_TEST_PAYLOAD="$payload_file" \
    LOCALIRS_SLOW_ENV_FILE="$ansible_only_env" \
    LOCALIRS_UPDATE_EOL_CACHE_BIN="$helper_path" \
    "$run_sweep" slow >"$wrapper_dir/ansible-only.stdout" 2>"$stderr_file"
  assert_line_count "$log_file" 2 "Ansible-only slow sweep should invoke helper and ansible-playbook"
  if ! cmp -s "$payload_file" "$wrapper_dir/ansible-only.stdout"; then
    fail "Ansible-only slow sweep stdout did not match payload"
  fi

  : > "$log_file"
    PATH="$bin_dir:$PATH" \
        LOCALIRS_TEST_LOG="$log_file" \
        LOCALIRS_TEST_ARGS="$ansible_args" \
        LOCALIRS_TEST_PAYLOAD="$payload_file" \
        LOCALIRS_TEST_EOL_HELPER_MODE="fail" \
        LOCALIRS_SLOW_ENV_FILE="$env_file" \
        LOCALIRS_UPDATE_EOL_CACHE_BIN="$helper_path" \
        "$run_sweep" slow >"$wrapper_dir/helper-fail.stdout" 2>"$stderr_file"

    assert_line_count "$log_file" 2 "slow sweep with an unusable EOL cache should still invoke the helper then ansible-playbook"
    assert_contains "$ansible_args" '^localirs_os_eol_cache_usable=false$' "slow sweep did not mark an unusable EOL cache"
    assert_contains "$stderr_file" "warning: EOL cache refresh failed; slow sweep will continue without refreshed lifecycle data" "slow sweep did not warn when the EOL cache helper failed"

    : > "$log_file"
    if PATH="$bin_dir:$PATH" \
        LOCALIRS_TEST_LOG="$log_file" \
        LOCALIRS_TEST_ARGS="$ansible_args" \
        LOCALIRS_TEST_PAYLOAD="$payload_file" \
        LOCALIRS_SLOW_ENV_FILE="$insecure_env" \
        LOCALIRS_UPDATE_EOL_CACHE_BIN="$helper_path" \
        "$run_sweep" slow >"$wrapper_dir/insecure.stdout" 2>"$stderr_file"; then
        fail "slow sweep with insecure env unexpectedly succeeded"
    fi
    if [ -s "$log_file" ]; then
        fail "slow sweep with insecure env invoked helper commands"
    fi
    assert_contains "$stderr_file" "slow.env permissions are too broad" "slow sweep did not reject insecure env permissions"
}

run_helper_success_test
run_helper_fallback_test
run_helper_path_traversal_test
run_helper_rejection_tests
run_wrapper_tests
run_timeout_tests
run_trap_order_test

sh -n "$update_eol_cache"
sh -n "$run_sweep"
sh -n "$0"
