#!/bin/sh
# What the inventory deploy path owes the fleet (CIT-305 / localirs-k2t):
#
#  - localirs-install.sh deploys playbooks/inventory.yml with the checkout, so
#    a merge to master is what changes the audited fleet; a host-side copy that
#    differs is reported loudly before it is replaced, and rolled back with the
#    binary when the new deploy is not healthy.
#  - The host's inventory.local.yml survives every deploy and is never taken
#    from the checkout: a checkout carrying one is refused outright. With a
#    private source configured it comes from there, checked first and rolled
#    back with the rest (homelab-7mfix).
#  - The output names the hosts that change and shows no address.
#  - run-sweep.sh merges an inventory.local.yml overlay over the deployed
#    inventory as a second -i when one exists, and fails on an explicitly
#    configured overlay that is missing or unreadable.
#
# Needs no Ansible, network or root: fake install/systemctl/curl/sleep/
# ansible-playbook on PATH, and a sandboxed checkout standing in for
# /opt/deploy/LocalIRS plus a sandboxed /opt/localirs tree. The installer's
# fixed SRC/DEST constants are substituted into a throwaway copy of the script;
# the test asserts the substitution happened, so a renamed constant fails here
# instead of touching real paths.
set -eu

repo_root="$(CDPATH= cd -- "$(dirname -- "$0")/../.." && pwd)"
installer="$repo_root/deploy/localirs-install.sh"
run_sweep="$repo_root/playbooks/bin/run-sweep.sh"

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

# unprivileged_prefix: prints a setpriv/runuser invocation that drops to the
# nobody user, or nothing when this suite already runs unprivileged. A
# chmod-000 fixture is only unreadable to non-root processes -- root bypasses
# the mode bits entirely, so [ -r ] accepts and open() succeeds on any file --
# and the CI job container runs this suite as root. The
# unreadable-overlay case therefore runs the wrapper through this prefix when
# we are root: that is also the real situation the check exists for, a sweep
# service account that cannot read its overlay. No setpriv and no runuser is
# an error, not a skip: losing the fixture would silently drop the check.
unprivileged_prefix() {
    [ "$(id -u)" -eq 0 ] || return 0

    nobody_uid="$(id -u nobody)"
    nobody_gid="$(id -g nobody)"
    if command -v setpriv >/dev/null 2>&1; then
        printf 'setpriv --reuid=%s --regid=%s --clear-groups' "$nobody_uid" "$nobody_gid"
    elif command -v runuser >/dev/null 2>&1; then
        printf 'runuser -u #%s --' "$nobody_uid"
    else
        fail "no setpriv or runuser to run the unreadable-overlay case unprivileged"
    fi
}

# ---------------------------------------------------------------------------
# Installer sandbox
# ---------------------------------------------------------------------------

write_stubs() {
    bin_dir="$1"

    # install(1): honor the file argument pair and ignore the mode/owner flags,
    # which need root and a real ansible_admin user this sandbox does not have.
    cat <<'EOF' > "$bin_dir/install"
#!/bin/sh
set -eu
printf 'install %s\n' "$*" >>"$LOCALIRS_TEST_LOG"
second_last=""
last=""
for arg do
    second_last="$last"
    last="$arg"
done
cp -p "$second_last" "$last"
EOF

    cat <<'EOF' > "$bin_dir/systemctl"
#!/bin/sh
set -eu
if [ "$1" = show ]; then
    printf 'LOCALIRS_X=1 PATH=%s\n' "${LOCALIRS_TEST_UNIT_PATH:-$PATH}"
    exit 0
fi
printf 'systemctl %s\n' "$*" >>"$LOCALIRS_TEST_LOG"
exit 0
EOF

    # There is no service account here, so no group to hand files to.
    printf '#!/bin/sh\necho servicegroup\n' > "$bin_dir/id"
    printf '#!/bin/sh\n[ "$1" = servicegroup ]\n' > "$bin_dir/chgrp"

    cat <<'EOF' > "$bin_dir/curl"
#!/bin/sh
set -eu
printf 'curl %s\n' "$*" >>"$LOCALIRS_TEST_LOG"
[ "${LOCALIRS_TEST_HEALTHY:-1}" = "1" ]
EOF

    # The unhealthy path retries /healthz 60 times with sleep 1 between; a
    # no-op sleep keeps that loop out of the test's runtime.
    cat <<'EOF' > "$bin_dir/sleep"
#!/bin/sh
exit 0
EOF

    # runuser -u USER -- COMMAND...: no other user here, so just the command.
    cat <<'EOF' > "$bin_dir/runuser"
#!/bin/sh
set -eu
[ "$1" = -u ] && [ "$3" = -- ] || exit 64
shift 3
exec "$@"
EOF

    # ansible-inventory -i FILE... --list for the fixtures here: a host is a
    # line "fooHost:", its variables are the "key: value" lines below it.
    cat <<'EOF' > "$bin_dir/ansible-inventory"
#!/usr/bin/env python3
import json, re, sys
args, hostvars = sys.argv[1:], {}
for flag, path in zip(args, args[1:]):
    if flag != "-i":
        continue
    host = None
    for line in open(path):
        if "BROKEN" in line:
            sys.exit("cannot parse: " + line)
        if m := re.match(r"\s+(\w+Host):", line):
            host = hostvars.setdefault(m[1], {})
        elif host is not None and (m := re.match(r"\s+(\w+): (\S+)", line)):
            host[m[1]] = m[2]
print(json.dumps({"_meta": {"hostvars": hostvars}, "guests": {"hosts": sorted(hostvars)}}))
EOF

    chmod +x "$bin_dir/install" "$bin_dir/systemctl" "$bin_dir/curl" "$bin_dir/sleep" \
        "$bin_dir/runuser" "$bin_dir/ansible-inventory" "$bin_dir/id" "$bin_dir/chgrp"
}

# sandboxed_installer DIR FILE: FILE with the installer's fixed paths pointed
# at sandbox DIR. SELF is the sandbox's own copy, so a self-update replaces
# that copy and never /usr/local/sbin.
sandboxed_installer() {
    sed -e "s|^SRC=/opt/deploy/LocalIRS$|SRC=$1/src|" \
        -e "s|^DEST=/opt/localirs$|DEST=$1/opt|" \
        -e "s|^CONFIG=/etc/localirs/deploy.env$|CONFIG=$1/deploy.env|" \
        -e "s|^SELF=/usr/local/sbin/localirs-install$|SELF=$1/install-test.sh|" "$2"
}

# sandbox NAME: a fresh checkout/DEST pair. The checkout mirrors what Jenkins
# leaves at /opt/deploy/LocalIRS; DEST mirrors the deployed /opt/localirs tree,
# including the old binary and (by default) a host inventory that differs from
# the checkout's -- the state CIT-305 found on ansibleBox.
sandbox() {
    name="$1"
    dir="$workdir/$name"
    mkdir -p "$dir/src/build" "$dir/src/playbooks" "$dir/opt/playbooks" "$dir/bin"

    printf '#!/bin/sh\necho new-binary\n' > "$dir/src/build/localirs"
    chmod +x "$dir/src/build/localirs"
    printf '#!/bin/sh\necho old-binary\n' > "$dir/opt/localirs"
    chmod +x "$dir/opt/localirs"

    printf 'all:\n  children:\n    guests:\n      hosts:\n        masterHost:\n          localirs_vmid: 901\n' \
        > "$dir/src/playbooks/inventory.yml"
    printf -- '- name: fast play\n  hosts: all\n' > "$dir/src/playbooks/fast_sweep.yml"

    printf 'all:\n  children:\n    guests:\n      hosts:\n        masterHost:\n          localirs_vmid: 901\n        liveOnlyHost:\n          localirs_vmid: 902\n' \
        > "$dir/opt/playbooks/inventory.yml"
    printf 'all:\n  vars:\n    ansible_user: host-local\n' > "$dir/opt/playbooks/inventory.local.yml"

    write_stubs "$dir/bin"

    # Point the installer's fixed constants at the sandbox. The grep guards
    # matter: if these substitutions ever stop matching, running the copy would
    # operate on the real /opt paths, so a failed substitution must fail here.
    sandboxed_installer "$dir" "$installer" > "$dir/install-test.sh"
    grep -q "^SRC=$dir/src$" "$dir/install-test.sh" || fail "$name: SRC substitution did not apply"
    grep -q "^DEST=$dir/opt$" "$dir/install-test.sh" || fail "$name: DEST substitution did not apply"
    grep -q "^CONFIG=$dir/deploy.env$" "$dir/install-test.sh" || fail "$name: CONFIG substitution did not apply"
    grep -q "^SELF=$dir/install-test.sh$" "$dir/install-test.sh" || fail "$name: SELF substitution did not apply"

    printf '%s' "$dir"
}

run_installer() {
    dir="$1"
    shift
    (
        cd "$dir" || exit 1
        env PATH="$dir/bin:$PATH" \
            LOCALIRS_TEST_LOG="$dir/commands.log" \
            "$@" \
            sh "$dir/install-test.sh" >"$dir/stdout.txt" 2>"$dir/stderr.txt"
    )
}

run_installer_healthy_deploy() {
    dir="$(sandbox healthy)"
    : > "$dir/commands.log"

    if ! run_installer "$dir" LOCALIRS_TEST_HEALTHY=1; then
        cat "$dir/stderr.txt" >&2
        fail "a healthy deploy unexpectedly failed"
    fi

    # The acceptance condition: after the deploy, the host's inventory.yml is
    # byte-identical to the checkout's. Only the documented local file differs.
    cmp -s "$dir/src/playbooks/inventory.yml" "$dir/opt/playbooks/inventory.yml" ||
        fail "deploy did not replace the host's inventory.yml with the checkout's"
    diff -u "$dir/src/playbooks/inventory.yml" "$dir/opt/playbooks/inventory.yml" >/dev/null ||
        fail "post-deploy inventory diff is not empty"

    # The host-only override survives untouched.
    printf 'all:\n  vars:\n    ansible_user: host-local\n' | cmp -s - "$dir/opt/playbooks/inventory.local.yml" ||
        fail "deploy touched the host's inventory.local.yml"

    # The divergence was announced with its diff before being replaced.
    assert_contains "$dir/stderr.txt" "replacing the host's playbooks/inventory.yml" \
        "a divergent host inventory was replaced without a warning"
    assert_contains "$dir/stderr.txt" "liveOnlyHost" \
        "the replacement warning did not show what the host had that the checkout lacks"
    assert_contains "$dir/stdout.txt" "localirs-install: healthy" "healthy deploy did not report health"

    grep -q '^systemctl restart localirs$' "$dir/commands.log" ||
        fail "deploy did not restart localirs"
    [ -f "$dir/opt/playbooks/inventory.yml.prev" ] ||
        fail "deploy did not keep a rollback copy of the host inventory"
}

run_installer_identical_deploy() {
    dir="$(sandbox identical)"
    # No divergence this time: the host already matches the checkout.
    cp -p "$dir/src/playbooks/inventory.yml" "$dir/opt/playbooks/inventory.yml"
    : > "$dir/commands.log"

    if ! run_installer "$dir" LOCALIRS_TEST_HEALTHY=1; then
        cat "$dir/stderr.txt" >&2
        fail "an identical-inventory deploy unexpectedly failed"
    fi
    assert_not_contains "$dir/stderr.txt" "replacing the host's playbooks/inventory.yml" \
        "an identical host inventory was needlessly reported as replaced"
    cmp -s "$dir/src/playbooks/inventory.yml" "$dir/opt/playbooks/inventory.yml" ||
        fail "identical deploy changed the host inventory"
}

run_installer_fresh_host_deploy() {
    dir="$(sandbox fresh)"
    # A host that never had an inventory.yml: nothing to warn about, nothing to
    # roll back to, and the deploy still lands the checkout's copy.
    rm "$dir/opt/playbooks/inventory.yml"

    if ! run_installer "$dir" LOCALIRS_TEST_HEALTHY=1; then
        cat "$dir/stderr.txt" >&2
        fail "a first deploy onto a host without an inventory unexpectedly failed"
    fi
    assert_not_contains "$dir/stderr.txt" "replacing the host's playbooks/inventory.yml" \
        "a first deploy warned about a replacement that never happened"
    cmp -s "$dir/src/playbooks/inventory.yml" "$dir/opt/playbooks/inventory.yml" ||
        fail "first deploy did not land the inventory"
}

run_installer_rollback() {
    dir="$(sandbox rollback)"

    if run_installer "$dir" LOCALIRS_TEST_HEALTHY=0; then
        fail "an unhealthy deploy unexpectedly succeeded"
    fi

    assert_contains "$dir/stderr.txt" "rolling back" "unhealthy deploy did not announce its rollback"
    # Both halves of the pre-deploy state come back: binary and inventory.
    printf '#!/bin/sh\necho old-binary\n' | cmp -s - "$dir/opt/localirs" ||
        fail "rollback did not restore the previous binary"
    printf 'all:\n  children:\n    guests:\n      hosts:\n        masterHost:\n          localirs_vmid: 901\n        liveOnlyHost:\n          localirs_vmid: 902\n' \
        | cmp -s - "$dir/opt/playbooks/inventory.yml" ||
        fail "rollback did not restore the host's previous inventory"
    # The restored state is what a healthy service was running before, so the
    # second health check must pass; the log shows both restarts.
    restarts="$(grep -c '^systemctl restart localirs$' "$dir/commands.log" || true)"
    [ "$restarts" -eq 2 ] || fail "rollback did not restart localirs twice (got $restarts)"
}

run_installer_refuses_committed_local_inventory() {
    dir="$(sandbox committed-local)"
    # The repository must never carry the host's override file: it would
    # overwrite host policy on deploy and put host-private tweaks into git.
    printf 'all:\n  vars:\n    ansible_user: leaked-from-checkout\n' \
        > "$dir/src/playbooks/inventory.local.yml"
    : > "$dir/commands.log"

    if run_installer "$dir" LOCALIRS_TEST_HEALTHY=1; then
        fail "a checkout carrying inventory.local.yml was not refused"
    fi
    assert_contains "$dir/stderr.txt" "must not be in the checkout" \
        "the refusal did not explain the committed inventory.local.yml"
    # Refused before anything was touched: no restart, host tree unchanged.
    [ ! -s "$dir/commands.log" ] ||
        fail "a refused deploy still ran commands (see commands.log)"
    printf '#!/bin/sh\necho old-binary\n' | cmp -s - "$dir/opt/localirs" ||
        fail "a refused deploy replaced the binary anyway"
    printf 'all:\n  children:\n    guests:\n      hosts:\n        masterHost:\n          localirs_vmid: 901\n        liveOnlyHost:\n          localirs_vmid: 902\n' \
        | cmp -s - "$dir/opt/playbooks/inventory.yml" ||
        fail "a refused deploy replaced the host inventory anyway"
}

# ---------------------------------------------------------------------------
# run-sweep.sh overlay
# ---------------------------------------------------------------------------

# homelab-0r92: a changed installer in the checkout replaces the installed one
# and runs in its place, so the deploy that carries it also uses it.
run_installer_updates_itself() {
    dir="$(sandbox self-update)"
    : > "$dir/commands.log"
    mkdir -p "$dir/src/deploy"
    # The checkout's installer as it will be installed (real paths), and the
    # same file pointed at this sandbox, which is what this test can run.
    sed 's|^set -eu$|set -eu\necho "localirs-install: new installer running"|' "$installer" > "$dir/new-installer.sh"
    grep -q 'new installer running' "$dir/new-installer.sh" || fail "self-update: could not mark the new installer"
    sandboxed_installer "$dir" "$dir/new-installer.sh" > "$dir/src/deploy/localirs-install.sh"

    if ! run_installer "$dir" LOCALIRS_TEST_HEALTHY=1; then
        cat "$dir/stderr.txt" >&2
        fail "a deploy with a changed installer failed"
    fi
    cmp -s "$dir/src/deploy/localirs-install.sh" "$dir/install-test.sh" ||
        fail "the changed installer was not installed"
    assert_contains "$dir/stderr.txt" "updating $dir/install-test.sh from the checkout" \
        "the installer update was not announced"
    assert_contains "$dir/stdout.txt" "new installer running" "the new installer did not run after the update"
    assert_contains "$dir/stdout.txt" "localirs-install: healthy" "the updated installer did not finish the deploy"
    [ "$(grep -c '^systemctl restart localirs$' "$dir/commands.log")" = 1 ] ||
        fail "the deploy after a self-update did not restart localirs exactly once"

    # The second run finds them equal and deploys without updating again.
    : > "$dir/commands.log"
    run_installer "$dir" LOCALIRS_TEST_HEALTHY=1 || fail "a deploy after the self-update failed"
    if grep -q "updating" "$dir/stderr.txt"; then
        fail "an installer equal to the checkout's updated itself again"
    fi
}

# A broken installer in the checkout is refused before anything is touched.
run_installer_refuses_broken_update() {
    dir="$(sandbox self-update-broken)"
    : > "$dir/commands.log"
    mkdir -p "$dir/src/deploy"
    printf '#!/bin/sh\nif then\n' > "$dir/src/deploy/localirs-install.sh"
    cp -p "$dir/install-test.sh" "$dir/installer-before.sh"

    if run_installer "$dir" LOCALIRS_TEST_HEALTHY=1; then
        fail "a checkout with a broken installer was deployed"
    fi
    assert_contains "$dir/stderr.txt" "has a syntax error; not installed, nothing deployed" \
        "a broken installer was refused without saying why"
    cmp -s "$dir/installer-before.sh" "$dir/install-test.sh" || fail "a broken installer replaced the installed one"
    [ ! -s "$dir/commands.log" ] || fail "a refused installer update still ran commands (see commands.log)"
    grep -q old-binary "$dir/opt/localirs" || fail "a refused installer update replaced the binary anyway"
}

write_fake_ansible() {
    bin_dir="$1"

    cat <<'EOF' > "$bin_dir/ansible-playbook"
#!/bin/sh
set -eu
printf 'ansible-playbook\n' >>"$LOCALIRS_TEST_LOG"
printf '%s\n' "$@" >"$LOCALIRS_TEST_ARGS"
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
cp "$LOCALIRS_TEST_PAYLOAD" "$output"
EOF
    chmod +x "$bin_dir/ansible-playbook"
}

# run_overlay_case CASE SCRIPT [ENV-ASSIGNMENTS...] -- runs the sweep wrapper
# against a fake playbooks tree with a fake ansible-playbook, whether or not it
# succeeds (callers assert on $dir/wrapper-status), and echoes the case dir.
run_overlay_case() {
    case_name="$1"
    script="$2"
    shift 2

    dir="$workdir/overlay-$case_name"
    mkdir -p "$dir/fakeplay/bin" "$dir/bin"
    write_fake_ansible "$dir/bin"
    cp "$script" "$dir/fakeplay/bin/run-sweep.sh"
    printf 'all:\n  children:\n    guests:\n      hosts:\n        baseHost: {}\n' \
        > "$dir/fakeplay/inventory.yml"
    printf '{"schema":"localirs.sweep.v1","sweep":"fast","hosts":{}}\n' > "$dir/payload.json"
    : > "$dir/commands.log"

    # Fixtures the case needs must exist before the wrapper runs: it checks
    # for the overlay at run time, not after.
    case "$case_name" in
        default-present)
            printf 'all:\n  vars:\n    overlay: yes\n' > "$dir/fakeplay/inventory.local.yml"
            ;;
        env-present)
            printf 'all:\n  vars:\n    overlay: yes\n' > "$workdir/env-overlay.yml"
            ;;
        env-unreadable)
            # Unreadable to an unprivileged process only -- see
            # unprivileged_prefix: when this suite runs as root the case runs
            # the wrapper as nobody, so the fixture keeps its meaning.
            printf 'all:\n  vars:\n    overlay: yes\n' > "$workdir/unreadable.yml"
            chmod 000 "$workdir/unreadable.yml"
            ;;
    esac

    # When the wrapper is about to run unprivileged under root (only possible
    # for the unreadable case), open the sandbox to it first -- everything
    # except the fixture itself, which lives in $workdir one level up and must
    # stay mode 000. The opening matters for more than convenience: if the
    # wrapper's readability check ever regresses, the fake ansible-playbook
    # must still be able to run and log, so the regression fails this suite
    # with the intended message instead of hiding behind a permission error.
    drop=
    extra_env=
    if [ "$case_name" = "env-unreadable" ]; then
        drop="$(unprivileged_prefix)"
        if [ -n "$drop" ]; then
            mkdir -p "$dir/tmp"
            chmod -R a+rX "$dir"
            chmod 0777 "$dir/tmp"         # the wrapper's mktemp runs unprivileged
            chmod 0666 "$dir/commands.log"
            chmod a+x "$workdir"          # mktemp -d left the parent 0700
            extra_env="TMPDIR=$dir/tmp"
        fi
    fi

    status=0
    # drop and extra_env are word-split on purpose: each is either empty or a
    # simple command / single ENV=VALUE assignment.
    # shellcheck disable=SC2086
    $drop env PATH="$dir/bin:$PATH" \
        LOCALIRS_TEST_LOG="$dir/commands.log" \
        LOCALIRS_TEST_ARGS="$dir/ansible-args.txt" \
        LOCALIRS_TEST_PAYLOAD="$dir/payload.json" \
        $extra_env \
        "$@" \
        sh "$dir/fakeplay/bin/run-sweep.sh" fast \
        >"$dir/stdout.txt" 2>"$dir/stderr.txt" || status=$?
    printf '%s' "$status" > "$dir/wrapper-status"

    printf '%s' "$dir"
}

run_overlay_tests() {
    # Default overlay present beside the deployed inventory: Ansible gets both
    # inventories, base first, and the sweep document still reaches stdout.
    dir="$(run_overlay_case default-present "$run_sweep")"
    [ "$(cat "$dir/wrapper-status")" -eq 0 ] ||
        fail "overlay case failed: $(cat "$dir/stderr.txt")"
    grep -qx -- '-i' "$dir/ansible-args.txt" ||
        fail "overlay case did not pass -i at all"
    base_line="$(grep -n -- "$dir/fakeplay/inventory.yml$" "$dir/ansible-args.txt" | head -1 | cut -d: -f1)"
    local_line="$(grep -n -- "$dir/fakeplay/inventory.local.yml$" "$dir/ansible-args.txt" | head -1 | cut -d: -f1)"
    [ -n "$base_line" ] && [ -n "$local_line" ] ||
        fail "overlay case did not pass both inventories to ansible"
    [ "$base_line" -lt "$local_line" ] ||
        fail "the local overlay must merge over the deployed inventory, not before it"
    cmp -s "$dir/payload.json" "$dir/stdout.txt" ||
        fail "overlay sweep did not pass the sweep document through"

    # No overlay on the host: exactly one inventory, as before this change.
    dir="$(run_overlay_case default-absent "$run_sweep")"
    [ "$(cat "$dir/wrapper-status")" -eq 0 ] ||
        fail "no-overlay case failed: $(cat "$dir/stderr.txt")"
    grep -q -- "$dir/fakeplay/inventory.yml" "$dir/ansible-args.txt" ||
        fail "no-overlay case did not pass the deployed inventory"
    if grep -q -- 'inventory.local.yml' "$dir/ansible-args.txt"; then
        fail "no-overlay case invented an overlay"
    fi

    # An explicitly configured overlay is merged even away from the default
    # path (this is how the setting is tested and how odd deployments wire it).
    dir="$(run_overlay_case env-present "$run_sweep" LOCALIRS_LOCAL_INVENTORY_FILE="$workdir/env-overlay.yml")"
    [ "$(cat "$dir/wrapper-status")" -eq 0 ] ||
        fail "configured-overlay case failed: $(cat "$dir/stderr.txt")"
    grep -q -- "$workdir/env-overlay.yml" "$dir/ansible-args.txt" ||
        fail "LOCALIRS_LOCAL_INVENTORY_FILE was not passed to ansible"

    # Bad input: an explicitly configured overlay that does not exist fails the
    # sweep loudly instead of silently auditing with the base inventory alone.
    dir="$(run_overlay_case env-missing "$run_sweep" LOCALIRS_LOCAL_INVENTORY_FILE="$workdir/no-such-inventory.yml")"
    [ "$(cat "$dir/wrapper-status")" -ne 0 ] ||
        fail "a missing configured overlay did not fail the sweep"
    if [ -s "$dir/commands.log" ]; then
        fail "a missing configured overlay still ran ansible"
    fi
    assert_contains "$dir/stderr.txt" "LOCALIRS_LOCAL_INVENTORY_FILE points at a missing file" \
        "a missing configured overlay was not explained"

    # Bad input: an unreadable overlay is a failure, not an empty merge.
    dir="$(run_overlay_case env-unreadable "$run_sweep" LOCALIRS_LOCAL_INVENTORY_FILE="$workdir/unreadable.yml")"
    [ "$(cat "$dir/wrapper-status")" -ne 0 ] ||
        fail "an unreadable overlay did not fail the sweep"
    if [ -s "$dir/commands.log" ]; then
        fail "an unreadable overlay still ran ansible"
    fi
    assert_contains "$dir/stderr.txt" "not readable" \
        "an unreadable overlay was not explained"
}

# A mistake in the alerts file or the maintenance windows stops LocalIRS from
# starting, so both must come back with the previous binary.
run_installer_rolls_back_startup_files() {
    dir="$(sandbox startup-files)"
    : > "$dir/commands.log"
    for name in alerts.yml maintenance.yml; do
        printf 'old\n' > "$dir/opt/playbooks/$name"
        printf 'broken\n' > "$dir/src/playbooks/$name"
    done
    if run_installer "$dir" LOCALIRS_TEST_HEALTHY=0; then
        fail "an unhealthy deploy reported success"
    fi
    for name in alerts.yml maintenance.yml; do
        [ "$(cat "$dir/opt/playbooks/$name")" = old ] || fail "a failed deploy left the new $name in place"
    done
}

# private_source DIR ADDRESS: a configured private source whose file gives
# masterHost this address, and a host copy with another one.
private_source() {
    printf 'all:\n  hosts:\n    masterHost:\n      ansible_host: 192.0.2.1\n' > "$1/opt/playbooks/inventory.local.yml"
    printf 'all:\n  hosts:\n    masterHost:\n      ansible_host: %s\n' "$2" > "$1/private.yml"
    printf 'LOCALIRS_LOCAL_INVENTORY_COMMAND="cat %s/private.yml"\n' "$1" > "$1/deploy.env"
}

assert_no_address() {
    if grep -qE '192\.0\.2\.' "$1/stdout.txt" "$1/stderr.txt"; then
        fail "the deploy output shows an address"
    fi
}

run_installer_private_inventory() {
    dir="$(sandbox private)"
    private_source "$dir" 192.0.2.2
    run_installer "$dir" LOCALIRS_TEST_HEALTHY=1 || { cat "$dir/stderr.txt" >&2; fail "a deploy with a private source failed"; }
    cmp -s "$dir/private.yml" "$dir/opt/playbooks/inventory.local.yml" ||
        fail "the private inventory was not installed"
    assert_contains "$dir/commands.log" "^install -m 640 -o root -g servicegroup .*inventory.local.yml" \
        "the private inventory was installed readable by everybody"
    [ "$(stat -c %a "$dir/opt/playbooks/inventory.local.yml.prev")" = 640 ] ||
        fail "the previous private inventory is readable by everybody"
    assert_contains "$dir/stderr.txt" "hosts changed: masterHost$" "the changed host was not named"
    assert_contains "$dir/stderr.txt" "hosts removed: liveOnlyHost$" "the removed host was not named"
    assert_no_address "$dir"

    # Not healthy: the host's own copy comes back with the rest.
    dir="$(sandbox private-rollback)"
    private_source "$dir" 192.0.2.2
    ! run_installer "$dir" LOCALIRS_TEST_HEALTHY=0 || fail "an unhealthy deploy reported success"
    assert_contains "$dir/opt/playbooks/inventory.local.yml" "192.0.2.1" "a failed deploy left the new private inventory in place"

    # Not healthy, and there was no copy before: none is left behind.
    dir="$(sandbox private-first)"
    private_source "$dir" 192.0.2.2
    rm "$dir/opt/playbooks/inventory.local.yml"
    ! run_installer "$dir" LOCALIRS_TEST_HEALTHY=0 || fail "an unhealthy first deploy reported success"
    [ ! -e "$dir/opt/playbooks/inventory.local.yml" ] || fail "a failed deploy left a private inventory where none was"
}

# Ansible installed for the service account only: found through the unit's PATH.
# Not found at all: a deploy without a private source goes on, one with it stops.
run_installer_finds_ansible_like_the_service() {
    for case_name in unit-path missing missing-private; do
        dir="$(sandbox "ansible-$case_name")"
        mkdir "$dir/own"
        mv "$dir/bin/ansible-inventory" "$dir/own/ansible-inventory"
        # The same search as for root, where a system-wide Ansible must not help.
        printf '#!/bin/sh\nexit 127\n' > "$dir/bin/ansible-inventory"
        chmod +x "$dir/bin/ansible-inventory"
        unit_path="$dir/bin:$PATH"
        [ "$case_name" != unit-path ] || unit_path="$dir/own:$unit_path"
        [ "$case_name" != missing-private ] || private_source "$dir" 192.0.2.2
        status=0
        run_installer "$dir" LOCALIRS_TEST_HEALTHY=1 LOCALIRS_TEST_UNIT_PATH="$unit_path" || status=$?
        case "$case_name" in
            unit-path)
                [ "$status" = 0 ] || fail "a deploy with Ansible on the unit's PATH failed"
                assert_contains "$dir/stderr.txt" "hosts removed: liveOnlyHost$" "Ansible on the unit's PATH was not used"
                ;;
            missing)
                [ "$status" = 0 ] || fail "a deploy without a private source needs Ansible"
                assert_contains "$dir/opt/localirs" new-binary "a deploy without Ansible did not install the binary"
                assert_contains "$dir/stderr.txt" "changed hosts are not listed" "the missing host list was not explained"
                ;;
            missing-private)
                [ "$status" != 0 ] || fail "an unchecked private inventory was deployed"
                assert_contains "$dir/stderr.txt" "nothing deployed" "the refusal was not explained"
                ;;
        esac
    done
}

# A source that fails, prints nothing or prints something Ansible cannot read
# stops the deploy before the host is touched.
run_installer_refuses_bad_private_inventory() {
    for case_name in failing empty broken; do
        dir="$(sandbox "private-$case_name")"
        private_source "$dir" 192.0.2.2
        : > "$dir/commands.log"
        case "$case_name" in
            failing) rm "$dir/private.yml" ;;
            empty) : > "$dir/private.yml" ;;
            broken) printf 'BROKEN 192.0.2.3\n' > "$dir/private.yml" ;;
        esac
        ! run_installer "$dir" LOCALIRS_TEST_HEALTHY=1 || fail "a $case_name private inventory was deployed"
        assert_contains "$dir/stderr.txt" "nothing deployed" "a $case_name private inventory was refused without saying why"
        assert_no_address "$dir"
        [ ! -s "$dir/commands.log" ] || fail "a $case_name private inventory still ran commands"
        assert_contains "$dir/opt/localirs" old-binary "a $case_name private inventory still replaced the binary"
        assert_contains "$dir/opt/playbooks/inventory.local.yml" "192.0.2.1" "a $case_name private inventory replaced the host's copy"
    done
}

run_watched_units_tests() {
    dir="$(run_overlay_case units-set "$run_sweep" LOCALIRS_WATCHED_UNITS='{"pi":["wg-quick@wg0.service"]}')"
    [ "$(cat "$dir/wrapper-status")" -eq 0 ] || fail "watched-units case failed: $(cat "$dir/stderr.txt")"
    grep -qxF -- '{"localirs_watched_units": {"pi":["wg-quick@wg0.service"]}}' "$dir/ansible-args.txt" ||
        fail "the watched units were not passed to ansible"
    dir="$(run_overlay_case units-unset "$run_sweep")"
    assert_not_contains "$dir/ansible-args.txt" watched_units "a run with no watched units passed some"
}

run_installer_healthy_deploy
run_installer_identical_deploy
run_installer_fresh_host_deploy
run_installer_rollback
run_installer_refuses_committed_local_inventory
run_installer_updates_itself
run_installer_refuses_broken_update
run_overlay_tests
run_installer_rolls_back_startup_files
run_installer_private_inventory
run_installer_finds_ansible_like_the_service
run_installer_refuses_bad_private_inventory
run_watched_units_tests

sh -n "$installer"
sh -n "$run_sweep"
sh -n "$0"
