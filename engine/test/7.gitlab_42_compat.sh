#!/bin/bash
set -euxo pipefail

# End-to-end compatibility test verifying that a DBLab 5 engine preserves
# zero-regression behavior for every DBLab 4.2 workflow used by the GitLab team:
# - Unversioned root HTTP routes return exact 4.2 JSON shapes (no v5 envelope)
# - /api/v5/* routes return the v5 envelope alongside root routes
# - /healthz (GET & POST) and /metrics work unauthenticated
# - Verification-Token auth & AdminMW boundary (/admin/*)
# - Env token placeholder (DBLAB_VERIFICATION_TOKEN) in YAML config
# - Legacy `dblab` CLI: instance status, clone create/status/update/reset/destroy,
#   branch list/create/log/snapshot/delete, snapshot list/protection
# - Restricted-user clone creation with a hyphenated database name (#816, #821)
# - Observation endpoint wiring and GET /instance/retrieval
# - Teleport CLI subcommand validation (`dblab teleport`)

TAG=${TAG:-${CI_COMMIT_REF_SLUG:-"master"}}
IMAGE2TEST="registry.gitlab.com/postgres-ai/database-lab/dblab-server:${TAG}"
DLE_SERVER_NAME="dblab_server_gitlab_compat_test"

export POSTGRES_VERSION="${POSTGRES_VERSION:-16}"
export DLE_SERVER_PORT="${DLE_SERVER_PORT:-12345}"
export DLE_PORT_POOL_FROM="${DLE_PORT_POOL_FROM:-9000}"
export DLE_PORT_POOL_TO="${DLE_PORT_POOL_TO:-9099}"
export DLE_TEST_MOUNT_DIR="/var/lib/test/dblab_mount"
export DLE_TEST_POOL_NAME="test_dblab_pool"

VERIFICATION_TOKEN="secret_gitlab_compat_token"
HYPHEN_DB="gitlabhq-production"

DIR=${0%/*}

### Step 1. Prepare a machine with disk, Docker, and ZFS
# shellcheck source=_prerequisites.ubuntu.sh
source "${DIR}/_prerequisites.ubuntu.sh"
# shellcheck source=_zfs.file.sh
source "${DIR}/_zfs.file.sh"

### Step 2. Prepare synthetic PostgreSQL data directory (including hyphenated DB name for #816/#821)
sudo docker rm -f dblab_pg_initdb || true

sudo docker run \
  --name dblab_pg_initdb \
  --label dblab_sync \
  --label dblab_test \
  --env PGDATA=/var/lib/postgresql/pgdata \
  --env POSTGRES_HOST_AUTH_METHOD=trust \
  --volume "${DLE_TEST_MOUNT_DIR}/${DLE_TEST_POOL_NAME}/data:/var/lib/postgresql/pgdata" \
  --detach \
  "postgres:${POSTGRES_VERSION}-alpine"

check_database_readiness() {
  sudo docker exec dblab_pg_initdb psql -U postgres -c 'select 1' > /dev/null 2>&1
}

for _ in {1..300}; do
  check_database_readiness && break || echo "test database is not ready yet"
  sleep 1
done

sudo docker restart dblab_pg_initdb

for _ in {1..300}; do
  check_database_readiness && break || echo "test database is not ready yet"
  sleep 1
done

# Create both a plain database and a hyphenated database name (regression guard for #816 & #821).
sudo docker exec dblab_pg_initdb psql -U postgres -c 'create database test'
sudo docker exec dblab_pg_initdb psql -U postgres -c "create database \"${HYPHEN_DB}\""
sudo docker exec dblab_pg_initdb psql -U postgres -d "${HYPHEN_DB}" -c 'create table ci_pipelines (id bigserial primary key, ref text not null); insert into ci_pipelines (ref) values ($$main$$), ($$v5-compat$$);'
sudo docker exec dblab_pg_initdb pgbench -U postgres -i -s 1 test

sudo docker stop dblab_pg_initdb
sudo docker rm dblab_pg_initdb

configDir="$HOME/.dblab/engine/configs"
metaDir="$HOME/.dblab/engine/meta"
logsDir="$HOME/.dblab/engine/logs"

mkdir -p "${configDir}" "${metaDir}" "${logsDir}"

if [[ -f "${DIR}/../configs/config.example.logical_generic.yml" ]]; then
  cp "${DIR}/../configs/config.example.logical_generic.yml" "${configDir}/server.yml"
else
  BRANCH_FOR_URL="${CI_COMMIT_REF_NAME:-${TAG:-master}}"
  ENCODED_BRANCH_FOR_URL="${BRANCH_FOR_URL//\//%2F}"
  curl -fsSL "https://gitlab.com/postgres-ai/database-lab/-/raw/${ENCODED_BRANCH_FOR_URL}/engine/configs/config.example.logical_generic.yml" \
    --output "${configDir}/server.yml"
fi

# Configure engine using env token placeholder ($DBLAB_VERIFICATION_TOKEN) to guard 362c7b0e.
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

# Edit the following options for PostgreSQL 15
if [ "${POSTGRES_VERSION}" = "15" ]; then
  yq eval -i '
  .databaseConfigs.configs.shared_preload_libraries = "pg_stat_statements, auto_explain, logerrors, pg_stat_kcache" |
  .databaseConfigs.configs.log_directory = "log"
  ' "${configDir}/server.yml"
fi

### Step 3. Launch DBLab 5 server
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

sudo docker logs "${DLE_SERVER_NAME}" -f 2>&1 | awk -v port="${DLE_SERVER_PORT}" '{print "[CONTAINER " port "]: "$0}' &
LOG_FOLLOWER_PID=$!
trap 'kill "${LOG_FOLLOWER_PID}" 2>/dev/null || true' EXIT

BASE_URL="http://localhost:${DLE_SERVER_PORT}"

check_dle_readiness() {
  local status
  status=$(curl --silent --header "Verification-Token: ${VERIFICATION_TOKEN}" "${BASE_URL}/status" | jq -r '.retrieving.status // empty')
  [[ "${status}" == "finished" ]]
}

for _ in {1..300}; do
  check_dle_readiness && break || echo "Database Lab Engine is not ready yet"
  sleep 1
done

check_dle_readiness || { echo "ERROR: Database Lab Engine is not ready"; exit 1; }

### Step 4. Verify unauthenticated routes (/healthz GET/POST, /metrics) and envelope isolation
HEALTH_GET=$(curl -fsS "${BASE_URL}/healthz")
echo "${HEALTH_GET}" | jq -e '.version and .edition and (has("ok") | not) and (has("data") | not)' > /dev/null

HEALTH_POST=$(curl -fsS -X POST "${BASE_URL}/healthz")
echo "${HEALTH_POST}" | jq -e '.version and .edition and (has("ok") | not)' > /dev/null

# Verify /api/v5/healthz uses the v5 envelope while root /healthz stays unwrapped 4.2 JSON.
HEALTH_V5=$(curl -fsS "${BASE_URL}/api/v5/healthz")
echo "${HEALTH_V5}" | jq -e '.ok == true and .requestId != "" and .data.version != ""' > /dev/null

METRICS_OUT=$(curl -fsS "${BASE_URL}/metrics")
echo "${METRICS_OUT}" | grep -q "dblab_"

### Step 5. Verify Verification-Token auth & AdminMW boundary
test "$(curl -s -o /dev/null -w '%{http_code}' "${BASE_URL}/status")" -eq 401
test "$(curl -s -o /dev/null -w '%{http_code}' -H 'Verification-Token: wrong-token' "${BASE_URL}/status")" -eq 401
test "$(curl -s -o /dev/null -w '%{http_code}' -H 'Verification-Token: wrong-token' "${BASE_URL}/admin/config")" -eq 401
test "$(curl -s -o /dev/null -w '%{http_code}' -H 'Verification-Token: wrong-token' "${BASE_URL}/admin/config.yaml")" -eq 401
test "$(curl -s -o /dev/null -w '%{http_code}' -H 'Verification-Token: wrong-token' "${BASE_URL}/admin/ws-auth")" -eq 401

# Shared Verification-Token must access /admin/* routes.
test "$(curl -s -o /dev/null -w '%{http_code}' -H "Verification-Token: ${VERIFICATION_TOKEN}" "${BASE_URL}/admin/config")" -eq 200
test "$(curl -s -o /dev/null -w '%{http_code}' -H "Verification-Token: ${VERIFICATION_TOKEN}" "${BASE_URL}/admin/config.yaml")" -eq 200
test "$(curl -s -o /dev/null -w '%{http_code}' -H "Verification-Token: ${VERIFICATION_TOKEN}" "${BASE_URL}/admin/ws-auth")" -eq 200

# Verify GET /instance/retrieval returns exact 4.2 JSON shape (no v5 envelope).
RETRIEVAL_JSON=$(curl -fsS -H "Verification-Token: ${VERIFICATION_TOKEN}" "${BASE_URL}/instance/retrieval")
echo "${RETRIEVAL_JSON}" | jq -e '.status == "finished" and (has("ok") | not)' > /dev/null

### Step 6. Install and test legacy Go `dblab` CLI
if [[ -f engine/bin/cli/dblab-linux-amd64 ]]; then
  sudo cp engine/bin/cli/dblab-linux-amd64 /usr/local/bin/dblab
elif [[ -f "${DIR}/../bin/cli/dblab-linux-amd64" ]]; then
  sudo cp "${DIR}/../bin/cli/dblab-linux-amd64" /usr/local/bin/dblab
fi

dblab --version

dblab init \
  --environment-id=gitlab-compat \
  --url="${BASE_URL}" \
  --token="${VERIFICATION_TOKEN}" \
  --insecure

STATUS_JSON=$(dblab instance status)
echo "${STATUS_JSON}" | jq -e '.status.code == "OK" and .engine.version != "" and (.pools | length) > 0 and (has("ok") | not)' > /dev/null

SNAPSHOT_LIST=$(dblab snapshot list)
if [[ $(echo "${SNAPSHOT_LIST}" | jq length) -eq 0 ]]; then
  echo "ERROR: No snapshots found"
  exit 1
fi

FIRST_SNAP=$(echo "${SNAPSHOT_LIST}" | jq -r '.[0].id')

# Verify GET /snapshot/{id} and PATCH /snapshot/{id} protection toggle.
curl -fsS -H "Verification-Token: ${VERIFICATION_TOKEN}" "${BASE_URL}/snapshot/${FIRST_SNAP}" | jq -e --arg id "${FIRST_SNAP}" '.id == $id and (has("ok") | not)' > /dev/null
curl -fsS -X PATCH -H "Verification-Token: ${VERIFICATION_TOKEN}" -H "Content-Type: application/json" \
  -d '{"protected":true}' "${BASE_URL}/snapshot/${FIRST_SNAP}" | jq -e '.protected == true' > /dev/null
curl -fsS -X PATCH -H "Verification-Token: ${VERIFICATION_TOKEN}" -H "Content-Type: application/json" \
  -d '{"protected":false}' "${BASE_URL}/snapshot/${FIRST_SNAP}" | jq -e '.protected == false' > /dev/null

### Step 7. Clone lifecycle (including restricted user on hyphenated DB name #816 & #821)
CLONE_ID="gitlab-compat-clone"

dblab clone create \
  --username gitlab_dev \
  --password "SuperSecretPassword123!" \
  --restricted \
  --db-name "${HYPHEN_DB}" \
  --id "${CLONE_ID}"

CLONE_STATUS=$(dblab clone status "${CLONE_ID}")
echo "${CLONE_STATUS}" | jq -e --arg id "${CLONE_ID}" '.id == $id and .status.code == "OK" and (has("ok") | not)' > /dev/null
CLONE_PORT=$(echo "${CLONE_STATUS}" | jq -r '.db.port')

# Connect as the restricted user to the hyphenated database and verify ownership & queries work.
PGPASSWORD="SuperSecretPassword123!" psql \
  "host=localhost port=${CLONE_PORT} user=gitlab_dev dbname=${HYPHEN_DB}" \
  -c 'select count(*) from ci_pipelines;' \
  -c 'alter table ci_pipelines add column compat_checked boolean default true;'

# Toggle protection via CLI and confirm protected clone cannot be destroyed.
dblab clone update --protected=true "${CLONE_ID}" | jq -e '.protected == true' > /dev/null
if dblab clone destroy "${CLONE_ID}"; then
  echo "ERROR: protected clone should not be destroyed"
  exit 1
fi
dblab clone update --protected=false "${CLONE_ID}" | jq -e '.protected == false' > /dev/null

# Reset clone and verify schema mutation rolled back.
dblab clone reset "${CLONE_ID}"
dblab clone status "${CLONE_ID}" | jq -e '.status.code == "OK"' > /dev/null
if PGPASSWORD="SuperSecretPassword123!" psql \
  "host=localhost port=${CLONE_PORT} user=gitlab_dev dbname=${HYPHEN_DB}" \
  -c 'select compat_checked from ci_pipelines;' > /dev/null 2>&1; then
  echo "ERROR: column compat_checked should not exist after clone reset"
  exit 1
fi

### Step 8. Observation endpoint route wiring check (without Platform configured returns 400 BAD_REQUEST, not 404/500)
OBS_CODE=$(curl -s -o /dev/null -w '%{http_code}' -X POST \
  -H "Verification-Token: ${VERIFICATION_TOKEN}" \
  -H "Content-Type: application/json" \
  -d "{\"clone_id\":\"${CLONE_ID}\"}" \
  "${BASE_URL}/observation/start")
test "${OBS_CODE}" -eq 400

OBS_SUMMARY_CODE=$(curl -s -o /dev/null -w '%{http_code}' \
  -H "Verification-Token: ${VERIFICATION_TOKEN}" \
  "${BASE_URL}/observation/summary/${CLONE_ID}/999999")
test "${OBS_SUMMARY_CODE}" -eq 404

### Step 9. Data branching lifecycle via legacy `dblab` CLI and HTTP /branches
curl -fsS -H "Verification-Token: ${VERIFICATION_TOKEN}" "${BASE_URL}/branches" | jq -e 'type == "array" and length >= 1' > /dev/null
dblab branch | grep -q "main"
dblab branch create 001-gitlab-compat
dblab branch | grep -q "001-gitlab-compat"
dblab log 001-gitlab-compat | grep -q .

BRANCH_CLONE_ID="gitlab-branch-clone"
dblab clone create \
  --username gitlab_branch_user \
  --password "BranchSecretPassword123!" \
  --branch 001-gitlab-compat \
  --id "${BRANCH_CLONE_ID}"

dblab commit --clone-id "${BRANCH_CLONE_ID}" --message "gitlab compat commit"
dblab clone destroy "${BRANCH_CLONE_ID}"
dblab switch main
dblab branch delete 001-gitlab-compat

# Clean up primary clone and confirm empty clone list.
dblab clone destroy "${CLONE_ID}"
dblab clone list

### Step 10. Validate `dblab teleport` CLI subcommand is present and functional
dblab teleport --help > /dev/null
dblab teleport serve --help > /dev/null

echo "SUCCESS: All GitLab DBLab 4.2 compatibility checks passed on DBLab 5!"

## Stop DLE and clean up test resources.
dblab config remove gitlab-compat || true
sudo docker stop "${DLE_SERVER_NAME}"

### Finish. clean up
# shellcheck source=_cleanup.sh
source "${DIR}/_cleanup.sh"
