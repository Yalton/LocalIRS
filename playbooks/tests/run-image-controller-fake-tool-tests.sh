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
        "Severity": "CRITICAL" if idx == 2000 else "HIGH",
        "FixedVersion": "1.0.0",
    }
    for idx in range(2001)
] + [
    # Below high is never reported, so it neither fills the cap nor counts
    # toward the total.
    {"VulnerabilityID": f"CVE-2098-{idx:04d}", "PkgName": f"low-{idx}", "Severity": severity, "FixedVersion": "1.0.0"}
    for idx, severity in enumerate(["LOW", "MEDIUM", "UNKNOWN", ""])
] + [
    # No fixed version, or a kernel package (the container runs on the
    # host's kernel): never reported either.
    {"VulnerabilityID": "CVE-2097-0001", "PkgName": "nofix", "Severity": "CRITICAL", "FixedVersion": ""},
    {"VulnerabilityID": "CVE-2097-0002", "PkgName": "nofix-null", "Severity": "HIGH"},
    {"VulnerabilityID": "CVE-2097-0003", "PkgName": "linux-libc-dev", "Severity": "CRITICAL", "FixedVersion": "6.1.1"},
    {"VulnerabilityID": "CVE-2097-0004", "PkgName": "linux-headers-6.1.0-13-amd64", "Severity": "HIGH", "FixedVersion": "6.1.1"},
    {"VulnerabilityID": "CVE-2097-0005", "PkgName": "kernel-headers", "Severity": "HIGH", "FixedVersion": "6.1.1"},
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
{"auth_file":"$auth_file","ca_file":"$ca_file","timeout_seconds":$timeout_seconds,"hosts":{"alpha":{"status":"ok","data":{"applicable":true,"images":[{"reference":"ghcr.io/example/app:latest","local_digest":"sha256:111","os":"linux","architecture":"amd64"},{"reference":"ghcr.io/example/array:latest","local_digest":"sha256:222","os":"linux","architecture":"amd64"},{"reference":"ghcr.io/example/timeout:latest","local_digest":"sha256:333","os":"linux","architecture":"amd64"},{"reference":"ghcr.io/example/termhang:latest","local_digest":"sha256:555","os":"linux","architecture":"amd64"},{"reference":"ghcr.io/example/bad:latest","local_digest":"sha256:444","os":"linux","architecture":"amd64"}]}},"beta":{"status":"ok","data":{"applicable":true,"images":[{"reference":"ghcr.io/example/app:latest","local_digest":"sha256:111","os":"linux","architecture":"amd64"}]}},"gamma":{"status":"ok","data":{"applicable":false,"images":[]}},"delta":{"status":"unavailable","reason":"docker daemon probe failed"},"epsilon":{"status":"ok","data":{"applicable":true,"images":[{"reference":"ghcr.io/example/app:latest","local_digest":"sha256:222","os":"linux","architecture":"amd64"},{"reference":"ghcr.io/example/app:latest","local_digest":"sha256:111","os":"linux","architecture":"amd64"}]}}}}
EOF
}

write_cve_input() {
    input_file="$1"
    auth_file="$2"
    ca_file="$3"
    timeout_seconds="$4"

    cat <<EOF > "$input_file"
{"auth_file":"$auth_file","ca_file":"$ca_file","timeout_seconds":$timeout_seconds,"hosts":{"alpha":{"status":"ok","data":{"applicable":true,"images":[{"reference":"ghcr.io/example/app:latest","local_digest":"sha256:111"},{"reference":"ghcr.io/example/huge:latest","local_digest":"sha256:huge"},{"reference":"ghcr.io/example/error:latest","local_digest":"sha256:error"},{"reference":"ghcr.io/example/array:latest","local_digest":"sha256:array"},{"reference":"ghcr.io/example/timeout:latest","local_digest":"sha256:timeout"},{"reference":"ghcr.io/example/termhang:latest","local_digest":"sha256:termhang"}]}},"beta":{"status":"ok","data":{"applicable":true,"images":[{"reference":"mirror.local/example/app:stable","local_digest":"sha256:111"}],"local_only":[{"reference":"local-build:dev","image_id":"sha256:ddd444"}]}},"gamma":{"status":"ok","data":{"applicable":false,"images":[]}},"delta":{"status":"unavailable","reason":"docker daemon probe failed"}}}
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

# Two containers on one tag with different digests: the older one must still
# be compared, not hidden behind the first one seen.
epsilon = payload["epsilon"]
if epsilon["data"]["images"] != [
    {"reference": "ghcr.io/example/app:latest", "local_digest": "sha256:111", "remote_digest": "sha256:222", "stale": True},
    {"reference": "ghcr.io/example/app:latest", "local_digest": "sha256:222", "remote_digest": "sha256:222", "stale": False},
]:
    raise SystemExit(f"epsilon two-digest images mismatch: {epsilon['data']['images']!r}")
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
images = alpha["data"]["images"]
if len(images) != 2 or images[0] != {
    "reference": "ghcr.io/example/app:latest",
    "digest": "sha256:111",
    "vulnerabilities": [
        {"id": "CVE-2099-0001", "package": "openssl", "severity": "critical", "fixed_version": "3.0.99"},
    ],
}:
    raise SystemExit("alpha successful scan mismatch (the MEDIUM glibc CVE must be dropped)")

# Over the 2000 cap the image is kept, capped, with its most severe entries.
huge = images[1]
if (
    huge.get("reference") != "ghcr.io/example/huge:latest"
    or huge.get("digest") != "sha256:huge"
    or huge.get("capped") is not True
    or huge.get("total") != 2001
    or len(huge.get("vulnerabilities", [])) != 2000
    or huge["vulnerabilities"][0] != {"id": "CVE-2099-2000", "package": "pkg-2000", "severity": "critical", "fixed_version": "1.0.0"}
):
    raise SystemExit("alpha capped image mismatch")

expected_unavailable = [
    {"reference": "ghcr.io/example/array:latest", "digest": "sha256:array", "reason": "trivy image scan returned malformed JSON"},
    {"reference": "ghcr.io/example/error:latest", "digest": "sha256:error", "reason": "trivy image scan failed"},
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
    ],
}]:
    raise SystemExit("beta did not reuse the shared digest scan result")
if beta["data"]["not_scanned"] != [{
    "reference": "local-build:dev",
    "image_id": "sha256:ddd444",
    "reason": "locally built image has no registry digest; not scanned",
}]:
    raise SystemExit(f"beta did not list the locally built image as not scanned: {beta['data'].get('not_scanned')!r}")
if beta["data"]["unavailable"] != []:
    raise SystemExit("beta reported a locally built image as unavailable")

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

write_fake_local_tools() {
    bin_dir="$1"

    # ssh: logs its argv; the remote command's image ID picks the behaviour.
    cat <<'EOF' > "$bin_dir/ssh"
#!/bin/sh
set -eu
printf 'ssh %s\n' "$*" >>"${LOCALIRS_TEST_LOG:?}"
remote=""
for arg in "$@"; do
    remote="$arg"
done
image_id="${remote##* }"
printf '%s\n' 'host-banner-on-stderr' >&2
case "$image_id" in
    sha256:b*)
        exit 255
        ;;
    sha256:7*)
        exec sleep 30
        ;;
    *)
        printf 'TAR:%s\n' "$image_id"
        ;;
esac
EOF
    chmod +x "$bin_dir/ssh"

    cat <<'EOF' > "$bin_dir/trivy"
#!/usr/bin/env python3
import json
import os
import sys

args = sys.argv[1:]
with open(os.environ["LOCALIRS_TEST_LOG"], "a", encoding="utf-8") as log:
    log.write("trivy " + " ".join(args) + "\n")

if args[0] == "image":
    tar = args[args.index("--input") + 1]
    out = args[args.index("--output") + 1]
    content = open(tar, encoding="utf-8").read().strip()
    with open(os.environ["LOCALIRS_TEST_LOG"], "a", encoding="utf-8") as log:
        log.write(f"tar-seen {tar} {content}\n")
    if content.startswith("TAR:sha256:d"):
        sys.exit(1)
    with open(out, "w", encoding="utf-8") as handle:
        json.dump({"bomFormat": "CycloneDX", "marker": content}, handle)
    sys.exit(0)

if args[0] == "sbom":
    marker = json.load(open(args[-1], encoding="utf-8"))["marker"]
    if "sbomfail" in marker:
        sys.exit(3)
    if marker.startswith("TAR:sha256:e"):
        entries = [
            {"VulnerabilityID": f"CVE-2099-{idx:04d}", "PkgName": f"pkg-{idx}", "Severity": "CRITICAL" if idx == 7 else "HIGH", "FixedVersion": "1"}
            for idx in range(2001)
        ]
    else:
        entries = [{"VulnerabilityID": "CVE-2099-0100", "PkgName": "busybox", "Severity": "HIGH", "FixedVersion": "1.37"}]
    print(json.dumps({"Results": [{"Target": args[-1], "Vulnerabilities": entries}]}))
    sys.exit(0)

sys.exit(2)
EOF
    chmod +x "$bin_dir/trivy"
}

# Locally built images: exported over ssh (docker save), SBOM cached by
# image ID, the cached SBOM scanned every run; per-run caps; failures keep
# the host's coverage.
run_local_image_test() {
    test_dir="$workdir/local"
    bin_dir="$test_dir/bin"
    cache_dir="$test_dir/cache"
    log_file="$test_dir/commands.log"

    mkdir -p "$bin_dir" "$cache_dir/lochost" "$cache_dir/.tmp-export-stale"
    write_fake_local_tools "$bin_dir"

    /usr/bin/python3 - "$test_dir" "$cache_dir" <<'PY'
import json
import os
import sys
import time

test_dir, cache_dir = sys.argv[1], sys.argv[2]

def iid(ch):
    return "sha256:" + ch * 64

images = [
    ("app-a:latest", "a", 100),        # exported and scanned
    ("big-c:latest", "c", 10000),      # over the byte cap: pending
    ("fail-b:latest", "b", 200),       # ssh export fails
    ("sbom-d:latest", "d", 300),       # SBOM generation fails
    ("huge-e:latest", "e", 150),       # SBOM scan over the 2000 cap
    ("cached-f:latest", "f", 999999),  # SBOM already cached: never exported
    ("hang-7:latest", "7", 50),        # export times out
    ("rescanfail-9:latest", "9", 60),  # cached SBOM whose scan fails
]
local_only = [{"reference": ref, "image_id": iid(ch), "size": size} for ref, ch, size in images]
local_only.append({"reference": "app-a:latest", "image_id": iid("a"), "size": 100})  # duplicate
local_only.append({"reference": "no-id:latest", "image_id": "abc", "size": 1})

def write_input(path, **overrides):
    settings = {
        "enabled": True,
        "cache_dir": cache_dir,
        "max_exports": 10,
        "max_export_bytes": 1000,
        "budget_seconds": 600,
        "export_timeout_seconds": 1,
        "min_free_bytes": 1,
    }
    settings.update(overrides)
    payload = {
        "timeout_seconds": 5,
        "connections": {"lochost": {"host": "lochost.example", "user": "ansible_admin", "port": "2222"}},
        "local_scan": settings,
        "hosts": {
            "lochost": {"status": "ok", "data": {"applicable": True, "images": [], "local_only": local_only}},
            "downhost": {"status": "unavailable", "reason": "docker daemon probe failed"},
        },
    }
    with open(path, "w", encoding="utf-8") as handle:
        json.dump(payload, handle)

write_input(os.path.join(test_dir, "input1.json"))
write_input(os.path.join(test_dir, "input2.json"))
write_input(os.path.join(test_dir, "input-disk.json"), min_free_bytes=1 << 62)
write_input(os.path.join(test_dir, "input-count.json"), max_exports=1, max_export_bytes=1 << 40)
write_input(os.path.join(test_dir, "input-bad.json"), max_exports=0)

for ch, marker in (("f", "TAR:" + iid("f")), ("9", "sbomfail")):
    with open(os.path.join(cache_dir, "lochost", iid(ch) + ".cdx.json"), "w", encoding="utf-8") as handle:
        json.dump({"bomFormat": "CycloneDX", "marker": marker}, handle)
old = time.time() - 20 * 24 * 3600
stale = os.path.join(cache_dir, "lochost", iid("0") + ".cdx.json")
with open(stale, "w", encoding="utf-8") as handle:
    handle.write("{}")
os.utime(stale, (old, old))
os.utime(os.path.join(cache_dir, ".tmp-export-stale"), (old, old))
PY

    run_helper() {
        PATH="$bin_dir:$PATH" LOCALIRS_TEST_LOG="$log_file" \
            /usr/bin/python3 "$cve_helper" "$test_dir/$1" >"$test_dir/$2" 2>"$test_dir/$2.stderr"
    }

    : >"$log_file"
    run_helper input1.json run1.json
    cp "$log_file" "$test_dir/run1.log"
    : >"$log_file"
    run_helper input2.json run2.json
    cp "$log_file" "$test_dir/run2.log"

    /usr/bin/python3 - "$test_dir" "$cache_dir" <<'PY'
import json
import os
import sys

test_dir, cache_dir = sys.argv[1], sys.argv[2]

def iid(ch):
    return "sha256:" + ch * 64

def load(name):
    with open(os.path.join(test_dir, name), encoding="utf-8") as handle:
        return json.load(handle)

def lines(name):
    with open(os.path.join(test_dir, name), encoding="utf-8") as handle:
        return handle.read().splitlines()

busybox = [{"id": "CVE-2099-0100", "package": "busybox", "severity": "high", "fixed_version": "1.37"}]

run1 = load("run1.json")
if run1["downhost"] != {"status": "unavailable", "reason": "image inventory unavailable"}:
    raise SystemExit("downhost passthrough changed")
host = run1["lochost"]
if host["status"] != "ok":
    raise SystemExit("lochost lost its status")
data = host["data"]
by_digest = {image["digest"]: image for image in data["images"]}
if sorted(by_digest) != [iid("a"), iid("e"), iid("f")]:
    raise SystemExit(f"run1 scanned images mismatch: {sorted(by_digest)!r}")
if by_digest[iid("a")] != {"reference": "app-a:latest", "digest": iid("a"), "vulnerabilities": busybox}:
    raise SystemExit("run1 exported image result is not in the registry-image shape")
huge = by_digest[iid("e")]
if huge.get("capped") is not True or huge.get("total") != 2001 or len(huge["vulnerabilities"]) != 2000 or huge["vulnerabilities"][0]["id"] != "CVE-2099-0007":
    raise SystemExit("run1 local image over the cap was not capped like a registry image")
if by_digest[iid("f")]["vulnerabilities"] != busybox:
    raise SystemExit("run1 cached SBOM was not scanned")
expected_not_scanned = [
    {"reference": "big-c:latest", "image_id": iid("c"), "reason": "pending export"},
    {"reference": "fail-b:latest", "image_id": iid("b"), "reason": "local image export failed"},
    {"reference": "hang-7:latest", "image_id": iid("7"), "reason": "local image export timed out"},
    {"reference": "no-id:latest", "image_id": "abc", "reason": "image inventory entry missing required fields"},
    {"reference": "sbom-d:latest", "image_id": iid("d"), "reason": "local image SBOM generation failed"},
]
if data["not_scanned"] != expected_not_scanned:
    raise SystemExit(f"run1 not_scanned mismatch: {data['not_scanned']!r}")
# Export failures keep coverage; only the failed scan of a cached SBOM is
# unavailable (its open findings must not be resolved).
if data["unavailable"] != [{"reference": "rescanfail-9:latest", "digest": iid("9"), "reason": "trivy SBOM scan failed"}]:
    raise SystemExit(f"run1 unavailable mismatch: {data['unavailable']!r}")

log1 = lines("run1.log")
ssh1 = [line for line in log1 if line.startswith("ssh ")]
exported1 = [line.rsplit(" ", 1)[1] for line in ssh1]
# Smallest first: 7 (50), a (100), e (150), b (200), d (300); c is over the byte cap.
if exported1 != [iid("7"), iid("a"), iid("e"), iid("b"), iid("d")]:
    raise SystemExit(f"run1 export order mismatch: {exported1!r}")
expected_ssh = f"ssh -o BatchMode=yes -o ConnectTimeout=15 -o ServerAliveInterval=15 -o ServerAliveCountMax=4 -p 2222 -l ansible_admin -- lochost.example sudo -n nice -n 19 ionice -c 3 docker save {iid('a')}"
if expected_ssh not in ssh1:
    raise SystemExit(f"run1 ssh command mismatch: {ssh1!r}")
for line in log1:
    if line.startswith("trivy image") and ("--cache-backend memory" not in line or "--skip-db-update" not in line or "--format cyclonedx" not in line):
        raise SystemExit(f"run1 SBOM generation flags mismatch: {line}")
if not any(line.startswith("tar-seen ") and line.endswith("TAR:" + iid("a")) for line in log1):
    raise SystemExit("run1 SBOM generation did not read the exported tar")
sbom_scans1 = sorted(line.rsplit("/", 1)[1] for line in log1 if line.startswith("trivy sbom"))
if sbom_scans1 != sorted(iid(ch) + ".cdx.json" for ch in "aef9"):
    raise SystemExit(f"run1 SBOM scans mismatch: {sbom_scans1!r}")

# Checked after both runs: c was exported in run 2; the 20-day-old entry is pruned.
entries = sorted(os.listdir(cache_dir))
if entries != ["lochost"]:
    raise SystemExit(f"export scratch left in the cache dir (tars not deleted): {entries!r}")
cached = sorted(os.listdir(os.path.join(cache_dir, "lochost")))
expected_cached = sorted(
    [iid(ch) + ".cdx.json" for ch in "acef9"] + [iid(ch) + ".failed.json" for ch in "bd7"]
)
if cached != expected_cached:
    raise SystemExit(f"cache contents after run 2 mismatch (stale entry not pruned?): {cached!r}")

# Run 2: cached images are not exported again but are rescanned; the
# never-tried image goes first and may exceed the byte cap on its own; the
# images that failed before wait behind it.
run2 = load("run2.json")["lochost"]["data"]
digests2 = sorted(image["digest"] for image in run2["images"])
if digests2 != [iid("a"), iid("c"), iid("e"), iid("f")]:
    raise SystemExit(f"run2 scanned images mismatch: {digests2!r}")
log2 = lines("run2.log")
exported2 = [line.rsplit(" ", 1)[1] for line in log2 if line.startswith("ssh ")]
if exported2 != [iid("c")]:
    raise SystemExit(f"run2 re-exported cached images or skipped the oversized first export: {exported2!r}")
sbom_scans2 = sorted(line.rsplit("/", 1)[1] for line in log2 if line.startswith("trivy sbom"))
if sbom_scans2 != sorted(iid(ch) + ".cdx.json" for ch in "acef9"):
    raise SystemExit(f"run2 did not rescan every cached SBOM: {sbom_scans2!r}")
reasons2 = {item["image_id"]: item["reason"] for item in run2["not_scanned"]}
for ch in "bd7":
    if reasons2.get(iid(ch)) != "pending export":
        raise SystemExit(f"run2 earlier-failed image {ch} reason mismatch: {reasons2!r}")
if os.path.exists(os.path.join(cache_dir, "lochost", iid("c") + ".failed.json")):
    raise SystemExit("run2 wrote a failure marker for a successful export")
PY

    # Count cap: only one export per run.
    : >"$log_file"
    rm -f "$cache_dir/lochost/"*.failed.json
    run_helper input-count.json run-count.json
    if [ "$(grep -c '^ssh ' "$log_file")" -ne 1 ]; then
        fail "local image export ignored the per-run count cap"
    fi

    # Not enough controller disk: nothing is exported, coverage kept.
    : >"$log_file"
    run_helper input-disk.json run-disk.json
    assert_not_contains "$log_file" '^ssh ' "local image export ran without enough controller disk"
    assert_contains "$test_dir/run-disk.json" 'pending export: not enough free disk on the controller' "local image export did not report the disk shortfall"

    # A bad setting turns local scanning off instead of failing the helper.
    : >"$log_file"
    run_helper input-bad.json run-bad.json
    assert_not_contains "$log_file" '^ssh ' "local image export ran with an invalid setting"
    assert_contains "$test_dir/run-bad.json" 'locally built image has no registry digest; not scanned' "an invalid local setting did not fall back to not scanned"

    for out in run1 run2 run-count run-disk run-bad; do
        assert_not_contains "$test_dir/$out.json" "host-banner" "local image export leaked ssh stderr into the payload"
        /usr/bin/python3 -c 'import json,sys; json.load(open(sys.argv[1]))' "$test_dir/$out.json" || fail "$out is not JSON"
    done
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
run_local_image_test
run_timeout_clamp_test
sh -n "$0"
