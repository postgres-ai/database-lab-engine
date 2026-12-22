#!/usr/bin/env bash
# run on a dedicated ZFS host without access to upstream credentials.
set -euo pipefail

iid=$1
export TAG=$2 POSTGRES_VERSION=$3 CI_REGISTRY_IMAGE=localhost/dblab

case "$POSTGRES_VERSION" in
  17|18) ;;
  *) echo "expected PostgreSQL 17 or 18" >&2; exit 1 ;;
esac

# hold the host lock until cleanup finishes, including after a disconnected SSH session.
exec 9>"$HOME/.dle-fork-zfs.lock"
flock -n 9 || { echo "the ZFS host is busy" >&2; exit 1; }

git init --quiet candidate
cd candidate
git fetch --no-tags --depth=1 https://gitlab.com/postgres-ai/database-lab.git "refs/merge-requests/$iid/head"
if [[ $(git rev-parse FETCH_HEAD) != "$TAG" ]]; then
  echo "the MR changed before checkout, review the new commit" >&2
  exit 1
fi
git checkout --detach FETCH_HEAD

# the detached upgrade container has no test labels and can keep the pool mounted.
cleanup_tests() {
  sudo docker ps -aq --filter 'name=^/dblab_upgrade_upgradeclone$' | xargs -r sudo docker rm -f
  bash ../engine/test/_cleanup.sh
}

# log to a file first. writing to a closed SSH session would kill the cleanup.
cleanup() {
  local log="$HOME/.dle-fork-zfs.cleanup.log"
  {
    cleanup_tests || true
    sudo docker image rm "$CI_REGISTRY_IMAGE/dblab-server:$TAG" || true
    if [[ $POSTGRES_VERSION == 17 ]]; then
      sudo docker image rm "$CI_REGISTRY_IMAGE/pg-upgrade:18-$TAG" || true
    fi
  } > "$log" 2>&1
  cat "$log" || true
}
trap cleanup EXIT
cleanup_tests

# run the suite from the protected ref against the candidate's configs and binaries.
ln -s ../candidate/engine/configs ../engine/configs
make -C engine build
install -D engine/bin/dblab engine/bin/cli/dblab-linux-amd64
sudo docker build -t "$CI_REGISTRY_IMAGE/dblab-server:$TAG" -f engine/Dockerfile.dblab-server engine

if [[ $POSTGRES_VERSION == 17 ]]; then
  target=$((POSTGRES_VERSION + 1))
  export PG_UPGRADE_IMAGE="$CI_REGISTRY_IMAGE/pg-upgrade:$target-$TAG"
  export UPGRADE_TEST_REQUIRED=true
  sudo docker build --build-arg "BASE_IMAGE=postgresai/extended-postgres:$target" \
    -t "$PG_UPGRADE_IMAGE" -f engine/Dockerfile.pg-upgrade engine
fi

bash ../engine/test/1.synthetic.sh
bash ../engine/test/2.logical_generic.sh
bash ../engine/test/4.physical_basebackup.sh
bash ../engine/test/6.clone_upgrade.sh 2>&1 | tee upgrade.log
if [[ ${UPGRADE_TEST_REQUIRED:-} == true ]]; then
  grep -Fx "UPGRADE_TEST_RESULT: executed source=$POSTGRES_VERSION target=$target" upgrade.log
fi
