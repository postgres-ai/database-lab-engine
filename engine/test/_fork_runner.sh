#!/usr/bin/env bash
set -euo pipefail

# Run inside a disposable GitLab-hosted job container. Never use a host Docker socket.
if [[ -S /var/run/docker.sock || -n ${DOCKER_HOST:-} ]]; then
  echo "refusing to use an existing docker daemon in a fork job" >&2
  exit 1
fi

export DEBIAN_FRONTEND=noninteractive
apt-get update -qq
apt-get install -y --no-install-recommends docker.io
if ! command -v docker >/dev/null; then
  apt-get install -y --no-install-recommends docker-cli
fi

# Keep Docker layers on the builds volume, outside the job's overlay filesystem.
# Let the daemon select a driver supported by the backing filesystem.
unset DOCKER_DRIVER
docker_root=$(mktemp -d "${CI_BUILDS_DIR}/dockerd.XXXXXXXX")
dockerd --data-root="$docker_root" --host=unix:///var/run/docker.sock > /tmp/dockerd.log 2>&1 &
if ! timeout 60 bash -c 'until docker info >/dev/null 2>&1; do sleep 1; done'; then
  cat /tmp/dockerd.log >&2
  exit 1
fi

# initdb inside the upgrade container runs with the caller's uid and refuses root.
useradd --create-home --groups docker tester
chown -R tester "$CI_PROJECT_DIR"
