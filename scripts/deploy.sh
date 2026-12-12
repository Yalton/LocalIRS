#!/bin/sh
# Jenkins stack-deploy entry point (see .deploy.json: target ansiblebox).
# Runs as the `deploy` user on ansibleBox from the checkout at
# /opt/deploy/LocalIRS, after Jenkins has detached it to origin/master.
#
# 1. Builds the binary in a pinned Go container (no Go toolchain on the host).
# 2. Hands the checkout to the root-owned installer, which copies the binary
#    and playbooks/ into /opt/localirs, restarts the service, checks /healthz
#    and rolls back to the previous binary if it is not healthy.
#
# --no-pull is accepted for the Jenkins contract; Jenkins already moved the
# checkout, so there is nothing to pull either way.
set -eu
cd "$(dirname "$0")/.."

GO_IMAGE="golang:1.26.5-bookworm@sha256:53eeac89074db483fdf0ab3be1df32bf6e47562263d2d0d6baa7f26acb4957dd"

mkdir -p build
echo "deploy: building localirs $(git rev-parse --short HEAD) in $GO_IMAGE"
docker run --rm \
  --user "$(id -u):$(id -g)" \
  -e HOME=/tmp -e GOCACHE=/tmp/gocache -e GOMODCACHE=/tmp/gomod -e CGO_ENABLED=0 \
  -v "$PWD:/src" -w /src \
  "$GO_IMAGE" \
  go build -trimpath -o build/localirs ./cmd/localirs

echo "deploy: installing"
exec sudo -n /usr/local/sbin/localirs-install
