#!/bin/sh
set -eu

repo_root="$(CDPATH= cd -- "$(dirname -- "$0")/../.." && pwd)"
run_sweep="$repo_root/playbooks/bin/run-sweep.sh"

workdir="$(mktemp -d)"
trap 'rm -rf "$workdir"' EXIT

bin_dir="$workdir/bin"
mkdir -p "$bin_dir"

log_file="$workdir/commands.log"
ansible_args="$workdir/ansible-args.txt"
payload_file="$workdir/payload.json"
expected_hosts="serviceStore flowController databox mediabox securityMonitoring truenas botbox gameServers webBox mlbox ansibleBox kasm devbox LLCBox godmachine nexus proxbox proxlink pi-one pi-two"
expected_host_count=20

cat <<'EOF' > "$bin_dir/ansible-playbook"
#!/bin/sh
set -eu

log_file="${LOCALIRS_TEST_LOG:?}"
ansible_args="${LOCALIRS_TEST_ARGS:?}"
payload_file="${LOCALIRS_TEST_PAYLOAD:?}"

printf 'ansible-playbook\n' >>"$log_file"
printf '%s\n' "$@" >"$ansible_args"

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

cat <<'EOF' > "$bin_dir/curl"
#!/bin/sh
set -eu
printf 'curl\n' >>"${LOCALIRS_TEST_LOG:?}"
exit 99
EOF
chmod +x "$bin_dir/curl"

cat <<'EOF' > "$bin_dir/python3"
#!/bin/sh
set -eu
printf 'python3\n' >>"${LOCALIRS_TEST_LOG:?}"
exit 99
EOF
chmod +x "$bin_dir/python3"

cat <<'EOF' > "$payload_file"
{"schema":"localirs.sweep.v1","sweep":"slow","hosts":{"serviceStore":{"reachable":true,"checks":{}},"flowController":{"reachable":true,"checks":{}},"databox":{"reachable":true,"checks":{}},"mediabox":{"reachable":true,"checks":{}},"securityMonitoring":{"reachable":true,"checks":{}},"truenas":{"reachable":true,"checks":{}},"botbox":{"reachable":true,"checks":{}},"gameServers":{"reachable":true,"checks":{}},"webBox":{"reachable":true,"checks":{}},"mlbox":{"reachable":true,"checks":{}},"ansibleBox":{"reachable":true,"checks":{}},"kasm":{"reachable":true,"checks":{}},"devbox":{"reachable":true,"checks":{}},"LLCBox":{"reachable":true,"checks":{}},"godmachine":{"reachable":true,"checks":{}},"nexus":{"reachable":true,"checks":{}},"proxbox":{"reachable":true,"checks":{}},"proxlink":{"reachable":true,"checks":{}},"pi-one":{"reachable":true,"checks":{}},"pi-two":{"reachable":true,"checks":{}}}}
EOF

stderr_bad="$workdir/bad.stderr"
if PATH="$bin_dir:$PATH" \
    LOCALIRS_TEST_LOG="$log_file" \
    LOCALIRS_TEST_ARGS="$ansible_args" \
    LOCALIRS_TEST_PAYLOAD="$payload_file" \
    "$run_sweep" bad >"$workdir/bad.stdout" 2>"$stderr_bad"; then
    echo "run-sweep.sh bad unexpectedly succeeded" >&2
    exit 1
fi

if [ -s "$log_file" ]; then
    echo "invalid sweep invoked helper commands" >&2
    exit 1
fi

if ! grep -q "usage: run-sweep.sh <fast|slow>" "$stderr_bad"; then
    echo "invalid sweep did not report usage" >&2
    exit 1
fi

stderr_slow="$workdir/slow.stderr"
stdout_slow="$workdir/slow.stdout"
PATH="$bin_dir:$PATH" \
    LOCALIRS_TEST_LOG="$log_file" \
    LOCALIRS_TEST_ARGS="$ansible_args" \
    LOCALIRS_TEST_PAYLOAD="$payload_file" \
    "$run_sweep" slow >"$stdout_slow" 2>"$stderr_slow"

if ! cmp -s "$payload_file" "$stdout_slow"; then
    echo "slow sweep stdout did not match payload exactly" >&2
    exit 1
fi

actual_host_count="$(grep -o '"reachable":true' "$stdout_slow" | wc -l | tr -d ' ')"
if [ "$actual_host_count" -ne "$expected_host_count" ]; then
    echo "slow payload had $actual_host_count hosts, expected $expected_host_count" >&2
    exit 1
fi

for host in $expected_hosts; do
    if ! grep -q "\"$host\":{\"reachable\":true,\"checks\":{}}" "$stdout_slow"; then
        echo "slow payload omitted inventory target $host" >&2
        exit 1
    fi
done

if ! grep -q "ansible progress" "$stderr_slow"; then
    echo "slow sweep did not preserve ansible stderr" >&2
    exit 1
fi

if [ "$(wc -l <"$log_file")" -ne 1 ]; then
    echo "expected exactly one helper invocation during slow sweep" >&2
    exit 1
fi

if grep -q "bad_sweep.yml" "$ansible_args"; then
    echo "invalid sweep reached ansible arguments" >&2
    exit 1
fi

if ! grep -q '^localirs_sweep=slow$' "$ansible_args"; then
    echo "slow sweep did not pass localirs_sweep=slow to ansible" >&2
    exit 1
fi

if ! grep -q "slow_sweep.yml" "$ansible_args"; then
    echo "slow sweep did not target slow_sweep.yml" >&2
    exit 1
fi

sh -n "$run_sweep"
sh -n "$0"
