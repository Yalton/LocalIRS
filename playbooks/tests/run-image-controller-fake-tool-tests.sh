#!/bin/sh
set -eu

repo_root="$(CDPATH= cd -- "$(dirname -- "$0")/../.." && pwd)"
stale_helper="$repo_root/playbooks/roles/image_stale/files/localirs-image-stale.py"
cve_helper="$repo_root/playbooks/roles/image_cve/files/localirs-image-cve.py"

workdir="$(mktemp -d)"
trap 'rm -rf "$workdir"' EXIT

fail() {
    echo "$1" >&2
    exit 1
}

assert_process_gone() {
    pid_file="$1"
    message="$2"

    if [ ! -s "$pid_file" ]; then
        fail "$message: missing pid file"
    fi

    pid="$(cat "$pid_file")"
    if kill -0 "$pid" 2>/dev/null; then
        fail "$message"
    fi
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

write_fake_timeout() {
    bin_dir="$1"

    cat <<'EOF' > "$bin_dir/timeout"
#!/bin/sh
set -eu

log_file="${LOCALIRS_TEST_LOG:?}"
duration="${1:?}"
shift
tool_name="$(basename -- "${1:?}")"
target=""
for arg in "$@"; do
    target="$arg"
done

printf 'timeout %s %s %s\n' "$duration" "$tool_name" "$target" >>"$log_file"

case "$target" in
    *termhang* )
        exit 9
        ;;
    *timeout* )
        printf '%s\n' 'controller-secret-on-stdout'
        printf '%s\n' 'controller-secret-on-stderr' >&2
        exit 124
        ;;
    * )
        exec "$@"
        ;;
esac
EOF
    chmod +x "$bin_dir/timeout"
}

write_fake_skopeo() {
    bin_dir="$1"

    cat <<'EOF' > "$bin_dir/skopeo"
#!/bin/sh
set -eu

log_file="${LOCALIRS_TEST_LOG:?}"
printf 'skopeo SSL_CERT_FILE=%s %s\n' "${SSL_CERT_FILE-}" "$*" >>"$log_file"

target=""
for arg in "$@"; do
    target="$arg"
done

case "$target" in
    docker://ghcr.io/example/app:latest)
        printf '%s\n' '{"Digest":"sha256:222"}'
        ;;
    docker://ghcr.io/example/array:latest)
        printf '%s\n' '[]'
        ;;
    docker://ghcr.io/example/bad:latest)
        printf '%s\n' 'controller-secret-on-stderr' >&2
        exit 9
        ;;
    docker://ghcr.io/example/timeout:latest|docker://ghcr.io/example/termhang:latest)
        child_pid_file="${LOCALIRS_TEST_CHILD_PID_FILE:?}"
        (
            trap '' TERM INT HUP
            while :; do
                sleep 10
            done
        ) &
        child_pid="$!"
        printf '%s\n' "$child_pid" >"$child_pid_file"
        trap '' TERM INT HUP
        wait "$child_pid"
        ;;
    *)
        printf '%s\n' "unexpected skopeo target: $target" >&2
        exit 2
        ;;
esac
EOF
    chmod +x "$bin_dir/skopeo"
}

write_fake_trivy() {
    bin_dir="$1"

    cat <<'EOF' > "$bin_dir/trivy"
#!/bin/sh
set -eu

log_file="${LOCALIRS_TEST_LOG:?}"
config_state="missing"
if [ -n "${DOCKER_CONFIG-}" ] && [ -f "${DOCKER_CONFIG}/config.json" ]; then
    config_state="present"
fi
printf 'trivy SSL_CERT_FILE=%s DOCKER_CONFIG=%s AUTH_CONFIG=%s %s\n' "${SSL_CERT_FILE-}" "${DOCKER_CONFIG-}" "$config_state" "$*" >>"$log_file"

target=""
for arg in "$@"; do
    target="$arg"
done

case "$target" in
    ghcr.io/example/app@sha256:111)
        printf '%s\n' '{"Results":[{"Vulnerabilities":[{"VulnerabilityID":"CVE-2099-0001","PkgName":"openssl","Severity":"CRITICAL","FixedVersion":"3.0.99"},{"VulnerabilityID":"CVE-2099-0002","PkgName":"glibc","Severity":"MEDIUM","FixedVersion":"2.99"}]},{"Vulnerabilities":[{"VulnerabilityID":"CVE-2099-0001","PkgName":"openssl","Severity":"CRITICAL","FixedVersion":"3.0.99"}]}]}'
        ;;
    ghcr.io/example/huge@sha256:huge)
        /usr/bin/python3 - <<'PY'
import json

entries = [
    {
        "VulnerabilityID": f"CVE-2099-{idx:04d}",
        "PkgName": f"pkg-{idx}",
        "Severity": "LOW",
        "FixedVersion": "1.0.0",
    }
    for idx in range(2001)
]
print(json.dumps({"Results": [{"Vulnerabilities": entries}]}))
PY
        ;;
    ghcr.io/example/array@sha256:array)
        printf '%s\n' '[]'
        ;;
    ghcr.io/example/error@sha256:error)
        printf '%s\n' 'controller-secret-on-stderr' >&2
        exit 12
        ;;
    ghcr.io/example/timeout@sha256:timeout|ghcr.io/example/termhang@sha256:termhang)
        child_pid_file="${LOCALIRS_TEST_CHILD_PID_FILE:?}"
        (
            trap '' TERM INT HUP
            while :; do
                sleep 10
            done
        ) &
        child_pid="$!"
        printf '%s\n' "$child_pid" >"$child_pid_file"
        trap '' TERM INT HUP
        wait "$child_pid"
        ;;
    *)
        printf '%s\n' "unexpected trivy target: $target" >&2
        exit 2
        ;;
esac
EOF
    chmod +x "$bin_dir/trivy"
}

write_stale_input() {
    input_file="$1"
    auth_file="$2"
    ca_file="$3"
    timeout_seconds="$4"

    cat <<EOF > "$input_file"
{"auth_file":"$auth_file","ca_file":"$ca_file","timeout_seconds":$timeout_seconds,"hosts":{"alpha":{"status":"ok","data":{"applicable":true,"images":[{"reference":"ghcr.io/example/app:latest","local_digest":"sha256:111","os":"linux","architecture":"amd64"},{"reference":"ghcr.io/example/array:latest","local_digest":"sha256:222","os":"linux","architecture":"amd64"},{"reference":"ghcr.io/example/timeout:latest","local_digest":"sha256:333","os":"linux","architecture":"amd64"},{"reference":"ghcr.io/example/termhang:latest","local_digest":"sha256:555","os":"linux","architecture":"amd64"},{"reference":"ghcr.io/example/bad:latest","local_digest":"sha256:444","os":"linux","architecture":"amd64"}]}},"beta":{"status":"ok","data":{"applicable":true,"images":[{"reference":"ghcr.io/example/app:latest","local_digest":"sha256:111","os":"linux","architecture":"amd64"}]}},"gamma":{"status":"ok","data":{"applicable":false,"images":[]}},"delta":{"status":"unavailable","reason":"docker daemon probe failed"}}}
EOF
}

write_cve_input() {
    input_file="$1"
    auth_file="$2"
    ca_file="$3"
    timeout_seconds="$4"

    cat <<EOF > "$input_file"
{"auth_file":"$auth_file","ca_file":"$ca_file","timeout_seconds":$timeout_seconds,"hosts":{"alpha":{"status":"ok","data":{"applicable":true,"images":[{"reference":"ghcr.io/example/app:latest","local_digest":"sha256:111"},{"reference":"ghcr.io/example/huge:latest","local_digest":"sha256:huge"},{"reference":"ghcr.io/example/error:latest","local_digest":"sha256:error"},{"reference":"ghcr.io/example/array:latest","local_digest":"sha256:array"},{"reference":"ghcr.io/example/timeout:latest","local_digest":"sha256:timeout"},{"reference":"ghcr.io/example/termhang:latest","local_digest":"sha256:termhang"}]}},"beta":{"status":"ok","data":{"applicable":true,"images":[{"reference":"mirror.local/example/app:stable","local_digest":"sha256:111"}]}},"gamma":{"status":"ok","data":{"applicable":false,"images":[]}},"delta":{"status":"unavailable","reason":"docker daemon probe failed"}}}
EOF
}

run_stale_test() {
    test_dir="$workdir/stale"
    bin_dir="$test_dir/bin"
    input_file="$test_dir/input.json"
    stdout_file="$test_dir/stdout.json"
    stderr_file="$test_dir/stderr.txt"
    log_file="$test_dir/commands.log"
    child_pid_file="$test_dir/child.pid"
    auth_file="$test_dir/auth.json"
    ca_file="$test_dir/registry-ca.pem"
    timeout_seconds=1

    mkdir -p "$bin_dir"
    printf '%s\n' 'controller-auth-secret' > "$auth_file"
    printf '%s\n' 'controller-ca-secret' > "$ca_file"
    write_fake_timeout "$bin_dir"
    write_fake_skopeo "$bin_dir"
    write_stale_input "$input_file" "$auth_file" "$ca_file" "$timeout_seconds"

    PATH="$bin_dir:$PATH" \
        LOCALIRS_TEST_LOG="$log_file" \
        LOCALIRS_TEST_CHILD_PID_FILE="$child_pid_file" \
        /usr/bin/python3 "$stale_helper" "$input_file" >"$stdout_file" 2>"$stderr_file"

    /usr/bin/python3 - "$stdout_file" <<'PY'
import json
import sys

with open(sys.argv[1], encoding="utf-8") as handle:
    payload = json.load(handle)

alpha = payload["alpha"]
if alpha["status"] != "ok":
    raise SystemExit("alpha image_stale status mismatch")
if len(alpha["data"]["images"]) != 1:
    raise SystemExit("alpha did not preserve the successful image")
if alpha["data"]["images"][0] != {
    "reference": "ghcr.io/example/app:latest",
    "local_digest": "sha256:111",
    "remote_digest": "sha256:222",
    "stale": True,
}:
    raise SystemExit("alpha successful image mismatch")

expected_unavailable = [
    {"reference": "ghcr.io/example/array:latest", "reason": "skopeo inspect returned malformed JSON"},
    {"reference": "ghcr.io/example/bad:latest", "reason": "skopeo inspect failed"},
    {"reference": "ghcr.io/example/termhang:latest", "reason": "skopeo inspect timed out"},
    {"reference": "ghcr.io/example/timeout:latest", "reason": "skopeo inspect timed out"},
]
if alpha["data"]["unavailable"] != expected_unavailable:
    raise SystemExit(f"alpha unavailable mismatch: {alpha['data']['unavailable']!r}")

beta = payload["beta"]
if beta["data"]["images"] != [{
    "reference": "ghcr.io/example/app:latest",
    "local_digest": "sha256:111",
    "remote_digest": "sha256:222",
    "stale": True,
}]:
    raise SystemExit("beta did not reuse the shared remote digest result")

gamma = payload["gamma"]
if gamma != {"status": "ok", "data": {"applicable": False, "images": [], "unavailable": []}}:
    raise SystemExit("gamma not-applicable result mismatch")

delta = payload["delta"]
if delta != {"status": "unavailable", "reason": "image inventory unavailable"}:
    raise SystemExit("delta inventory-unavailable passthrough mismatch")
PY

    assert_not_contains "$stdout_file" "controller-secret" "image_stale leaked controller secrets to stdout"
    assert_not_contains "$stderr_file" "controller-secret" "image_stale leaked controller secrets to stderr"
    assert_contains "$log_file" "SSL_CERT_FILE=$ca_file" "image_stale did not pass the configured CA file"
    assert_contains "$log_file" '--tls-verify=true --authfile' "image_stale did not invoke skopeo inspect"
    assert_contains "$log_file" 'docker://ghcr.io/example/timeout:latest' "image_stale did not apply the timeout to the timed-out image"
    assert_contains "$log_file" 'docker://ghcr.io/example/termhang:latest' "image_stale did not reach the SIGTERM-resistant image"
    assert_contains "$log_file" 'docker://ghcr.io/example/bad:latest' "image_stale did not continue after a failing image"
    assert_contains "$log_file" '--authfile' "image_stale did not pass the configured auth file to skopeo"
    assert_contains "$log_file" '--override-os linux --override-arch amd64' "image_stale did not pass platform overrides to skopeo"
    assert_line_count "$log_file" 5 "image_stale command count changed unexpectedly"
    assert_process_gone "$child_pid_file" "image_stale left the SIGTERM-resistant child running"
    if [ "$(grep -c 'docker://ghcr.io/example/app:latest$' "$log_file")" -ne 1 ]; then
        fail "image_stale inspected the shared tag more than once"
    fi
}

run_cve_test() {
    test_dir="$workdir/cve"
    bin_dir="$test_dir/bin"
    input_file="$test_dir/input.json"
    stdout_file="$test_dir/stdout.json"
    stderr_file="$test_dir/stderr.txt"
    log_file="$test_dir/commands.log"
    child_pid_file="$test_dir/child.pid"
    auth_file="$test_dir/auth.json"
    ca_file="$test_dir/registry-ca.pem"
    timeout_seconds=1

    mkdir -p "$bin_dir"
    printf '%s\n' 'controller-auth-secret' > "$auth_file"
    printf '%s\n' 'controller-ca-secret' > "$ca_file"
    write_fake_timeout "$bin_dir"
    write_fake_trivy "$bin_dir"
    write_cve_input "$input_file" "$auth_file" "$ca_file" "$timeout_seconds"

    PATH="$bin_dir:$PATH" \
        LOCALIRS_TEST_LOG="$log_file" \
        LOCALIRS_TEST_CHILD_PID_FILE="$child_pid_file" \
        /usr/bin/python3 "$cve_helper" "$input_file" >"$stdout_file" 2>"$stderr_file"

    /usr/bin/python3 - "$stdout_file" <<'PY'
import json
import sys

with open(sys.argv[1], encoding="utf-8") as handle:
    payload = json.load(handle)

alpha = payload["alpha"]
if alpha["status"] != "ok":
    raise SystemExit("alpha image_cve status mismatch")
if alpha["data"]["images"] != [{
    "reference": "ghcr.io/example/app:latest",
    "digest": "sha256:111",
    "vulnerabilities": [
        {"id": "CVE-2099-0001", "package": "openssl", "severity": "critical", "fixed_version": "3.0.99"},
        {"id": "CVE-2099-0002", "package": "glibc", "severity": "medium", "fixed_version": "2.99"},
    ],
}]:
    raise SystemExit("alpha successful scan mismatch")

expected_unavailable = [
    {"reference": "ghcr.io/example/array:latest", "digest": "sha256:array", "reason": "trivy image scan returned malformed JSON"},
    {"reference": "ghcr.io/example/error:latest", "digest": "sha256:error", "reason": "trivy image scan failed"},
    {"reference": "ghcr.io/example/huge:latest", "digest": "sha256:huge", "reason": "trivy image payload exceeded 2000 vulnerabilities"},
    {"reference": "ghcr.io/example/termhang:latest", "digest": "sha256:termhang", "reason": "trivy image scan timed out"},
    {"reference": "ghcr.io/example/timeout:latest", "digest": "sha256:timeout", "reason": "trivy image scan timed out"},
]
if alpha["data"]["unavailable"] != expected_unavailable:
    raise SystemExit(f"alpha unavailable mismatch: {alpha['data']['unavailable']!r}")

beta = payload["beta"]
if beta["data"]["images"] != [{
    "reference": "mirror.local/example/app:stable",
    "digest": "sha256:111",
    "vulnerabilities": [
        {"id": "CVE-2099-0001", "package": "openssl", "severity": "critical", "fixed_version": "3.0.99"},
        {"id": "CVE-2099-0002", "package": "glibc", "severity": "medium", "fixed_version": "2.99"},
    ],
}]:
    raise SystemExit("beta did not reuse the shared digest scan result")

gamma = payload["gamma"]
if gamma != {"status": "ok", "data": {"applicable": False, "images": [], "unavailable": []}}:
    raise SystemExit("gamma not-applicable result mismatch")

delta = payload["delta"]
if delta != {"status": "unavailable", "reason": "image inventory unavailable"}:
    raise SystemExit("delta inventory-unavailable passthrough mismatch")
PY

    assert_not_contains "$stdout_file" "controller-secret" "image_cve leaked controller secrets to stdout"
    assert_not_contains "$stderr_file" "controller-secret" "image_cve leaked controller secrets to stderr"
    assert_contains "$log_file" "SSL_CERT_FILE=$ca_file" "image_cve did not pass the configured CA file"
    assert_contains "$log_file" 'AUTH_CONFIG=present' "image_cve did not stage the configured auth file"
    assert_contains "$log_file" 'ghcr.io/example/timeout@sha256:timeout' "image_cve did not apply the timeout to the timed-out image"
    assert_contains "$log_file" 'ghcr.io/example/termhang@sha256:termhang' "image_cve did not reach the SIGTERM-resistant image"
    assert_contains "$log_file" 'ghcr.io/example/error@sha256:error' "image_cve did not continue after a failing scan"
    assert_line_count "$log_file" 6 "image_cve command count changed unexpectedly"
    assert_process_gone "$child_pid_file" "image_cve left the SIGTERM-resistant child running"
    if [ "$(grep -c 'ghcr.io/example/app@sha256:111$' "$log_file")" -ne 1 ]; then
        fail "image_cve scanned the shared digest more than once"
    fi
}

run_timeout_clamp_test() {
    /usr/bin/python3 - "$stale_helper" "$cve_helper" <<'PY'
import importlib.util
import sys

def load_module(path: str, name: str):
    spec = importlib.util.spec_from_file_location(name, path)
    module = importlib.util.module_from_spec(spec)
    assert spec.loader is not None
    spec.loader.exec_module(module)
    return module

stale = load_module(sys.argv[1], "localirs_image_stale")
cve = load_module(sys.argv[2], "localirs_image_cve")

for module in (stale, cve):
    if module.normalize_timeout_seconds(1) != 1:
        raise SystemExit(f"{module.__name__} changed the minimum positive timeout")
    if module.normalize_timeout_seconds(300) != 300:
        raise SystemExit(f"{module.__name__} changed the maximum allowed timeout")
    if module.normalize_timeout_seconds(301) != 300:
        raise SystemExit(f"{module.__name__} did not clamp values above 300 seconds")
    if module.normalize_timeout_seconds(None) != 300:
        raise SystemExit(f"{module.__name__} lost the default timeout")
    for invalid in (0, -1):
        try:
            module.normalize_timeout_seconds(invalid)
        except ValueError:
            continue
        raise SystemExit(f"{module.__name__} accepted invalid timeout {invalid}")
PY
}

run_stale_test
run_cve_test
run_timeout_clamp_test
sh -n "$0"
