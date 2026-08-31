#!/bin/sh
# What Paimon's shell connector executes. Paimon stores this script's stdout
# byte-for-byte as the dataset, so stdout must be the sweep document and
# nothing else -- ansible-playbook's own progress output goes to stderr
# (">&2" below), never mixed into the payload.
#
# Exiting non-zero when the document was not produced is deliberate: Paimon
# records a failed run with the error, and LocalIRS's staleness check sees no
# new dataset. A wrapper that emitted an empty or partial document instead
# would report a broken sweep as a healthy one.
#
# Syntax-check this file's target playbooks on ansibleBox, not here -- Ansible
# is not installed on the machine this script is authored on:
#   ansible-playbook --syntax-check fast_sweep.yml
set -eu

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

if ! ansible-playbook \
      -i "$playbook_dir/inventory.yml" \
      -e "localirs_sweep=$sweep" \
      -e "localirs_output=$output" \
      "$playbook_dir/${sweep}_sweep.yml" >&2; then
    echo "ansible-playbook failed for the $sweep sweep" >&2
    exit 1
fi

if [ ! -s "$output" ]; then
    echo "the $sweep sweep produced no document" >&2
    exit 1
fi

cat "$output"
