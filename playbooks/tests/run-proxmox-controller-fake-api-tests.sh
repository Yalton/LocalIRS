#!/bin/sh
set -eu

repo_root="$(CDPATH= cd -- "$(dirname -- "$0")/../.." && pwd)"
helper="$repo_root/playbooks/roles/proxmox_slow/files/localirs-proxmox-slow.py"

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

assert_file_missing() {
    path="$1"
    message="$2"

    if [ -e "$path" ]; then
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

write_fake_curl() {
    bin_dir="$1"

    cat <<'EOF' > "$bin_dir/curl"
#!/bin/sh
set -eu

log_file="${LOCALIRS_TEST_LOG:?}"
responses_dir="${LOCALIRS_TEST_RESPONSES:?}"
mode="${LOCALIRS_TEST_MODE:-success}"
target_override="${LOCALIRS_TEST_FAIL_TARGET:-}"
cmdline_log="${LOCALIRS_TEST_CMDLINE_LOG:-}"

auth_header="absent"
cacert=""
max_time=""
connect_timeout=""
fail_flag="absent"
insecure_flag="absent"
config_path=""
config_mode=""
url=""

if [ -n "$cmdline_log" ] && [ -r "/proc/$$/cmdline" ]; then
    tr '\000' '\n' < "/proc/$$/cmdline" >>"$cmdline_log"
    printf '%s\n' '---' >>"$cmdline_log"
fi

read_config_file() {
    config_file="$1"

    while IFS= read -r raw_line || [ -n "$raw_line" ]; do
        line="$(printf '%s' "$raw_line" | sed 's/^[[:space:]]*//; s/[[:space:]]*$//')"
        [ -n "$line" ] || continue
        case "$line" in
            \#*)
                continue
                ;;
            header*=*)
                value="${line#*=}"
                value="$(printf '%s' "$value" | sed 's/^[[:space:]]*//; s/^"//; s/"$//')"
                case "$value" in
                    Authorization:*)
                        auth_header="present"
                        ;;
                esac
                ;;
            cacert*=*)
                value="${line#*=}"
                cacert="$(printf '%s' "$value" | sed 's/^[[:space:]]*//; s/^"//; s/"$//')"
                ;;
            max-time*=*)
                value="${line#*=}"
                max_time="$(printf '%s' "$value" | sed 's/^[[:space:]]*//; s/^"//; s/"$//')"
                ;;
            connect-timeout*=*)
                value="${line#*=}"
                connect_timeout="$(printf '%s' "$value" | sed 's/^[[:space:]]*//; s/^"//; s/"$//')"
                ;;
            fail|fail=*)
                fail_flag="present"
                ;;
            insecure|insecure=*)
                insecure_flag="present"
                ;;
            url*=*)
                value="${line#*=}"
                url="$(printf '%s' "$value" | sed 's/^[[:space:]]*//; s/^"//; s/"$//')"
                ;;
        esac
    done < "$config_file"
}

while [ "$#" -gt 0 ]; do
    case "$1" in
        -K|--config)
            config_path="$2"
            config_mode="$(stat -c '%a' "$config_path")"
            read_config_file "$config_path"
            shift 2
            ;;
        -H|--header)
            case "$2" in
                Authorization:*)
                    auth_header="present"
                    ;;
            esac
            shift 2
            ;;
        --cacert)
            cacert="$2"
            shift 2
            ;;
        --max-time)
            max_time="$2"
            shift 2
            ;;
        --connect-timeout)
            connect_timeout="$2"
            shift 2
            ;;
        --fail)
            fail_flag="present"
            shift
            ;;
        --insecure)
            insecure_flag="present"
            shift
            ;;
        --silent|--show-error)
            shift
            ;;
        *)
            url="$1"
            shift
            ;;
    esac
done

# Route like PVE 9: each endpoint has a parameter schema, and any parameter
# outside it is HTTP 400 "property is not defined in schema". curl --fail
# turns that into exit 22. Accepting unknown parameters here is how the
# /cluster/tasks?typefilter=... regression (homelab-rt3) shipped.
api_path="${url#*/api2/json}"
query_string=""
case "$api_path" in
    *\?*)
        query_string="${api_path#*\?}"
        api_path="${api_path%%\?*}"
        ;;
esac

history_start="0"
history_node=""
history_upid=""
allowed_params=""
case "$api_path" in
    /cluster/resources)
        allowed_params="type"
        case "&$query_string&" in
            *"&type=vm&"*) target="vm-map" ;;
            *"&type=storage&"*) target="storage" ;;
            *) target="unexpected" ;;
        esac
        ;;
    /cluster/backup)
        target="backup-jobs"
        ;;
    /cluster/tasks)
        # PVE 9 defines no parameters on /cluster/tasks at all.
        target="cluster-tasks"
        ;;
    /nodes/*/tasks/*/log)
        target="backup-history"
        allowed_params="start limit download"
        history_upid="${api_path#/nodes/*/tasks/}"
        history_upid="${history_upid%/log}"
        history_upid="$(printf '%s' "$history_upid" | sed 's/%3A/:/g; s/%40/@/g; s/%21/!/g')"
        ;;
    /nodes/*/tasks)
        target="backup-history"
        allowed_params="start limit vmid typefilter userfilter errors source statusfilter since until"
        history_node="${api_path#/nodes/}"
        history_node="${history_node%/tasks}"
        ;;
    *)
        target="unexpected"
        ;;
esac
if [ "$target" = "unexpected" ]; then
    printf '%s\n' "unexpected proxmox url: $url" >&2
    exit 2
fi

old_ifs="$IFS"
IFS='&'
for pair in $query_string; do
    name="${pair%%=*}"
    case " $allowed_params " in
        *" $name "*) ;;
        *)
            IFS="$old_ifs"
            printf 'curl REJECTED param=%s URL=%s\n' "$name" "$url" >>"$log_file"
            exit 22
            ;;
    esac
    case "$pair" in
        start=*) history_start="${pair#start=}" ;;
    esac
done
IFS="$old_ifs"

printf 'curl AUTH_HEADER=%s CONFIG_PATH=%s CONFIG_MODE=%s CACERT=%s MAX_TIME=%s CONNECT_TIMEOUT=%s FAIL=%s INSECURE=%s URL=%s\n' \
    "$auth_header" "$config_path" "$config_mode" "$cacert" "$max_time" "$connect_timeout" "$fail_flag" "$insecure_flag" "$url" >>"$log_file"

selected_mode="success"
if [ -n "$target_override" ] && [ "$target" = "$target_override" ]; then
    selected_mode="$mode"
fi

case "$selected_mode" in
    success)
        # A node's task list is tasks-<node>[-<start>].json, falling back to
        # the shared backup-history[-<start>].json; a task log is
        # log-<upid>.json.
        if [ -n "$history_upid" ]; then
            cat "$responses_dir/log-$history_upid.json"
        elif [ -n "$history_node" ] && [ -f "$responses_dir/tasks-$history_node-$history_start.json" ]; then
            cat "$responses_dir/tasks-$history_node-$history_start.json"
        elif [ -n "$history_node" ] && [ -f "$responses_dir/tasks-$history_node.json" ]; then
            cat "$responses_dir/tasks-$history_node.json"
        elif [ "$target" = "backup-history" ] && [ -f "$responses_dir/$target-$history_start.json" ]; then
            cat "$responses_dir/$target-$history_start.json"
        elif [ -f "$responses_dir/$target.json" ]; then
            cat "$responses_dir/$target.json"
        else
            printf '%s\n' '{"data":[]}'
        fi
        ;;
    invalid_json)
        cat "$responses_dir/$target.invalid"
        ;;
    http_fail)
        printf '%s\n' 'secret-response-body' >&1
        printf '%s\n' 'secret-http-stderr' >&2
        exit 22
        ;;
    *)
        printf '%s\n' "unknown LOCALIRS_TEST_MODE=$selected_mode" >&2
        exit 2
        ;;
esac
EOF
    chmod +x "$bin_dir/curl"
}

write_input() {
    input_file="$1"
    api_url="$2"
    token_id="$3"
    token_secret="$4"
    ca_file="$5"

    # backup_grace_seconds is pinned to the old 2h here so the window
    # arithmetic in these expectations stays exact; the 26h default is
    # checked by run_guest_on_non_inventory_node_test and
    # run_weekly_job_default_grace_test, which omit it.
    cat <<EOF > "$input_file"
{"api_url":"$api_url","token_id":"$token_id","token_secret":"$token_secret","ca_file":"$ca_file","timeout_seconds":30,"connect_timeout_seconds":5,"backup_grace_seconds":7200,"guest_vmid_by_host":{"serviceStore":202,"flowController":203,"databox":205,"mediabox":206,"securityMonitoring":207},"node_hosts":["godmachine","nexus","proxbox","proxlink"]}
EOF
}

write_success_fixtures() {
    responses_dir="$1"
    mkdir -p "$responses_dir"

    cat <<'EOF' > "$responses_dir/vm-map.json"
{"data":[
  {"vmid":202,"node":"godmachine","type":"qemu"},
  {"vmid":205,"node":"nexus","type":"qemu"},
  {"vmid":206,"node":"proxbox","type":"qemu"},
  {"vmid":207,"node":"proxlink","type":"qemu"}
]}
EOF

    cat <<'EOF' > "$responses_dir/backup-jobs.json"
{"data":[
  {"id":"daily-1","schedule":"daily","vmid":"202,206,207"},
  {"id":"schedule-missing","vmid":"205"}
]}
EOF

    # godmachine: a single-guest task (id is the VMID, as on PVE 9).
    cat <<'EOF' > "$responses_dir/tasks-godmachine.json"
{"data":[
  {"upid":"UPID:godmachine:0001:0002:68B33A40:vzdump:202:root@pam:","id":"202","type":"vzdump","status":"OK","starttime":1788111000,"endtime":1788112800}
]}
EOF

    # proxbox: a scheduled multi-guest job whose only guest failed, so the
    # task log has no "Finished Backup" line for 206.
    cat <<'EOF' > "$responses_dir/tasks-proxbox.json"
{"data":[
  {"upid":"UPID:proxbox:0003:0004:68B1E8C0:vzdump::root@pam:","id":"","type":"vzdump","status":"job errors","starttime":1788012000,"endtime":1788013000}
]}
EOF
    cat <<'EOF' > "$responses_dir/log-UPID:proxbox:0003:0004:68B1E8C0:vzdump::root@pam:.json"
{"data":[
  {"n":1,"t":"INFO: starting new backup job: vzdump --all 1 --storage truenas-nfs"},
  {"n":2,"t":"INFO: Starting Backup of VM 206 (qemu)"},
  {"n":3,"t":"INFO: Backup started at 2026-08-29 03:00:00"},
  {"n":4,"t":"ERROR: Backup of VM 206 failed - storage unavailable"},
  {"n":5,"t":"INFO: Backup job finished with errors"}
]}
EOF

    # proxlink: a scheduled multi-guest job. The task started 23:00:00Z
    # (18:00 node-local, UTC-5); 207 started 18:00:05 local and took
    # 00:59:55, so it finished 2026-08-29T00:00:00Z, well before the task
    # ended. 999 is not a monitored guest.
    cat <<'EOF' > "$responses_dir/tasks-proxlink.json"
{"data":[
  {"upid":"UPID:proxlink:0005:0006:68B0DF00:vzdump::root@pam:","id":"","type":"vzdump","status":"OK","starttime":1787958000,"endtime":1787970000}
]}
EOF
    cat <<'EOF' > "$responses_dir/log-UPID:proxlink:0005:0006:68B0DF00:vzdump::root@pam:.json"
{"data":[
  {"n":1,"t":"INFO: starting new backup job: vzdump --all 1 --storage truenas-nfs"},
  {"n":2,"t":"INFO: Starting Backup of VM 207 (qemu)"},
  {"n":3,"t":"INFO: Backup started at 2026-08-28 18:00:05"},
  {"n":4,"t":"INFO: Finished Backup of VM 207 (00:59:55)"},
  {"n":5,"t":"INFO: Starting Backup of VM 999 (qemu)"},
  {"n":6,"t":"INFO: Backup started at 2026-08-28 19:00:10"},
  {"n":7,"t":"INFO: Finished Backup of VM 999 (02:00:00)"},
  {"n":8,"t":"INFO: Backup job finished successfully"}
]}
EOF

    cat <<'EOF' > "$responses_dir/storage.json"
{"data":[
  {"node":"godmachine","storage":"store-84","disk":84,"maxdisk":100},
  {"node":"godmachine","storage":"store-85","disk":85,"maxdisk":100},
  {"node":"nexus","storage":"store-91","disk":91,"maxdisk":100},
  {"node":"proxbox","storage":"local-lvm","disk":92,"maxdisk":100},
  {"node":"proxlink","storage":"truenas-nfs","disk":100,"maxdisk":100},
  {"node":"roguebox","storage":"mystery-store","disk":50,"maxdisk":100}
]}
EOF

    cat <<'EOF' > "$responses_dir/vm-map.invalid"
{"data":[
EOF
    cat <<'EOF' > "$responses_dir/backup-jobs.invalid"
{"data":[
EOF
    cat <<'EOF' > "$responses_dir/backup-history.invalid"
{"data":[
EOF
    cat <<'EOF' > "$responses_dir/storage.invalid"
{"data":[
EOF
}

run_success_test() {
    test_dir="$workdir/success"
    bin_dir="$test_dir/bin"
    responses_dir="$test_dir/responses"
    input_file="$test_dir/input.json"
    stdout_file="$test_dir/stdout.json"
    stderr_file="$test_dir/stderr.txt"
    log_file="$test_dir/commands.log"
    cmdline_file="$test_dir/curl-cmdline.log"
    ca_file="$test_dir/proxmox-ca.pem"
    token_id="localirs@pam!readonly"
    token_secret="controller-secret"

    mkdir -p "$bin_dir"
    printf '%s\n' 'ca-bytes' > "$ca_file"
    write_fake_curl "$bin_dir"
    write_success_fixtures "$responses_dir"
    write_input "$input_file" "https://pve.example/api2/json" "$token_id" "$token_secret" "$ca_file"

    PATH="$bin_dir:$PATH" \
        LOCALIRS_TEST_LOG="$log_file" \
        LOCALIRS_TEST_CMDLINE_LOG="$cmdline_file" \
        LOCALIRS_TEST_RESPONSES="$responses_dir" \
        /usr/bin/python3 "$helper" "$input_file" >"$stdout_file" 2>"$stderr_file"

    /usr/bin/python3 - "$stdout_file" <<'PY'
import json
import sys

with open(sys.argv[1], encoding="utf-8") as handle:
    payload = json.load(handle)

backup = payload["backup_by_host"]
storage = payload["storage_by_host"]

if backup["serviceStore"] != {
    "status": "ok",
    "data": {
        "applicable": True,
        "vmid": 202,
        "node": "godmachine",
        "last_success_at": "2026-08-30T18:00:00Z",
        "expected_within_seconds": 93600,
    },
}:
    raise SystemExit(f"serviceStore backup mismatch: {backup['serviceStore']!r}")

if backup["flowController"] != {"status": "unavailable", "reason": "proxmox VMID mapping unavailable"}:
    raise SystemExit(f"flowController mapping mismatch: {backup['flowController']!r}")

if backup["databox"] != {"status": "unavailable", "reason": "proxmox backup schedule unavailable"}:
    raise SystemExit(f"databox schedule mismatch: {backup['databox']!r}")

if backup["mediabox"] != {
    "status": "ok",
    "data": {
        "applicable": True,
        "vmid": 206,
        "node": "proxbox",
        "last_success_at": "",
        "expected_within_seconds": 93600,
    },
}:
    raise SystemExit(f"mediabox no-success mismatch: {backup['mediabox']!r}")

if backup["securityMonitoring"] != {
    "status": "ok",
    "data": {
        "applicable": True,
        "vmid": 207,
        "node": "proxlink",
        "last_success_at": "2026-08-29T00:00:00Z",
        "expected_within_seconds": 93600,
    },
}:
    raise SystemExit(f"securityMonitoring stale mismatch: {backup['securityMonitoring']!r}")

expected_storage = {
    "godmachine": {
        "status": "ok",
        "data": {
            "applicable": True,
            "datastores": [
                {"node": "godmachine", "storage": "store-84", "pct": 84},
                {"node": "godmachine", "storage": "store-85", "pct": 85},
            ],
            "unavailable": [],
        },
    },
    "nexus": {
        "status": "ok",
        "data": {
            "applicable": True,
            "datastores": [
                {"node": "nexus", "storage": "store-91", "pct": 91},
            ],
            "unavailable": [],
        },
    },
    "proxbox": {
        "status": "ok",
        "data": {
            "applicable": True,
            "datastores": [
                {"node": "proxbox", "storage": "local-lvm", "pct": 92},
            ],
            "unavailable": [],
        },
    },
    "proxlink": {
        "status": "ok",
        "data": {
            "applicable": True,
            "datastores": [
                {"node": "proxlink", "storage": "truenas-nfs", "pct": 100},
            ],
            "unavailable": [],
        },
    },
}
if storage != expected_storage:
    raise SystemExit(f"storage mismatch: {storage!r}")

if payload["controller_unavailable"] != [
    {"check": "proxmox_storage", "node": "roguebox", "storage": "mystery-store", "reason": "proxmox storage node missing from inventory"}
]:
    raise SystemExit(f"controller_unavailable mismatch: {payload['controller_unavailable']!r}")
PY

    assert_not_contains "$stdout_file" "$token_id" "proxmox helper leaked the token id to stdout"
    assert_not_contains "$stdout_file" "$token_secret" "proxmox helper leaked the token secret to stdout"
    assert_not_contains "$stdout_file" "secret-response-body" "proxmox helper leaked an API body to stdout"
    assert_not_contains "$stderr_file" "$token_id" "proxmox helper leaked the token id to stderr"
    assert_not_contains "$stderr_file" "$token_secret" "proxmox helper leaked the token secret to stderr"
    assert_not_contains "$stderr_file" "secret-http-stderr" "proxmox helper leaked a raw HTTP error to stderr"
    assert_not_contains "$cmdline_file" "$token_id" "proxmox helper leaked the token id into curl argv"
    assert_not_contains "$cmdline_file" "$token_secret" "proxmox helper leaked the token secret into curl argv"
    assert_not_contains "$log_file" "$token_id" "fake curl log captured the token id"
    assert_not_contains "$log_file" "$token_secret" "fake curl log captured the token secret"
    assert_line_count "$log_file" 8 "proxmox helper command count changed unexpectedly"
    assert_contains "$log_file" "AUTH_HEADER=present" "proxmox helper did not send the Authorization header"
    assert_contains "$log_file" "CONFIG_MODE=600" "proxmox helper did not protect the curl config file with mode 0600"
    assert_contains "$log_file" "CACERT=$ca_file" "proxmox helper did not pass the configured CA file"
    assert_contains "$log_file" "MAX_TIME=30" "proxmox helper did not bound total curl time"
    assert_contains "$log_file" "CONNECT_TIMEOUT=5" "proxmox helper did not bound curl connect time"
    assert_contains "$log_file" "FAIL=present" "proxmox helper did not require curl --fail"
    assert_contains "$log_file" "INSECURE=absent" "proxmox helper attempted to bypass TLS verification"
    assert_contains "$log_file" '/cluster/resources?type=vm' "proxmox helper did not query VM mappings"
    assert_contains "$log_file" '/cluster/backup' "proxmox helper did not query backup jobs"
    assert_contains "$log_file" '/nodes/godmachine/tasks?typefilter=vzdump&since=' "proxmox helper did not query godmachine backup history"
    assert_contains "$log_file" '/nodes/proxlink/tasks/UPID%3Aproxlink%3A0005%3A0006%3A68B0DF00%3Avzdump%3A%3Aroot%40pam%3A/log?start=0' "proxmox helper did not read the multi-guest job log"
    assert_not_contains "$log_file" '/cluster/tasks' "proxmox helper queried /cluster/tasks, which has no history filters on PVE 9"
    assert_not_contains "$log_file" 'REJECTED' "proxmox helper sent a parameter PVE would reject"
    assert_contains "$log_file" '/cluster/resources?type=storage' "proxmox helper did not query storage data"

    config_path="$(sed -n 's/.*CONFIG_PATH=\([^ ]*\).*/\1/p' "$log_file" | head -n 1)"
    [ -n "$config_path" ] || fail "proxmox helper did not invoke curl through a config file"
    assert_file_missing "$config_path" "proxmox helper did not clean up the temporary curl config file"
}

run_invalid_json_test() {
    test_dir="$workdir/invalid-json"
    bin_dir="$test_dir/bin"
    responses_dir="$test_dir/responses"
    input_file="$test_dir/input.json"
    stdout_file="$test_dir/stdout.json"
    stderr_file="$test_dir/stderr.txt"
    log_file="$test_dir/commands.log"
    cmdline_file="$test_dir/curl-cmdline.log"
    ca_file="$test_dir/proxmox-ca.pem"

    mkdir -p "$bin_dir"
    printf '%s\n' 'ca-bytes' > "$ca_file"
    write_fake_curl "$bin_dir"
    write_success_fixtures "$responses_dir"
    write_input "$input_file" "https://pve.example/api2/json" "localirs@pam!readonly" "controller-secret" "$ca_file"

    PATH="$bin_dir:$PATH" \
        LOCALIRS_TEST_LOG="$log_file" \
        LOCALIRS_TEST_CMDLINE_LOG="$cmdline_file" \
        LOCALIRS_TEST_RESPONSES="$responses_dir" \
        LOCALIRS_TEST_MODE="invalid_json" \
        LOCALIRS_TEST_FAIL_TARGET="backup-history" \
        /usr/bin/python3 "$helper" "$input_file" >"$stdout_file" 2>"$stderr_file"

    /usr/bin/python3 - "$stdout_file" <<'PY'
import json
import sys

with open(sys.argv[1], encoding="utf-8") as handle:
    payload = json.load(handle)

for host, result in payload["backup_by_host"].items():
    if result != {"status": "unavailable", "reason": "proxmox backup history unavailable"}:
        raise SystemExit(f"{host} invalid-json result mismatch: {result!r}")

expected_storage = {
    "godmachine": {"status": "ok", "data": {"applicable": True, "datastores": [{"node": "godmachine", "storage": "store-84", "pct": 84}, {"node": "godmachine", "storage": "store-85", "pct": 85}], "unavailable": []}},
    "nexus": {"status": "ok", "data": {"applicable": True, "datastores": [{"node": "nexus", "storage": "store-91", "pct": 91}], "unavailable": []}},
    "proxbox": {"status": "ok", "data": {"applicable": True, "datastores": [{"node": "proxbox", "storage": "local-lvm", "pct": 92}], "unavailable": []}},
    "proxlink": {"status": "ok", "data": {"applicable": True, "datastores": [{"node": "proxlink", "storage": "truenas-nfs", "pct": 100}], "unavailable": []}},
}
if payload["storage_by_host"] != expected_storage:
    raise SystemExit("storage results should survive backup-history JSON failures")
PY

    assert_not_contains "$stdout_file" "controller-secret" "invalid JSON run leaked a secret to stdout"
    assert_not_contains "$stderr_file" "controller-secret" "invalid JSON run leaked a secret to stderr"
}

run_http_failure_test() {
    test_dir="$workdir/http-failure"
    bin_dir="$test_dir/bin"
    responses_dir="$test_dir/responses"
    input_file="$test_dir/input.json"
    stdout_file="$test_dir/stdout.json"
    stderr_file="$test_dir/stderr.txt"
    log_file="$test_dir/commands.log"
    cmdline_file="$test_dir/curl-cmdline.log"
    ca_file="$test_dir/proxmox-ca.pem"

    mkdir -p "$bin_dir"
    printf '%s\n' 'ca-bytes' > "$ca_file"
    write_fake_curl "$bin_dir"
    write_success_fixtures "$responses_dir"
    write_input "$input_file" "https://pve.example/api2/json" "localirs@pam!readonly" "controller-secret" "$ca_file"

    PATH="$bin_dir:$PATH" \
        LOCALIRS_TEST_LOG="$log_file" \
        LOCALIRS_TEST_CMDLINE_LOG="$cmdline_file" \
        LOCALIRS_TEST_RESPONSES="$responses_dir" \
        LOCALIRS_TEST_MODE="http_fail" \
        LOCALIRS_TEST_FAIL_TARGET="storage" \
        /usr/bin/python3 "$helper" "$input_file" >"$stdout_file" 2>"$stderr_file"

    /usr/bin/python3 - "$stdout_file" <<'PY'
import json
import sys

with open(sys.argv[1], encoding="utf-8") as handle:
    payload = json.load(handle)

expected_backup = {
    "serviceStore": {"status": "ok", "data": {"applicable": True, "vmid": 202, "node": "godmachine", "last_success_at": "2026-08-30T18:00:00Z", "expected_within_seconds": 93600}},
    "flowController": {"status": "unavailable", "reason": "proxmox VMID mapping unavailable"},
    "databox": {"status": "unavailable", "reason": "proxmox backup schedule unavailable"},
    "mediabox": {"status": "ok", "data": {"applicable": True, "vmid": 206, "node": "proxbox", "last_success_at": "", "expected_within_seconds": 93600}},
    "securityMonitoring": {"status": "ok", "data": {"applicable": True, "vmid": 207, "node": "proxlink", "last_success_at": "2026-08-29T00:00:00Z", "expected_within_seconds": 93600}},
}
if payload["backup_by_host"] != expected_backup:
    raise SystemExit("backup results should survive storage HTTP failures")

for host, result in payload["storage_by_host"].items():
    if result != {"status": "unavailable", "reason": "proxmox storage data unavailable"}:
        raise SystemExit(f"{host} storage HTTP failure mismatch: {result!r}")
PY

    assert_not_contains "$stdout_file" "secret-response-body" "HTTP failure run leaked the response body to stdout"
    assert_not_contains "$stderr_file" "secret-http-stderr" "HTTP failure run leaked curl stderr"
    assert_not_contains "$stdout_file" "controller-secret" "HTTP failure run leaked the token secret to stdout"
    assert_not_contains "$stderr_file" "controller-secret" "HTTP failure run leaked the token secret to stderr"
}

write_schedule_fixtures() {
    responses_dir="$1"
    mkdir -p "$responses_dir"

    cat <<'EOF' > "$responses_dir/vm-map.json"
{"data":[
  {"vmid":202,"node":"godmachine","type":"qemu"},
  {"vmid":205,"node":"nexus","type":"qemu"},
  {"vmid":206,"node":"proxbox","type":"qemu"},
  {"vmid":207,"node":"proxlink","type":"qemu"}
]}
EOF

    cat <<'EOF' > "$responses_dir/backup-jobs.json"
{"data":[
  {"id":"weekday-all","schedule":"mon..fri 22","all":1,"exclude":"205,206,207"},
  {"id":"repeat-databox","schedule":"8/15","vmid":"205"},
  {"id":"repeat-mediabox","schedule":"8:00/60","vmid":"206"},
  {"id":"disabled-int","schedule":"daily","vmid":"205","enabled":0},
  {"id":"disabled-bool","schedule":"daily","vmid":"207","enabled":false},
  {"id":"disabled-string","schedule":"daily","vmid":"207","enabled":"0"}
]}
EOF

    cat <<'EOF' > "$responses_dir/backup-history.json"
{"data":[
  {"id":"qemu/202","endtime":1788112800,"status":"OK","type":"vzdump"},
  {"id":"qemu/205","endtime":1788116400,"status":"OK","type":"vzdump"},
  {"id":"qemu/206","endtime":1788120000,"status":"OK","type":"vzdump"}
]}
EOF

    cat <<'EOF' > "$responses_dir/storage.json"
{"data":[
  {"node":"godmachine","storage":"store-84","disk":84,"maxdisk":100},
  {"node":"nexus","storage":"store-91","disk":91,"maxdisk":100},
  {"node":"proxbox","storage":"local-lvm","disk":92,"maxdisk":100},
  {"node":"proxlink","storage":"truenas-nfs","disk":100,"maxdisk":100}
]}
EOF
}

run_schedule_and_disabled_test() {
    test_dir="$workdir/schedule-disabled"
    bin_dir="$test_dir/bin"
    responses_dir="$test_dir/responses"
    input_file="$test_dir/input.json"
    stdout_file="$test_dir/stdout.json"
    stderr_file="$test_dir/stderr.txt"
    log_file="$test_dir/commands.log"
    cmdline_file="$test_dir/curl-cmdline.log"
    ca_file="$test_dir/proxmox-ca.pem"

    mkdir -p "$bin_dir"
    printf '%s\n' 'ca-bytes' > "$ca_file"
    write_fake_curl "$bin_dir"
    write_schedule_fixtures "$responses_dir"
    write_input "$input_file" "https://pve.example/api2/json" "localirs@pam!readonly" "controller-secret" "$ca_file"

    PATH="$bin_dir:$PATH" \
        LOCALIRS_TEST_LOG="$log_file" \
        LOCALIRS_TEST_CMDLINE_LOG="$cmdline_file" \
        LOCALIRS_TEST_RESPONSES="$responses_dir" \
        /usr/bin/python3 "$helper" "$input_file" >"$stdout_file" 2>"$stderr_file"

    /usr/bin/python3 - "$stdout_file" <<'PY'
import json
import sys

with open(sys.argv[1], encoding="utf-8") as handle:
    payload = json.load(handle)

backup = payload["backup_by_host"]

if backup["serviceStore"]["data"]["expected_within_seconds"] != 266400:
    raise SystemExit(f"serviceStore weekday window mismatch: {backup['serviceStore']!r}")

if backup["databox"] != {
    "status": "ok",
    "data": {
        "applicable": True,
        "vmid": 205,
        "node": "nexus",
        "last_success_at": "2026-08-30T19:00:00Z",
        "expected_within_seconds": 8100,
    },
}:
    raise SystemExit(f"databox minute-repeat schedule mismatch: {backup['databox']!r}")

if backup["mediabox"] != {
    "status": "ok",
    "data": {
        "applicable": True,
        "vmid": 206,
        "node": "proxbox",
        "last_success_at": "2026-08-30T20:00:00Z",
        "expected_within_seconds": 93600,
    },
}:
    raise SystemExit(f"mediabox hourly-repeat schedule mismatch: {backup['mediabox']!r}")

if backup["securityMonitoring"] != {"status": "unavailable", "reason": "proxmox backup schedule unavailable"}:
    raise SystemExit(f"disabled securityMonitoring job should stay unavailable: {backup['securityMonitoring']!r}")
PY

    assert_not_contains "$stdout_file" "controller-secret" "schedule test leaked the token secret to stdout"
    assert_not_contains "$stderr_file" "controller-secret" "schedule test leaked the token secret to stderr"
}

run_config_write_cleanup_test() {
    test_dir="$workdir/config-write-cleanup"
    config_dir="$test_dir/config"

    mkdir -p "$config_dir"

    /usr/bin/python3 - "$helper" "$config_dir" <<'PY'
import importlib.util
import sys
import tempfile
from pathlib import Path

helper_path = Path(sys.argv[1])
config_dir = Path(sys.argv[2])

spec = importlib.util.spec_from_file_location("localirs_proxmox_slow", helper_path)
module = importlib.util.module_from_spec(spec)
assert spec.loader is not None
spec.loader.exec_module(module)

real_named_temporary_file = tempfile.NamedTemporaryFile
created_paths = []


class FailingConfigFile:
    def __init__(self, wrapped):
        self._wrapped = wrapped
        self.name = wrapped.name
        self._write_count = 0

    def __enter__(self):
        self._wrapped.__enter__()
        return self

    def __exit__(self, exc_type, exc, tb):
        return self._wrapped.__exit__(exc_type, exc, tb)

    def fileno(self):
        return self._wrapped.fileno()

    def write(self, data):
        self._write_count += 1
        if self._write_count == 7:
            raise OSError("simulated curl config write failure")
        return self._wrapped.write(data)


def failing_named_temporary_file(*args, **kwargs):
    wrapped = real_named_temporary_file(*args, dir=config_dir, **kwargs)
    created_paths.append(Path(wrapped.name))
    return FailingConfigFile(wrapped)


def unexpected_subprocess_run(*args, **kwargs):
    raise AssertionError("curl should not run when config creation fails")


module.tempfile.NamedTemporaryFile = failing_named_temporary_file
module.subprocess.run = unexpected_subprocess_run

try:
    module.fetch_endpoint(
        api_url="https://pve.example/api2/json",
        token_id="localirs@pam!readonly",
        token_secret="controller-secret",
        ca_file="/tmp/proxmox-ca.pem",
        timeout_seconds=30,
        connect_timeout_seconds=5,
        path="/cluster/resources",
        query={"type": "vm"},
        unavailable_reason=module.VMID_MAPPING_UNAVAILABLE,
    )
except module.EndpointUnavailable:
    pass
else:
    raise SystemExit("expected EndpointUnavailable from simulated config write failure")

if len(created_paths) != 1:
    raise SystemExit(f"expected one temporary curl config, saw {len(created_paths)}")

leftovers = [str(path) for path in created_paths if path.exists()]
if leftovers:
    raise SystemExit(f"temporary curl config leaked after write failure: {leftovers}")
PY
}

run_config_fchmod_cleanup_test() {
    test_dir="$workdir/config-fchmod-cleanup"
    config_dir="$test_dir/config"

    mkdir -p "$config_dir"

    /usr/bin/python3 - "$helper" "$config_dir" <<'PY'
import importlib.util
import sys
import tempfile
from pathlib import Path

helper_path = Path(sys.argv[1])
config_dir = Path(sys.argv[2])

spec = importlib.util.spec_from_file_location("localirs_proxmox_slow", helper_path)
module = importlib.util.module_from_spec(spec)
assert spec.loader is not None
spec.loader.exec_module(module)

real_named_temporary_file = tempfile.NamedTemporaryFile
real_fchmod = module.os.fchmod
created_paths = []
curl_calls = [0]


def recording_named_temporary_file(*args, **kwargs):
    wrapped = real_named_temporary_file(*args, dir=config_dir, **kwargs)
    created_paths.append(Path(wrapped.name))
    return wrapped


def failing_fchmod(fd, mode):
    raise OSError("simulated curl config chmod failure")


def unexpected_subprocess_run(*args, **kwargs):
    curl_calls[0] += 1
    raise AssertionError("curl should not run when config chmod fails")


module.tempfile.NamedTemporaryFile = recording_named_temporary_file
module.os.fchmod = failing_fchmod
module.subprocess.run = unexpected_subprocess_run

try:
    module.fetch_endpoint(
        api_url="https://pve.example/api2/json",
        token_id="localirs@pam!readonly",
        token_secret="controller-secret",
        ca_file="/tmp/proxmox-ca.pem",
        timeout_seconds=30,
        connect_timeout_seconds=5,
        path="/cluster/resources",
        query={"type": "vm"},
        unavailable_reason=module.VMID_MAPPING_UNAVAILABLE,
    )
except module.EndpointUnavailable:
    pass
else:
    raise SystemExit("expected EndpointUnavailable from simulated config chmod failure")
finally:
    module.os.fchmod = real_fchmod

if curl_calls[0] != 0:
    raise SystemExit(f"curl unexpectedly ran {curl_calls[0]} times during chmod failure")

if len(created_paths) != 1:
    raise SystemExit(f"expected one temporary curl config, saw {len(created_paths)}")

leftovers = [str(path) for path in created_paths if path.exists()]
if leftovers:
    raise SystemExit(f"temporary curl config leaked after chmod failure: {leftovers}")
PY
}

write_paginated_history_fixtures() {
    responses_dir="$1"
    mkdir -p "$responses_dir"

    cat <<'EOF' > "$responses_dir/vm-map.json"
{"data":[
  {"vmid":202,"node":"godmachine","type":"qemu"},
  {"vmid":205,"node":"nexus","type":"qemu"},
  {"vmid":206,"node":"proxbox","type":"qemu"},
  {"vmid":207,"node":"proxlink","type":"qemu"}
]}
EOF

    cat <<'EOF' > "$responses_dir/backup-jobs.json"
{"data":[
  {"id":"daily-all","schedule":"daily","all":1,"exclude":["207"]},
  {"id":"security-repeat","schedule":"8:00/15","vmid":"207"}
]}
EOF

    {
        printf '%s\n' '{"data":['
        index=1
        while [ "$index" -le 500 ]; do
            endtime=$((1787000000 + index))
            if [ "$index" -lt 500 ]; then
                printf '  {"id":"qemu/%s","endtime":%s,"status":"OK","type":"vzdump"},\n' "$((300 + index))" "$endtime"
            else
                printf '  {"id":"qemu/%s","endtime":%s,"status":"OK","type":"vzdump"}\n' "$((300 + index))" "$endtime"
            fi
            index=$((index + 1))
        done
        printf '%s\n' ']}'
    } > "$responses_dir/backup-history-0.json"

    cat <<'EOF' > "$responses_dir/backup-history-500.json"
{"data":[
  {"id":"qemu/202","endtime":1788112800,"status":"OK","type":"vzdump"},
  {"id":"qemu/205","endtime":1788116400,"status":"OK","type":"vzdump"},
  {"id":"qemu/206","endtime":1788120000,"status":"OK","type":"vzdump"},
  {"id":"qemu/207","endtime":1788123600,"status":"OK","type":"vzdump"}
]}
EOF

    cat <<'EOF' > "$responses_dir/storage.json"
{"data":[
  {"node":"godmachine","storage":"store-84","disk":84,"maxdisk":100},
  {"node":"nexus","storage":"store-91","disk":91,"maxdisk":100},
  {"node":"proxbox","storage":"local-lvm","disk":92,"maxdisk":100},
  {"node":"proxlink","storage":"truenas-nfs","disk":100,"maxdisk":100}
]}
EOF
}

run_paginated_history_test() {
    test_dir="$workdir/paginated-history"
    bin_dir="$test_dir/bin"
    responses_dir="$test_dir/responses"
    input_file="$test_dir/input.json"
    stdout_file="$test_dir/stdout.json"
    stderr_file="$test_dir/stderr.txt"
    log_file="$test_dir/commands.log"
    cmdline_file="$test_dir/curl-cmdline.log"
    ca_file="$test_dir/proxmox-ca.pem"

    mkdir -p "$bin_dir"
    printf '%s\n' 'ca-bytes' > "$ca_file"
    write_fake_curl "$bin_dir"
    write_paginated_history_fixtures "$responses_dir"
    write_input "$input_file" "https://pve.example/api2/json" "localirs@pam!readonly" "controller-secret" "$ca_file"

    PATH="$bin_dir:$PATH" \
        LOCALIRS_TEST_LOG="$log_file" \
        LOCALIRS_TEST_CMDLINE_LOG="$cmdline_file" \
        LOCALIRS_TEST_RESPONSES="$responses_dir" \
        /usr/bin/python3 "$helper" "$input_file" >"$stdout_file" 2>"$stderr_file"

    /usr/bin/python3 - "$stdout_file" <<'PY'
import json
import sys

with open(sys.argv[1], encoding="utf-8") as handle:
    payload = json.load(handle)

backup = payload["backup_by_host"]
expected_times = {
    "serviceStore": "2026-08-30T18:00:00Z",
    "databox": "2026-08-30T19:00:00Z",
    "mediabox": "2026-08-30T20:00:00Z",
    "securityMonitoring": "2026-08-30T21:00:00Z",
}

for host, expected in expected_times.items():
    actual = backup[host]["data"]["last_success_at"]
    if actual != expected:
        raise SystemExit(f"{host} paginated backup history mismatch: {actual!r}")
PY

    assert_contains "$log_file" 'start=500' "proxmox helper did not request the second backup-history page"
    assert_not_contains "$stdout_file" "controller-secret" "pagination test leaked the token secret to stdout"
    assert_not_contains "$stderr_file" "controller-secret" "pagination test leaked the token secret to stderr"
}

run_fake_api_rejects_unknown_params_test() {
    test_dir="$workdir/fake-api-schema"
    bin_dir="$test_dir/bin"
    responses_dir="$test_dir/responses"
    log_file="$test_dir/commands.log"
    config="$test_dir/curl.conf"

    mkdir -p "$bin_dir"
    write_fake_curl "$bin_dir"
    write_success_fixtures "$responses_dir"

    for request in \
        '/cluster/tasks?typefilter=vzdump&statusfilter=OK&start=0&limit=500' \
        '/nodes/nexus/tasks?typefilter=vzdump&bogus=1' \
        '/cluster/resources?type=vm&node=nexus'; do
        printf 'fail\nurl = "https://pve.example/api2/json%s"\n' "$request" > "$config"
        status=0
        LOCALIRS_TEST_LOG="$log_file" LOCALIRS_TEST_RESPONSES="$responses_dir" \
            "$bin_dir/curl" --config "$config" >/dev/null 2>&1 || status=$?
        [ "$status" -eq 22 ] || fail "fake PVE API accepted an undefined parameter: $request (exit $status)"
    done

    printf 'fail\nurl = "https://pve.example/api2/json/nodes/nexus/tasks?typefilter=vzdump&since=1&start=0&limit=500"\n' > "$config"
    LOCALIRS_TEST_LOG="$log_file" LOCALIRS_TEST_RESPONSES="$responses_dir" \
        "$bin_dir/curl" --config "$config" >/dev/null 2>&1 || fail "fake PVE API rejected valid /nodes/{node}/tasks parameters"
}

run_guest_on_non_inventory_node_test() {
    # The PVE nodes are reached only through the API and need not be
    # inventory hosts (the production inventory has no nodes group). A
    # guest's backup history must still come from the node that runs it.
    test_dir="$workdir/non-inventory-node"
    bin_dir="$test_dir/bin"
    responses_dir="$test_dir/responses"
    input_file="$test_dir/input.json"
    stdout_file="$test_dir/stdout.json"
    log_file="$test_dir/commands.log"
    ca_file="$test_dir/proxmox-ca.pem"

    mkdir -p "$bin_dir"
    printf '%s\n' 'ca-bytes' > "$ca_file"
    write_fake_curl "$bin_dir"
    write_success_fixtures "$responses_dir"
    cat <<EOF > "$input_file"
{"api_url":"https://pve.example/api2/json","token_id":"localirs@pam!readonly","token_secret":"controller-secret","ca_file":"$ca_file","timeout_seconds":30,"connect_timeout_seconds":5,"guest_vmid_by_host":{"serviceStore":202,"securityMonitoring":207},"node_hosts":[]}
EOF

    PATH="$bin_dir:$PATH" \
        LOCALIRS_TEST_LOG="$log_file" \
        LOCALIRS_TEST_RESPONSES="$responses_dir" \
        /usr/bin/python3 "$helper" "$input_file" >"$stdout_file"

    /usr/bin/python3 - "$stdout_file" <<'PY'
import json
import sys

with open(sys.argv[1], encoding="utf-8") as handle:
    backup = json.load(handle)["backup_by_host"]

expected = {
    "serviceStore": ("godmachine", "2026-08-30T18:00:00Z"),
    "securityMonitoring": ("proxlink", "2026-08-29T00:00:00Z"),
}
for host, (node, last_success_at) in expected.items():
    result = backup[host]
    if result.get("status") != "ok" or result["data"]["node"] != node or result["data"]["last_success_at"] != last_success_at:
        raise SystemExit(f"{host} on a non-inventory node mismatch: {result!r}")
    # No backup_grace_seconds in the input: a daily job gets the 26h default.
    if result["data"]["expected_within_seconds"] != 86400 + 26 * 3600:
        raise SystemExit(f"{host} default backup grace mismatch: {result!r}")
PY

    # A configured grace that is not a positive integer fails the helper
    # (every guest then reports 'proxmox controller processing failed').
    sed 's/"connect_timeout_seconds":5,/"connect_timeout_seconds":5,"backup_grace_seconds":0,/' "$input_file" > "$test_dir/bad-grace.json"
    assert_contains "$test_dir/bad-grace.json" '"backup_grace_seconds":0' "bad-grace input was not written"
    if PATH="$bin_dir:$PATH" \
        LOCALIRS_TEST_LOG="$log_file" \
        LOCALIRS_TEST_RESPONSES="$responses_dir" \
        /usr/bin/python3 "$helper" "$test_dir/bad-grace.json" >"$test_dir/bad-grace.out" 2>/dev/null; then
        fail "a zero backup_grace_seconds should fail the helper"
    fi
}

run_weekly_job_default_grace_test() {
    # homelab-oiz: the weekly all-guest job on godmachine runs ~18h, so when
    # a guest is backed up near the end of it, a later or slower run the next
    # week moves its backup by hours. The 26h default grace absorbs that; the
    # old 2h did not.
    test_dir="$workdir/weekly-default-grace"
    bin_dir="$test_dir/bin"
    responses_dir="$test_dir/responses"
    input_file="$test_dir/input.json"
    stdout_file="$test_dir/stdout.json"
    log_file="$test_dir/commands.log"
    ca_file="$test_dir/proxmox-ca.pem"

    mkdir -p "$bin_dir"
    printf '%s\n' 'ca-bytes' > "$ca_file"
    write_fake_curl "$bin_dir"
    write_success_fixtures "$responses_dir"
    cat <<'EOF' > "$responses_dir/backup-jobs.json"
{"data":[
  {"id":"weekly-all","schedule":"sat 04:30","all":1}
]}
EOF
    cat <<EOF > "$input_file"
{"api_url":"https://pve.example/api2/json","token_id":"localirs@pam!readonly","token_secret":"controller-secret","ca_file":"$ca_file","timeout_seconds":30,"connect_timeout_seconds":5,"guest_vmid_by_host":{"serviceStore":202},"node_hosts":[]}
EOF

    PATH="$bin_dir:$PATH" \
        LOCALIRS_TEST_LOG="$log_file" \
        LOCALIRS_TEST_RESPONSES="$responses_dir" \
        /usr/bin/python3 "$helper" "$input_file" >"$stdout_file"

    /usr/bin/python3 - "$stdout_file" <<'PY'
import json
import sys

with open(sys.argv[1], encoding="utf-8") as handle:
    result = json.load(handle)["backup_by_host"]["serviceStore"]
if result.get("status") != "ok" or result["data"]["expected_within_seconds"] != 7 * 86400 + 26 * 3600:
    raise SystemExit(f"weekly job default grace mismatch: {result!r}")
PY
}

run_fake_api_rejects_unknown_params_test
run_guest_on_non_inventory_node_test
run_weekly_job_default_grace_test
run_success_test
run_invalid_json_test
run_http_failure_test
run_schedule_and_disabled_test
run_config_write_cleanup_test
run_config_fchmod_cleanup_test
run_paginated_history_test
/usr/bin/python3 - "$helper" <<'PY'
from pathlib import Path
import sys

source_path = Path(sys.argv[1])
compile(source_path.read_text(encoding="utf-8"), str(source_path), "exec")
PY
sh -n "$0"
