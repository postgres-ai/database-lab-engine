#!/bin/bash
set -euxo pipefail

# End-to-end acceptance test for DBLab 5 zero-egress PII isolation (piiIsolated=true) on real
# Docker networks, OpenZFS clones, checkpoint rewind, clone reset, and engine restart.

TAG=${TAG:-${CI_COMMIT_REF_SLUG:-"master"}}
IMAGE2TEST="registry.gitlab.com/postgres-ai/database-lab/dblab-server:${TAG}"
DLE_SERVER_NAME="dblab_server_v5_supa_iso_test"

export POSTGRES_VERSION="${POSTGRES_VERSION:-18}"
export DLE_SERVER_PORT="${DLE_SERVER_PORT:-12347}"
export DLE_PORT_POOL_FROM="${DLE_PORT_POOL_FROM:-9200}"
export DLE_PORT_POOL_TO="${DLE_PORT_POOL_TO:-9299}"
export DLE_TEST_MOUNT_DIR="/var/lib/test/dblab_mount"
export DLE_TEST_POOL_NAME="test_dblab_pool"

VERIFICATION_TOKEN="secret_v5_supa_iso_token"
CLONE_ID="v5-iso-clone"
CLONE_USER="iso_user"
CLONE_PASS="IsoPass!2026"
LOG_FOLLOWER_PID=""

V5_SUPABASE_ISO_MAJORS="${V5_SUPABASE_ISO_MAJORS:-17 18}"
V5_SUPABASE_ISO_REQUIRED="${V5_SUPABASE_ISO_REQUIRED:-false}"

DIR=${0%/*}

report_supabase_iso_test() {
  echo "V5_SUPABASE_ISO_RESULT: $1 postgres=${POSTGRES_VERSION}"
}

if [[ " ${V5_SUPABASE_ISO_MAJORS} " != *" ${POSTGRES_VERSION} "* ]]; then
  report_supabase_iso_test "skipped-version-not-supported"
  echo "SKIP: v5 Supabase isolation E2E is exercised on PostgreSQL ${V5_SUPABASE_ISO_MAJORS} only"

  if [[ "${V5_SUPABASE_ISO_REQUIRED}" == "true" ]]; then
    echo "ERROR: this job is expected to run v5 Supabase isolation E2E on PostgreSQL ${POSTGRES_VERSION}" >&2
    exit 1
  fi

  exit 0
fi

stop_log_follower() {
  if [[ -n "${LOG_FOLLOWER_PID}" ]]; then
    kill "${LOG_FOLLOWER_PID}" 2>/dev/null || true
    LOG_FOLLOWER_PID=""
  fi
}

cleanup() {
  local rc=$?
  stop_log_follower
  if [[ "${rc}" -ne 0 ]]; then
    echo "=== DBLab container tail on failure (exit=${rc}) ===" >&2
    sudo docker logs --tail 80 "${DLE_SERVER_NAME}" 2>&1 || true
  fi
  sudo docker rm -f "${DLE_SERVER_NAME}" "${CLONE_ID}" dblab_pg_iso_init 2>/dev/null || true
  if [[ -n "${PII_NET:-}" ]]; then
    sudo docker network rm "${PII_NET}" 2>/dev/null || true
  fi
}
trap cleanup EXIT

curl_expect_2xx() {
  local tmp_body
  tmp_body=$(mktemp)
  local code
  code=$(curl -sS -o "${tmp_body}" -w "%{http_code}" "$@")
  local body
  body=$(cat "${tmp_body}")
  rm -f "${tmp_body}"
  if [[ ! "${code}" =~ ^2[0-9][0-9]$ ]]; then
    echo "ERROR: HTTP ${code} from curl $*: ${body}" >&2
    return 1
  fi
  printf '%s' "${body}"
}

### Step 1. Prepare host with Docker and file-backed ZFS pool
# shellcheck source=_prerequisites.ubuntu.sh
source "${DIR}/_prerequisites.ubuntu.sh"
# shellcheck source=_zfs.file.sh
source "${DIR}/_zfs.file.sh"

### Step 2. Seed synthetic PostgreSQL data directory
sudo docker rm -f dblab_pg_iso_init || true
sudo docker run \
  --name dblab_pg_iso_init \
  --label dblab_sync \
  --label dblab_test \
  --env PGDATA=/var/lib/postgresql/pgdata \
  --env POSTGRES_HOST_AUTH_METHOD=trust \
  --volume "${DLE_TEST_MOUNT_DIR}/${DLE_TEST_POOL_NAME}/data:/var/lib/postgresql/pgdata" \
  --detach \
  "postgres:${POSTGRES_VERSION}-alpine"

# probe over tcp: the temporary server of initdb listens on the unix socket only, and stops right after.
check_init_db() {
  sudo docker exec dblab_pg_iso_init psql -h 127.0.0.1 -U postgres -c 'select 1' >/dev/null 2>&1
}

for _ in {1..300}; do
  check_init_db && break || sleep 1
done
check_init_db || { echo "ERROR: seed Postgres never became ready" >&2; exit 1; }

sudo docker restart dblab_pg_iso_init
for _ in {1..300}; do
  check_init_db && break || sleep 1
done
check_init_db || { echo "ERROR: seed Postgres never became ready after restart" >&2; exit 1; }

sudo docker exec dblab_pg_iso_init psql -U postgres -d postgres -v ON_ERROR_STOP=1 \
  -c "create table public.customers (id int primary key, email text); insert into public.customers values (1, 'alice@example.com');"
sudo docker stop dblab_pg_iso_init
sudo docker rm dblab_pg_iso_init

configDir="$HOME/.dblab/engine/configs"
metaDir="$HOME/.dblab/engine/meta"
logsDir="$HOME/.dblab/engine/logs"
mkdir -p "${configDir}" "${metaDir}" "${logsDir}"
cp "${DIR}/../configs/config.example.logical_generic.yml" "${configDir}/server.yml"

# shellcheck disable=SC2016
yq eval -i '
  .global.debug = true |
  .platform.enableTelemetry = false |
  .embeddedUI.enabled = false |
  .server.port = env(DLE_SERVER_PORT) |
  .server.verificationToken = "${DBLAB_VERIFICATION_TOKEN}" |
  .provision.portPool.from = env(DLE_PORT_POOL_FROM) |
  .provision.portPool.to = env(DLE_PORT_POOL_TO) |
  .poolManager.mountDir = env(DLE_TEST_MOUNT_DIR) |
  del(.retrieval.jobs[] | select(. == "logicalDump")) |
  del(.retrieval.jobs[] | select(. == "logicalRestore")) |
  .databaseContainer.dockerImage = "registry.gitlab.com/postgres-ai/custom-images/extended-postgres:" + strenv(POSTGRES_VERSION)
' "${configDir}/server.yml"

### Step 3. Start DBLab 5 server
sudo docker rm -f "${DLE_SERVER_NAME}" || true
sudo docker run \
  --name "${DLE_SERVER_NAME}" \
  --label dblab_control \
  --label dblab_test \
  --privileged \
  --publish "${DLE_SERVER_PORT}:${DLE_SERVER_PORT}" \
  --volume /var/run/docker.sock:/var/run/docker.sock \
  --volume "${DLE_TEST_MOUNT_DIR}:${DLE_TEST_MOUNT_DIR}/:rshared" \
  --volume "${configDir}:/home/dblab/configs" \
  --volume "${metaDir}:/home/dblab/meta" \
  --volume "${logsDir}:/home/dblab/logs" \
  --env "DBLAB_VERIFICATION_TOKEN=${VERIFICATION_TOKEN}" \
  --detach \
  "${IMAGE2TEST}"

sudo docker logs --follow "${DLE_SERVER_NAME}" 2>&1 | sed 's/^/[CONTAINER] /' &
LOG_FOLLOWER_PID=$!

BASE_URL="http://localhost:${DLE_SERVER_PORT}"

wait_dle_ready() {
  for _ in {1..180}; do
    local st
    st=$(curl -fsS -H "Verification-Token: ${VERIFICATION_TOKEN}" "${BASE_URL}/status" 2>/dev/null | jq -r '.retrieving.status // empty' || true)
    [[ "${st}" == "finished" ]] && return 0
    sleep 1
  done
  echo "ERROR: DBLab server did not reach finished state" >&2
  return 1
}

wait_clone_ok() {
  local cid="$1"
  for _ in {1..90}; do
    local code
    code=$(curl -fsS -H "Verification-Token: ${VERIFICATION_TOKEN}" "${BASE_URL}/clone/${cid}" 2>/dev/null | jq -r '.status.code // empty' || true)
    [[ "${code}" == "OK" ]] && return 0
    sleep 1
  done
  echo "ERROR: clone ${cid} did not reach OK" >&2
  return 1
}

assert_clone_only_internal_networks() {
  local cid="$1"
  local nets
  nets=$(sudo docker inspect -f '{{range $k, $v := .NetworkSettings.Networks}}{{$k}} {{end}}' "${cid}")
  [[ -n "${nets// /}" ]] || { echo "ERROR: clone ${cid} has no networks attached" >&2; exit 1; }
  for net in ${nets}; do
    local is_internal
    is_internal=$(sudo docker network inspect -f '{{.Internal}}' "${net}")
    if [[ "${is_internal}" != "true" ]]; then
      echo "ERROR: clone ${cid} is still attached to non-internal network ${net} (Internal=${is_internal})!" >&2
      exit 1
    fi
  done
  echo "VERIFIED: clone ${cid} attached only to internal=true networks: ${nets}"
}

wait_dle_ready

### Step 4. Create clone and attach it to non-internal Docker `bridge` network
curl -fsS -X POST -H "Verification-Token: ${VERIFICATION_TOKEN}" -H "Content-Type: application/json" \
  -d "{\"id\":\"${CLONE_ID}\",\"db\":{\"username\":\"${CLONE_USER}\",\"password\":\"${CLONE_PASS}\"}}" \
  "${BASE_URL}/clone" >/dev/null
wait_clone_ok "${CLONE_ID}"

# Ensure the clone has an external (non-internal) network attached before isolation is enabled.
sudo docker network connect bridge "${CLONE_ID}" 2>/dev/null || true
PRE_NETS=$(sudo docker inspect -f '{{range $k, $v := .NetworkSettings.Networks}}{{$k}} {{end}}' "${CLONE_ID}")
[[ " ${PRE_NETS} " == *" bridge "* ]] || { echo "ERROR: failed to attach bridge before test: ${PRE_NETS}" >&2; exit 1; }

clone_reaches_outside() {
  sudo docker exec "${CLONE_ID}" bash -c 'timeout 3 bash -c "</dev/tcp/1.1.1.1/80"' >/dev/null 2>&1
}

# positive control: the probe must succeed now, or its failure after isolation proves nothing.
clone_reaches_outside || { echo "ERROR: clone cannot reach 1.1.1.1:80 before isolation, so egress cannot be tested" >&2; exit 1; }

### Step 5. Enable piiIsolated=true (profile=db) and prove external network detach + zero egress
STACK_RESP=$(curl_expect_2xx -X POST -H "Verification-Token: ${VERIFICATION_TOKEN}" -H "Content-Type: application/json" \
  -d '{"profile":"db","piiIsolated":true}' \
  "${BASE_URL}/supabase/branch/${CLONE_ID}/stack")

[[ "$(echo "${STACK_RESP}" | jq -r '.networkIsolated')" == "true" ]] || { echo "ERROR: expected networkIsolated=true: ${STACK_RESP}" >&2; exit 1; }
PII_NET=$(echo "${STACK_RESP}" | jq -r '.internalNetwork // empty')
[[ -n "${PII_NET}" ]] || { echo "ERROR: missing internalNetwork in stack response: ${STACK_RESP}" >&2; exit 1; }

assert_clone_only_internal_networks "${CLONE_ID}"

# Confirm isolation state is persisted on disk inside the engine container (either under
# /var/lib/dblab when present or in the user cache fallback /root/.cache/dblab).
sudo docker exec "${DLE_SERVER_NAME}" sh -c \
  'test -f /var/lib/dblab/supabase-kong/pii-isolation-state.json || test -f "${HOME:-/root}/.cache/dblab/supabase-kong/pii-isolation-state.json"' \
  || { echo "ERROR: pii-isolation-state.json not persisted in engine container" >&2; exit 1; }

# Verify real zero egress: external TCP connection attempt from inside clone container must fail.
if clone_reaches_outside; then
  echo "ERROR: piiIsolated clone container was able to reach 1.1.1.1:80!" >&2
  exit 1
fi
echo "PASS: piiIsolated clone detached bridge and blocked external egress"

### Step 6. Prove isolation survives checkpoint rewind
curl_expect_2xx -X POST -H "Verification-Token: ${VERIFICATION_TOKEN}" -H "Content-Type: application/json" \
  -d '{"name":"cp-iso"}' \
  "${BASE_URL}/clone/${CLONE_ID}/checkpoint" >/dev/null

sudo docker exec "${CLONE_ID}" sh -c 'psql -h "$PG_UNIX_SOCKET_DIR" -p "$PG_SERVER_PORT" -U postgres -d postgres -c "delete from public.customers;"' >/dev/null

curl_expect_2xx -X POST -H "Verification-Token: ${VERIFICATION_TOKEN}" \
  "${BASE_URL}/clone/${CLONE_ID}/checkpoint/cp-iso/rewind" >/dev/null
wait_clone_ok "${CLONE_ID}"

assert_clone_only_internal_networks "${CLONE_ID}"
ROWS_AFTER_REWIND=$(sudo docker exec "${CLONE_ID}" sh -c 'psql -h "$PG_UNIX_SOCKET_DIR" -p "$PG_SERVER_PORT" -U postgres -d postgres -tAc "select count(*) from public.customers;"')
[[ "${ROWS_AFTER_REWIND}" == "1" ]] || { echo "ERROR: expected 1 row after rewind, got ${ROWS_AFTER_REWIND}" >&2; exit 1; }
echo "PASS: piiIsolated survived checkpoint rewind"

### Step 7. Prove isolation survives clone reset
curl_expect_2xx -X POST -H "Verification-Token: ${VERIFICATION_TOKEN}" -H "Content-Type: application/json" \
  -d '{}' \
  "${BASE_URL}/clone/${CLONE_ID}/reset" >/dev/null
wait_clone_ok "${CLONE_ID}"

assert_clone_only_internal_networks "${CLONE_ID}"
echo "PASS: piiIsolated survived clone reset"

### Step 8. Prove persisted isolation state survives dblab-server restart (including post-restart reset) and cleans up on DELETE
stop_log_follower
sudo docker restart "${DLE_SERVER_NAME}"
sudo docker logs --follow "${DLE_SERVER_NAME}" 2>&1 | sed 's/^/[CONTAINER] /' &
LOG_FOLLOWER_PID=$!

wait_dle_ready
assert_clone_only_internal_networks "${CLONE_ID}"

# Reset clone AFTER engine restart to prove persisted pii-isolation-state.json reloads on demand and re-isolates the recreated container.
curl_expect_2xx -X POST -H "Verification-Token: ${VERIFICATION_TOKEN}" -H "Content-Type: application/json" \
  -d '{}' \
  "${BASE_URL}/clone/${CLONE_ID}/reset" >/dev/null
wait_clone_ok "${CLONE_ID}"
assert_clone_only_internal_networks "${CLONE_ID}"

curl_expect_2xx -X DELETE -H "Verification-Token: ${VERIFICATION_TOKEN}" \
  "${BASE_URL}/supabase/branch/${CLONE_ID}/stack" >/dev/null

if sudo docker network inspect "${PII_NET}" >/dev/null 2>&1; then
  echo "ERROR: isolated network ${PII_NET} was not removed on DELETE /supabase/branch/${CLONE_ID}/stack" >&2
  exit 1
fi
echo "PASS: persisted isolation survived engine restart + post-restart reset and cleaned up internal network on DELETE"

curl -fsS -X DELETE -H "Verification-Token: ${VERIFICATION_TOKEN}" "${BASE_URL}/clone/${CLONE_ID}" >/dev/null || true

report_supabase_iso_test "executed"
echo "ALL V5 SUPABASE PII ISOLATION E2E CHECKS PASSED!"
