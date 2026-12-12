#!/bin/sh
# Root-owned installer for the LocalIRS deploy. Installed once as
# /usr/local/sbin/localirs-install (root:root 0755); the `deploy` user may run
# exactly that path through sudo (/etc/sudoers.d/deploy-localirs). It takes no
# arguments and only reads from the fixed checkout below, so the deploy user
# cannot point it anywhere else.
#
# Copies build/localirs and playbooks/ into /opt/localirs (keeping the host's
# playbooks/inventory.yml), restarts localirs, waits for /healthz, and puts
# the previous binary back if the new one is not healthy within 60 s.
set -eu
SRC=/opt/deploy/LocalIRS
DEST=/opt/localirs
HEALTH=http://127.0.0.1:8090/healthz

[ -x "$SRC/build/localirs" ] || { echo "localirs-install: $SRC/build/localirs missing" >&2; exit 1; }
[ -d "$SRC/playbooks" ] || { echo "localirs-install: $SRC/playbooks missing" >&2; exit 1; }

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
# playbooks/: overwrite tracked files, keep host-local inventory.yml.
tar -C "$SRC/playbooks" --exclude=./inventory.yml -cf - . | tar -C "$DEST/playbooks" --no-same-owner -xf -

systemctl restart localirs
if healthy; then
  echo "localirs-install: healthy"
  exit 0
fi
echo "localirs-install: not healthy within 60 s, rolling back" >&2
mv -f "$DEST/localirs.prev" "$DEST/localirs"
systemctl restart localirs
healthy && echo "localirs-install: previous binary restored and healthy" >&2
exit 1
