#!/bin/sh
# Root-owned installer for the LocalIRS deploy. Installed once as
# /usr/local/sbin/localirs-install (root:root 0755); the `deploy` user may run
# exactly that path through sudo (/etc/sudoers.d/deploy-localirs). It takes no
# arguments and only reads from the fixed checkout below, so the deploy user
# cannot point it anywhere else.
#
# Copies build/localirs and playbooks/ into /opt/localirs -- inventory.yml
# included, so a merge to master is what changes the audited fleet -- restarts
# localirs, waits for /healthz, and puts the previous binary and inventory back
# if the new one is not healthy within 60 s.
#
# playbooks/inventory.local.yml is host-owned: it never comes from the checkout
# (a checkout that carries one is refused before anything is touched), the
# installer never overwrites or removes the host's copy, and run-sweep.sh
# merges it into every sweep when present. That file is where host-only
# overrides live now that inventory.yml deploys on every merge.
set -eu
SRC=/opt/deploy/LocalIRS
DEST=/opt/localirs
HEALTH=http://127.0.0.1:8090/healthz

[ -x "$SRC/build/localirs" ] || { echo "localirs-install: $SRC/build/localirs missing" >&2; exit 1; }
[ -d "$SRC/playbooks" ] || { echo "localirs-install: $SRC/playbooks missing" >&2; exit 1; }
# A committed inventory.local.yml would overwrite the host's overrides on the
# next deploy and put host-private tweaks into git. Refuse the whole deploy:
# this is a repository mistake, not something to paper over on the host.
[ ! -e "$SRC/playbooks/inventory.local.yml" ] || {
    echo "localirs-install: $SRC/playbooks/inventory.local.yml must not be in the checkout; host-only overrides belong on the host" >&2
    exit 1
}

healthy() {
  i=0
  while [ $i -lt 60 ]; do
    curl -fsS -m 5 "$HEALTH" >/dev/null 2>&1 && return 0
    i=$((i + 1)); sleep 1
  done
  return 1
}

cp -p "$DEST/localirs" "$DEST/localirs.prev"
install -m 755 -o ansible_admin -g ansible_admin "$SRC/build/localirs" "$DEST/localirs.new"
mv -f "$DEST/localirs.new" "$DEST/localirs"
# playbooks/: overwrite tracked files, inventory.yml included. A host-side
# inventory.yml that differs from the checkout's is about to be replaced --
# say so loudly first. Those differences used to be kept silently, which is
# how four hosts lived on ansibleBox for weeks without ever reaching this
# repository (CIT-305). Keep a copy for rollback: an inventory that stops the
# service from starting must not outlive the deploy that introduced it.
if [ -f "$DEST/playbooks/inventory.yml" ]; then
  if ! cmp -s "$SRC/playbooks/inventory.yml" "$DEST/playbooks/inventory.yml"; then
    echo "localirs-install: replacing the host's playbooks/inventory.yml with the deployed one; local-only changes are being dropped (anything permanent belongs in playbooks/inventory.local.yml):" >&2
    diff -u "$DEST/playbooks/inventory.yml" "$SRC/playbooks/inventory.yml" >&2 || true
  fi
  cp -p "$DEST/playbooks/inventory.yml" "$DEST/playbooks/inventory.yml.prev"
fi
tar -C "$SRC/playbooks" --exclude=./inventory.local.yml -cf - . | tar -C "$DEST/playbooks" --no-same-owner -xf -

systemctl restart localirs
if healthy; then
  echo "localirs-install: healthy"
  exit 0
fi
echo "localirs-install: not healthy within 60 s, rolling back" >&2
mv -f "$DEST/localirs.prev" "$DEST/localirs"
if [ -f "$DEST/playbooks/inventory.yml.prev" ]; then
  mv -f "$DEST/playbooks/inventory.yml.prev" "$DEST/playbooks/inventory.yml"
fi
systemctl restart localirs
healthy && echo "localirs-install: previous binary restored and healthy" >&2
exit 1
