#!/bin/sh
# What LocalIRS's sweep scheduler executes. LocalIRS parses this script's
# stdout as the sweep document, so stdout must be the document and nothing
# else -- ansible-playbook's own progress output goes to stderr (">&2"
# below), never mixed into the payload.
#
# Exiting non-zero when the document was not produced is deliberate: LocalIRS
# records a failed run with the end of stderr, and its staleness check sees
# no new sweep. A wrapper that emitted an empty or partial document instead
# would report a broken sweep as a healthy one.
#
# Syntax-check this file's target playbooks on ansibleBox, not here -- Ansible
# is not installed on the machine this script is authored on:
#   ansible-playbook --syntax-check fast_sweep.yml
set -eu

require_slow_var() {
    var_name="$1"
    eval "var_value=\${$var_name-}"

    if [ -z "$var_value" ]; then
        echo "$var_name is required in slow.env" >&2
        exit 1
    fi
}

load_slow_env() {
    env_file="${LOCALIRS_SLOW_ENV_FILE:-/etc/localirs/slow.env}"

    if [ ! -f "$env_file" ]; then
        echo "slow.env is missing" >&2
        exit 1
    fi

    if [ ! -r "$env_file" ]; then
        echo "slow.env is not readable by the current service account" >&2
        exit 1
    fi

    env_owner="$(stat -c '%u' "$env_file" 2>/dev/null)" || {
        echo "slow.env metadata is unreadable" >&2
        exit 1
    }
    env_mode="$(stat -c '%a' "$env_file" 2>/dev/null)" || {
        echo "slow.env metadata is unreadable" >&2
        exit 1
    }

    if [ "$env_owner" != "$(id -u)" ]; then
        echo "slow.env owner does not match the current service account" >&2
        exit 1
    fi

    if [ $((env_mode % 100)) -ne 0 ]; then
        echo "slow.env permissions are too broad" >&2
        exit 1
    fi

    if [ $((env_mode / 100)) -lt 4 ]; then
        echo "slow.env is not readable by the current service account" >&2
        exit 1
    fi

    set -a
    . "$env_file"
    set +a

    require_slow_var LOCALIRS_SLOW_EOL_CACHE
    require_slow_var LOCALIRS_SLOW_EOL_PRODUCTS
}

refresh_slow_eol_cache() {
    helper_bin="${LOCALIRS_UPDATE_EOL_CACHE_BIN:-$playbook_dir/bin/update-eol-cache.sh}"
    localirs_slow_eol_cache_usable=false

    if [ ! -x "$helper_bin" ]; then
        echo "EOL cache helper is unavailable" >&2
        exit 1
    fi

    if "$helper_bin"; then
        localirs_slow_eol_cache_usable=true
    else
        echo "warning: EOL cache refresh failed; slow sweep will continue without refreshed lifecycle data" >&2
    fi
}

sweep="${1:?usage: run-sweep.sh <fast|slow>}"
case "$sweep" in
    fast|slow)
        ;;
    *)
        echo "usage: run-sweep.sh <fast|slow>" >&2
        exit 1
        ;;
esac

playbook_dir="$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)"
output="$(mktemp)"
trap 'rm -f "$output"' EXIT

if [ "$sweep" = "slow" ]; then
    load_slow_env
    refresh_slow_eol_cache
fi

set -- \
    -i "$playbook_dir/inventory.yml" \
    -e "localirs_sweep=$sweep" \
    -e "localirs_output=$output"

# Host-local overrides live beside the deployed inventory in
# inventory.local.yml: never committed, never overwritten by a deploy (the
# installer refuses a checkout that carries one), and merged by Ansible over
# inventory.yml as a second -i. The LocalIRS registry reads only inventory.yml,
# so a new host belongs there through a pull request, not here.
# LOCALIRS_LOCAL_INVENTORY_FILE relocates the overlay; pointing it at a missing
# file is a mistake worth failing on, while the default's absence is normal.
if [ -n "${LOCALIRS_LOCAL_INVENTORY_FILE:-}" ] && [ ! -e "$LOCALIRS_LOCAL_INVENTORY_FILE" ]; then
    echo "LOCALIRS_LOCAL_INVENTORY_FILE points at a missing file: $LOCALIRS_LOCAL_INVENTORY_FILE" >&2
    exit 1
fi
local_inventory="${LOCALIRS_LOCAL_INVENTORY_FILE:-$playbook_dir/inventory.local.yml}"
if [ -e "$local_inventory" ] && [ ! -r "$local_inventory" ]; then
    echo "the local inventory is not readable: $local_inventory" >&2
    exit 1
fi
if [ -f "$local_inventory" ]; then
    set -- "$@" -i "$local_inventory"
fi

if [ "$sweep" = "slow" ]; then
    set -- "$@" -e "localirs_os_eol_cache_usable=$localirs_slow_eol_cache_usable"
fi

# LocalIRS passes the systemd units its alerts file names, as a JSON object
# from host to unit names. Unset (a run by hand) watches none.
if [ "$sweep" = "fast" ] && [ -n "${LOCALIRS_WATCHED_UNITS:-}" ]; then
    set -- "$@" -e "{\"localirs_watched_units\": $LOCALIRS_WATCHED_UNITS}"
fi

set -- "$@" "$playbook_dir/${sweep}_sweep.yml"

# Bound the playbook below the caller's own timeout (LocalIRS's defaults are
# 240s fast, 1800s slow) so a stalled host fails this sweep cleanly.
# timeout(1) runs the playbook in its own process group and kills that whole
# group: ansible's forks and ssh clients included. A caller that reaches this
# script through sudo cannot do that itself, because it may only signal sudo;
# a playbook left running keeps the shared SSH ControlMaster connection busy
# and stalls every later sweep.
case "$sweep" in
    fast) default_timeout=220 ;;
    slow) default_timeout=1740 ;;
esac
sweep_timeout="${LOCALIRS_SWEEP_TIMEOUT_SECONDS:-$default_timeout}"
case "$sweep_timeout" in
    ''|*[!0-9]*|0)
        echo "LOCALIRS_SWEEP_TIMEOUT_SECONDS must be a positive integer" >&2
        exit 1
        ;;
esac

# The playbook runs as a background job so that a SIGTERM from the caller
# (its timeout firing first, or the service stopping) interrupts wait and is
# passed on to timeout(1), which signals the playbook's process group. The
# caller cannot do that itself: timeout(1) puts the playbook in a group of
# its own, which a signal sent to this script's group does not reach.
#
# The trap is set before the job starts. Set after it, a SIGTERM arriving
# between the two lines would end this script and leave the playbook
# running. A signal that arrives before the job's pid is known is remembered
# and passed on as soon as it is.
playbook_pid=
stop_requested=
trap 'stop_requested=1; if [ -n "$playbook_pid" ]; then kill -TERM "$playbook_pid" 2>/dev/null || true; fi' TERM INT HUP
timeout --kill-after=10 "$sweep_timeout" ansible-playbook "$@" >&2 &
playbook_pid=$!
if [ -n "$stop_requested" ]; then
    kill -TERM "$playbook_pid" 2>/dev/null || true
fi
playbook_status=0
wait "$playbook_pid" || playbook_status=$?
if [ "$playbook_status" -gt 128 ] && kill -0 "$playbook_pid" 2>/dev/null; then
    # wait was interrupted by the trap; collect the real exit status.
    playbook_status=0
    wait "$playbook_pid" || playbook_status=$?
fi
trap - TERM INT HUP

if [ "$playbook_status" -eq 124 ]; then
    echo "ansible-playbook timed out after ${sweep_timeout}s for the $sweep sweep" >&2
    exit 1
fi
if [ "$playbook_status" -ne 0 ]; then
    echo "ansible-playbook failed for the $sweep sweep" >&2
    exit 1
fi

if [ ! -s "$output" ]; then
    echo "the $sweep sweep produced no document" >&2
    exit 1
fi

cat "$output"
