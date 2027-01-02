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
# playbooks/inventory.local.yml holds the addresses that the public repository
# must not show. It never comes from the checkout (a checkout that carries one
# is refused before anything is touched), and run-sweep.sh merges it into every
# sweep when present. It can come from a private place instead: the root-owned
# /etc/localirs/deploy.env may set LOCALIRS_LOCAL_INVENTORY_COMMAND to a command
# that prints the file. Without it, the host's own copy stays as it is.
#
# The output of a deploy is read by more people than that file, so a change of
# either inventory is reported by host name only, never by its content.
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
CONFIG=/etc/localirs/deploy.env
SERVICE_USER=ansible_admin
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

# PATH as the service has it: Ansible may be installed for that user only, and
# runuser would keep the PATH that sudo gave root.
SERVICE_PATH="$(systemctl show localirs -p Environment --value 2>/dev/null | tr ' ' '\n' | sed -n 's/^PATH=//p' | tail -n 1)"

as_service_user() {
  runuser -u "$SERVICE_USER" -- env PATH="${SERVICE_PATH:-$PATH}" "$@"
}

# only_for_service MODE PATH: root and the service account may read it.
only_for_service() {
  chgrp "$SERVICE_GROUP" "$2"
  chmod "$1" "$2"
}

# hosts_as_json OUT FILE...: what Ansible makes of these inventory files. Its
# messages can quote the files, so they are not shown.
hosts_as_json() {
  out="$1"; shift
  for file do
    shift
    [ ! -f "$file" ] || set -- "$@" -i "$file"
  done
  [ "$#" -gt 0 ] || { echo '{}' > "$out"; return 0; }
  as_service_user env ANSIBLE_INVENTORY_ANY_UNPARSED_IS_FAILED=true \
    ansible-inventory "$@" --list > "$out" 2>/dev/null
}

# print_changed_hosts OLD NEW: the names of the hosts that differ, no values.
print_changed_hosts() {
  python3 - "$1" "$2" <<'EOF'
import ipaddress, json, sys

def hosts(path):
    data = json.load(open(path))
    found = {name: [values, []] for name, values in data.get("_meta", {}).get("hostvars", {}).items()}
    for group, entry in data.items():
        for name in entry.get("hosts", []) if group != "_meta" else []:
            found.setdefault(name, [{}, []])[1].append(group)
    return found

def shown(name):
    try:
        ipaddress.ip_address(name)
    except ValueError:
        return name
    return "(a host named by its address)"

old, new = hosts(sys.argv[1]), hosts(sys.argv[2])
for word, names in (("added", new.keys() - old.keys()), ("removed", old.keys() - new.keys()),
                    ("changed", {n for n in old.keys() & new.keys() if old[n] != new[n]})):
    if names:
        print("localirs-install: hosts %s: %s" % (word, ", ".join(sorted(map(shown, names)))))
EOF
}

# Everything that can be refused is looked at here, before the host is touched.
# The service user reads the copies in $stage, and nobody else may.
SERVICE_GROUP="$(id -gn "$SERVICE_USER")"
stage="$(mktemp -d)"
trap 'rm -rf "$stage"' EXIT
only_for_service 750 "$stage"
NEW_LOCAL=""
LOCALIRS_LOCAL_INVENTORY_COMMAND=""
# shellcheck disable=SC1090
[ ! -f "$CONFIG" ] || . "$CONFIG"
if [ -n "$LOCALIRS_LOCAL_INVENTORY_COMMAND" ]; then
  NEW_LOCAL="$stage/inventory.local.yml"
  if ! as_service_user sh -c "$LOCALIRS_LOCAL_INVENTORY_COMMAND" > "$NEW_LOCAL" || [ ! -s "$NEW_LOCAL" ]; then
    echo "localirs-install: LOCALIRS_LOCAL_INVENTORY_COMMAND in $CONFIG failed or printed nothing; nothing deployed" >&2
    exit 1
  fi
  only_for_service 640 "$NEW_LOCAL"
fi
if [ -f "$SRC/playbooks/inventory.yml" ]; then
  cp "$SRC/playbooks/inventory.yml" "$stage/inventory.yml"
  chmod 644 "$stage/inventory.yml"
fi
if ! hosts_as_json "$stage/new.json" "$stage/inventory.yml" "${NEW_LOCAL:-$DEST/playbooks/inventory.local.yml}"; then
  # Only a file fetched just now is refused for it. Without a private source a
  # deploy does not depend on Ansible being found here.
  if [ -n "$NEW_LOCAL" ]; then
    echo "localirs-install: ansible-inventory is missing or cannot read the new inventory; nothing deployed. To see why, run it on this host as $SERVICE_USER" >&2
    exit 1
  fi
  echo "localirs-install: ansible-inventory is missing or cannot read the new inventory, so the changed hosts are not listed" >&2
elif hosts_as_json "$stage/old.json" "$DEST/playbooks/inventory.yml" "$DEST/playbooks/inventory.local.yml"; then
  print_changed_hosts "$stage/old.json" "$stage/new.json" >&2
else
  echo "localirs-install: ansible-inventory cannot read the host's present inventory, so the changed hosts are not listed" >&2
fi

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
    echo "localirs-install: replacing the host's playbooks/inventory.yml with the deployed one; local-only changes are being dropped (anything permanent belongs in playbooks/inventory.local.yml). The hosts that differ are listed above; the previous file is kept as inventory.yml.prev" >&2
  fi
fi
# The files LocalIRS reads at startup. A mistake in any of them stops it from
# starting, so all of them roll back with the binary.
STARTUP_FILES="inventory.yml alerts.yml maintenance.yml"
# The private inventory belongs to the inventory.yml it was checked with, so it
# goes back together with it.
ROLLBACK_FILES="$STARTUP_FILES${NEW_LOCAL:+ inventory.local.yml}"
for name in $ROLLBACK_FILES; do
  rm -f "$DEST/playbooks/$name.prev"
  if [ -f "$DEST/playbooks/$name" ]; then
    cp -p "$DEST/playbooks/$name" "$DEST/playbooks/$name.prev"
    [ "$name" != inventory.local.yml ] || only_for_service 640 "$DEST/playbooks/$name.prev"
  fi
done
tar -C "$SRC/playbooks" --exclude=./inventory.local.yml -cf - . | tar -C "$DEST/playbooks" --no-same-owner -xf -
if [ -n "$NEW_LOCAL" ] && cmp -s "$NEW_LOCAL" "$DEST/playbooks/inventory.local.yml"; then
  only_for_service 640 "$DEST/playbooks/inventory.local.yml"
elif [ -n "$NEW_LOCAL" ]; then
  install -m 640 -o root -g "$SERVICE_GROUP" "$NEW_LOCAL" "$DEST/playbooks/inventory.local.yml.new"
  mv -f "$DEST/playbooks/inventory.local.yml.new" "$DEST/playbooks/inventory.local.yml"
  echo "localirs-install: playbooks/inventory.local.yml replaced from its private source" >&2
fi

systemctl restart localirs
if healthy; then
  echo "localirs-install: healthy"
  exit 0
fi
echo "localirs-install: not healthy within 60 s, rolling back" >&2
mv -f "$DEST/localirs.prev" "$DEST/localirs"
for name in $ROLLBACK_FILES; do
  if [ -f "$DEST/playbooks/$name.prev" ]; then
    mv -f "$DEST/playbooks/$name.prev" "$DEST/playbooks/$name"
  elif [ "$name" = inventory.local.yml ]; then
    rm -f "$DEST/playbooks/$name"
  fi
done
systemctl restart localirs
healthy && echo "localirs-install: previous binary restored and healthy" >&2
exit 1
