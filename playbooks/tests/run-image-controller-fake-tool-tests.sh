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
printf 'skopeo %s\n' "$*" >>"$log_file"

target=""
for arg in "$@"; do
    target="$arg"
done

case "$target" in
    docker://ghcr.io/example/app:latest)
        printf '%s\n' '{"Digest":"sha256:222"}'
        ;;
    docker://ghcr.io/example/bad:latest)
        printf '%s\n' 'controller-secret-on-stderr' >&2
        exit 9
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
printf 'trivy %s\n' "$*" >>"$log_file"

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
    ghcr.io/example/error@sha256:error)
        printf '%s\n' 'controller-secret-on-stderr' >&2
        exit 12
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

    cat <<EOF > "$input_file"
{"auth_file":"$auth_file","ca_file":"$ca_file","timeout_seconds":300,"hosts":{"alpha":{"status":"ok","data":{"applicable":true,"images":[{"reference":"ghcr.io/example/app:latest","local_digest":"sha256:111","os":"linux","architecture":"amd64"},{"reference":"ghcr.io/example/timeout:latest","local_digest":"sha256:333","os":"linux","architecture":"amd64"},{"reference":"ghcr.io/example/bad:latest","local_digest":"sha256:444","os":"linux","architecture":"amd64"}]}},"beta":{"status":"ok","data":{"applicable":true,"images":[{"reference":"ghcr.io/example/app:latest","local_digest":"sha256:111","os":"linux","architecture":"amd64"}]}},"gamma":{"status":"ok","data":{"applicable":false,"images":[]}},"delta":{"status":"unavailable","reason":"docker daemon probe failed"}}}
EOF
}

write_cve_input() {
    input_file="$1"
    auth_file="$2"
    ca_file="$3"

    cat <<EOF > "$input_file"
{"auth_file":"$auth_file","ca_file":"$ca_file","timeout_seconds":300,"hosts":{"alpha":{"status":"ok","data":{"applicable":true,"images":[{"reference":"ghcr.io/example/app:latest","local_digest":"sha256:111"},{"reference":"ghcr.io/example/huge:latest","local_digest":"sha256:huge"},{"reference":"ghcr.io/example/error:latest","local_digest":"sha256:error"},{"reference":"ghcr.io/example/timeout:latest","local_digest":"sha256:timeout"}]}},"beta":{"status":"ok","data":{"applicable":true,"images":[{"reference":"mirror.local/example/app:stable","local_digest":"sha256:111"}]}},"gamma":{"status":"ok","data":{"applicable":false,"images":[]}},"delta":{"status":"unavailable","reason":"docker daemon probe failed"}}}
EOF
}

run_stale_test() {
    test_dir="$workdir/stale"
    bin_dir="$test_dir/bin"
    input_file="$test_dir/input.json"
    stdout_file="$test_dir/stdout.json"
    stderr_file="$test_dir/stderr.txt"
    log_file="$test_dir/commands.log"
    auth_file="$test_dir/auth.json"
    ca_file="$test_dir/registry-ca.pem"

    mkdir -p "$bin_dir"
    printf '%s\n' 'controller-auth-secret' > "$auth_file"
    printf '%s\n' 'controller-ca-secret' > "$ca_file"
    write_fake_timeout "$bin_dir"
    write_fake_skopeo "$bin_dir"
    write_stale_input "$input_file" "$auth_file" "$ca_file"

    PATH="$bin_dir:$PATH" \
        LOCALIRS_TEST_LOG="$log_file" \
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
    {"reference": "ghcr.io/example/bad:latest", "reason": "skopeo inspect failed"},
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
    assert_contains "$log_file" 'timeout 300 skopeo docker://ghcr.io/example/app:latest' "image_stale did not bound skopeo with 300 seconds"
    assert_contains "$log_file" 'timeout 300 skopeo docker://ghcr.io/example/timeout:latest' "image_stale did not apply the timeout to the timed-out image"
    assert_contains "$log_file" 'timeout 300 skopeo docker://ghcr.io/example/bad:latest' "image_stale did not continue after a failing image"
    assert_contains "$log_file" '--authfile' "image_stale did not pass the configured auth file to skopeo"
    assert_contains "$log_file" '--override-os linux --override-arch amd64' "image_stale did not pass platform overrides to skopeo"
    assert_line_count "$log_file" 5 "image_stale command count changed unexpectedly"
    if [ "$(grep -c 'skopeo inspect .* docker://ghcr.io/example/app:latest' "$log_file")" -ne 1 ]; then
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
    auth_file="$test_dir/auth.json"
    ca_file="$test_dir/registry-ca.pem"

    mkdir -p "$bin_dir"
    printf '%s\n' 'controller-auth-secret' > "$auth_file"
    printf '%s\n' 'controller-ca-secret' > "$ca_file"
    write_fake_timeout "$bin_dir"
    write_fake_trivy "$bin_dir"
    write_cve_input "$input_file" "$auth_file" "$ca_file"

    PATH="$bin_dir:$PATH" \
        LOCALIRS_TEST_LOG="$log_file" \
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
    {"reference": "ghcr.io/example/error:latest", "digest": "sha256:error", "reason": "trivy image scan failed"},
    {"reference": "ghcr.io/example/huge:latest", "digest": "sha256:huge", "reason": "trivy image payload exceeded 2000 vulnerabilities"},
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
    assert_contains "$log_file" 'timeout 300 trivy ghcr.io/example/app@sha256:111' "image_cve did not bound trivy with 300 seconds"
    assert_contains "$log_file" 'timeout 300 trivy ghcr.io/example/timeout@sha256:timeout' "image_cve did not apply the timeout to the timed-out image"
    assert_contains "$log_file" 'timeout 300 trivy ghcr.io/example/error@sha256:error' "image_cve did not continue after a failing scan"
    if [ "$(grep -c 'trivy image --quiet --format json --timeout 5m0s --image-src remote ghcr.io/example/app@sha256:111' "$log_file")" -ne 1 ]; then
        fail "image_cve scanned the shared digest more than once"
    fi
}

run_stale_test
run_cve_test
sh -n "$0"
