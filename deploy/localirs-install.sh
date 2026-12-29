#!/bin/sh
# Root-owned installer for the LocalIRS deploy. Installed once as
# /usr/local/sbin/localirs-install (root:root 0755); the `deploy` user may run
# exactly that path through sudo (/etc/sudoers.d/deploy-localirs). It takes no
# arguments and only reads from the fixed checkout below, so the deploy user
# cannot point it anywhere else.
#
# Copies build/localirs and playbooks/ into /opt/localirs -- inventory.yml
# included, so a merge to master is what changes the audited fleet -- restarts
# localirs, waits for /healthz, and puts the previous binary, inventory, alerts
# file and maintenance windows back if the new one is not healthy within 60 s.
#
# playbooks/inventory.local.yml is host-owned: it never comes from the checkout
# (a checkout that carries one is refused before anything is touched), the
# installer never overwrites or removes the host's copy, and run-sweep.sh
# merges it into every sweep when present. That file is where host-only
# overrides live now that inventory.yml deploys on every merge.
#
# The installer updates itself (homelab-0r92): when the checkout's
# deploy/localirs-install.sh differs from this file, it is syntax-checked,
# installed over this file and run instead, before anything else happens. A
# change to the installer then reaches the host with the deploy that carries
# it, instead of waiting for someone to reinstall it by hand.
set -eu
SRC=/opt/deploy/LocalIRS
DEST=/opt/localirs
SELF=/usr/local/sbin/localirs-install
HEALTH=http://127.0.0.1:8090/healthz

NEW_SELF="$SRC/deploy/localirs-install.sh"
if [ -f "$NEW_SELF" ] && ! cmp -s "$NEW_SELF" "$SELF"; then
    sh -n "$NEW_SELF" || {
        echo "localirs-install: $NEW_SELF has a syntax error; not installed, nothing deployed" >&2
        exit 1
    }
    echo "localirs-install: updating $SELF from the checkout:" >&2
    diff -u "$SELF" "$NEW_SELF" >&2 || true
    install -m 755 -o root -g root "$NEW_SELF" "$SELF.new"
    mv -f "$SELF.new" "$SELF"
    exec /bin/sh "$SELF"
fi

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
fi
# The files LocalIRS reads at startup. A mistake in any of them stops it from
# starting, so all of them roll back with the binary.
STARTUP_FILES="inventory.yml alerts.yml maintenance.yml"
for name in $STARTUP_FILES; do
  rm -f "$DEST/playbooks/$name.prev"
  if [ -f "$DEST/playbooks/$name" ]; then
    cp -p "$DEST/playbooks/$name" "$DEST/playbooks/$name.prev"
  fi
done
tar -C "$SRC/playbooks" --exclude=./inventory.local.yml -cf - . | tar -C "$DEST/playbooks" --no-same-owner -xf -

systemctl restart localirs
if healthy; then
  echo "localirs-install: healthy"
  exit 0
fi
echo "localirs-install: not healthy within 60 s, rolling back" >&2
mv -f "$DEST/localirs.prev" "$DEST/localirs"
for name in $STARTUP_FILES; do
  if [ -f "$DEST/playbooks/$name.prev" ]; then
    mv -f "$DEST/playbooks/$name.prev" "$DEST/playbooks/$name"
  fi
done
systemctl restart localirs
healthy && echo "localirs-install: previous binary restored and healthy" >&2
exit 1
