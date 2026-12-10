#!/bin/bash
set -euxo pipefail

# End-to-end acceptance test for DBLab 5 ZFS pull/push safety, native OpenZFS resume tokens,
# POST /pull/abort-receive, dle:received postgresql.auto.conf stripping, and governance checks
# on real file-backed OpenZFS, Docker, and PostgreSQL.

TAG=${TAG:-${CI_COMMIT_REF_SLUG:-"master"}}
IMAGE2TEST="registry.gitlab.com/postgres-ai/database-lab/dblab-server:${TAG}"
DLE_SERVER_NAME="dblab_server_v5_pull_test"

export POSTGRES_VERSION="${POSTGRES_VERSION:-18}"
export PULL_TEST_PG_IMAGE="registry.gitlab.com/postgres-ai/custom-images/extended-postgres:${POSTGRES_VERSION}"
export DLE_SERVER_PORT="${DLE_SERVER_PORT:-12346}"
export DLE_PORT_POOL_FROM="${DLE_PORT_POOL_FROM:-9100}"
export DLE_PORT_POOL_TO="${DLE_PORT_POOL_TO:-9199}"
export DLE_TEST_MOUNT_DIR="/var/lib/test/dblab_mount"
export DLE_TEST_POOL_NAME="test_dblab_pool"

PULL_SRC_POOL="test_dblab_pull_src"
PULL_SRC_MOUNT="/var/lib/test/dblab_pull_src_mount"
PULL_SRC_FILE="$(pwd)/zfs_pull_src_file"
VERIFICATION_TOKEN="secret_v5_pull_token"
CLONE_USER="pull_user"
CLONE_PASS="PullPass!2026"
LOG_FOLLOWER_PID=""
STREAM_FILE=""

V5_PULL_PUSH_MAJORS="${V5_PULL_PUSH_MAJORS:-17 18}"
V5_PULL_PUSH_REQUIRED="${V5_PULL_PUSH_REQUIRED:-false}"

DIR=${0%/*}

report_pull_push_test() {
  echo "V5_PULL_PUSH_RESULT: $1 postgres=${POSTGRES_VERSION}"
}

if [[ " ${V5_PULL_PUSH_MAJORS} " != *" ${POSTGRES_VERSION} "* ]]; then
  report_pull_push_test "skipped-version-not-supported"
  echo "SKIP: v5 pull/push E2E is exercised on PostgreSQL ${V5_PULL_PUSH_MAJORS} only"

  if [[ "${V5_PULL_PUSH_REQUIRED}" == "true" ]]; then
    echo "ERROR: this job is expected to run v5 pull/push E2E on PostgreSQL ${POSTGRES_VERSION}" >&2
    exit 1
  fi

  exit 0
fi

cleanup() {
  local rc=$?
  if [[ -n "${LOG_FOLLOWER_PID}" ]]; then
    kill "${LOG_FOLLOWER_PID}" 2>/dev/null || true
    LOG_FOLLOWER_PID=""
  fi
  if [[ "${rc}" -ne 0 ]]; then
    echo "=== DBLab container tail on failure (exit=${rc}) ===" >&2
    sudo docker logs --tail 80 "${DLE_SERVER_NAME}" 2>&1 || true
  fi
  if [[ -n "${STREAM_FILE}" ]]; then
    rm -f "${STREAM_FILE}"
  fi
  sudo docker rm -f "${DLE_SERVER_NAME}" dblab_pg_pull_init 2>/dev/null || true
  sudo zpool destroy -f "${PULL_SRC_POOL}" 2>/dev/null || true
  sudo rm -rf "${PULL_SRC_MOUNT}" "${PULL_SRC_FILE}" 2>/dev/null || true
}
trap cleanup EXIT

# Helper: run curl and fail with the full HTTP status and response body on non-2xx.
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

### Step 1. Prepare host with Docker and file-backed target ZFS pool
# shellcheck source=_prerequisites.ubuntu.sh
source "${DIR}/_prerequisites.ubuntu.sh"
# shellcheck source=_zfs.file.sh
source "${DIR}/_zfs.file.sh"

### Step 2. Seed local target pool with a Postgres data directory and a local postgresql.auto.conf
sudo docker rm -f dblab_pg_pull_init || true

sudo docker run \
  --name dblab_pg_pull_init \
  --label dblab_sync \
  --label dblab_test \
  --env PGDATA=/var/lib/postgresql/pgdata \
  --env POSTGRES_HOST_AUTH_METHOD=trust \
  --env "POSTGRES_INITDB_ARGS=--locale=C --encoding=UTF8" \
  --volume "${DLE_TEST_MOUNT_DIR}/${DLE_TEST_POOL_NAME}/data:/var/lib/postgresql/pgdata" \
  --detach \
  "postgres:${POSTGRES_VERSION}-alpine"

# probe over tcp: the temporary server of initdb listens on the unix socket only, and stops right after.
check_init_db() {
  sudo docker exec dblab_pg_pull_init psql -h 127.0.0.1 -U postgres -c 'select 1' >/dev/null 2>&1
}

for _ in {1..300}; do
  check_init_db && break || sleep 1
done
check_init_db || { echo "ERROR: seed Postgres never became ready" >&2; exit 1; }

# Restart once so initdb's temporary server has fully exited before running SQL (matches 8.v5_migration_loop.sh).
sudo docker restart dblab_pg_pull_init
for _ in {1..300}; do
  check_init_db && break || sleep 1
done
check_init_db || { echo "ERROR: seed Postgres never became ready after restart" >&2; exit 1; }

sudo docker exec -i dblab_pg_pull_init psql -U postgres -d postgres -v ON_ERROR_STOP=1 <<'SQL'
alter system set work_mem = '17MB';
create table public.pull_items (id int primary key, origin text not null);
insert into public.pull_items values (1, 'local-seed');
SQL

sudo docker stop dblab_pg_pull_init
sudo docker rm dblab_pg_pull_init

# The engine runs on Alpine, so use the libc of the image that opens the cloned PGDATA.
GLIBC_INFO=$(sudo docker run --rm --entrypoint getconf "${PULL_TEST_PG_IMAGE}" GNU_LIBC_VERSION)
if [[ ! "${GLIBC_INFO}" =~ ^glibc[[:space:]]([0-9]+\.[0-9]+)$ ]]; then
  echo "ERROR: unexpected libc version from ${PULL_TEST_PG_IMAGE}: ${GLIBC_INFO}" >&2
  exit 1
fi
export PULL_TEST_GLIBC_VERSION="${BASH_REMATCH[1]}"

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
  .server.pull.glibcVersion = strenv(PULL_TEST_GLIBC_VERSION) |
  .server.verificationToken = "${DBLAB_VERIFICATION_TOKEN}" |
  .provision.portPool.from = env(DLE_PORT_POOL_FROM) |
  .provision.portPool.to = env(DLE_PORT_POOL_TO) |
  .poolManager.mountDir = env(DLE_TEST_MOUNT_DIR) |
  del(.retrieval.jobs[] | select(. == "logicalDump")) |
  del(.retrieval.jobs[] | select(. == "logicalRestore")) |
  .databaseContainer.dockerImage = strenv(PULL_TEST_PG_IMAGE)
' "${configDir}/server.yml"

### Step 3. Start DBLab 5 server and wait for initial local snapshot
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

for _ in {1..180}; do
  st=$(curl -fsS -H "Verification-Token: ${VERIFICATION_TOKEN}" "${BASE_URL}/status" 2>/dev/null | jq -r '.retrieving.status // empty' || true)
  [[ "${st}" == "finished" ]] && break
  sleep 1
done
[[ "${st:-}" == "finished" ]] || { echo "ERROR: DBLab server did not reach finished state" >&2; exit 1; }

### Step 4. Verify GET /pull/manifest/main and GET /pull/stream on live pool
MANIFEST=$(curl -fsS -H "Verification-Token: ${VERIFICATION_TOKEN}" "${BASE_URL}/pull/manifest/main")
SRC_ARCH=$(echo "${MANIFEST}" | jq -r '.arch')
SRC_PG_MAJOR=$(echo "${MANIFEST}" | jq -r '.pg_major')
SRC_GLIBC=$(echo "${MANIFEST}" | jq -r '.glibc_version')
SRC_COLLATION=$(echo "${MANIFEST}" | jq -r '.collation_version')
SRC_ZFS_FEATURES=$(echo "${MANIFEST}" | jq -r '(.zfs_features // []) | join(",")')
LOCAL_SNAP_ID=$(echo "${MANIFEST}" | jq -r '.snapshot_name')
LOCAL_GUID=$(echo "${MANIFEST}" | jq -r '.guid')

[[ -n "${LOCAL_GUID}" && "${LOCAL_GUID}" != "null" ]] || { echo "ERROR: manifest missing guid: ${MANIFEST}" >&2; exit 1; }
[[ "${SRC_PG_MAJOR}" == "${POSTGRES_VERSION}" ]] || { echo "ERROR: unexpected pg_major ${SRC_PG_MAJOR}" >&2; exit 1; }

[[ "${SRC_GLIBC}" == "${PULL_TEST_GLIBC_VERSION}" ]] || { echo "ERROR: unexpected glibc in manifest: ${MANIFEST}" >&2; exit 1; }

STREAM_FILE=$(mktemp)
STREAM_STATUS=$(curl -sS -o "${STREAM_FILE}" -w "%{http_code}" -H "Verification-Token: ${VERIFICATION_TOKEN}" \
  -H "X-DLE-Arch: ${SRC_ARCH}" \
  -H "X-DLE-PG-Major: ${SRC_PG_MAJOR}" \
  -H "X-DLE-Glibc-Version: ${SRC_GLIBC}" \
  -H "X-DLE-Collation-Version: ${SRC_COLLATION}" \
  -H "X-DLE-ZFS-Features: ${SRC_ZFS_FEATURES}" \
  "${BASE_URL}/pull/stream?branch=main")
if [[ "${STREAM_STATUS}" != "200" ]]; then
  echo "ERROR: GET /pull/stream returned HTTP ${STREAM_STATUS}: $(head -c 4096 "${STREAM_FILE}")" >&2
  exit 1
fi
STREAM_BYTES=$(wc -c < "${STREAM_FILE}")
(( STREAM_BYTES > 1024 )) || { echo "ERROR: /pull/stream returned only ${STREAM_BYTES} bytes" >&2; exit 1; }
echo "PASS: GET /pull/manifest/main (guid=${LOCAL_GUID}) and GET /pull/stream (${STREAM_BYTES} bytes)"

### Step 5. Create a second file-backed ZFS source pool with a remote postgresql.auto.conf (work_mem = '13MB')
sudo zpool destroy -f "${PULL_SRC_POOL}" 2>/dev/null || true
sudo rm -rf "${PULL_SRC_MOUNT}" "${PULL_SRC_FILE}"
sudo mkdir -p "${PULL_SRC_MOUNT}"
truncate -s 768M "${PULL_SRC_FILE}"
sudo zpool create -f -m "${PULL_SRC_MOUNT}" "${PULL_SRC_POOL}" "${PULL_SRC_FILE}"
sudo zfs create "${PULL_SRC_POOL}/dataset_1"
sudo cp -a "${DLE_TEST_MOUNT_DIR}/${DLE_TEST_POOL_NAME}/data" "${PULL_SRC_MOUNT}/dataset_1/data"

# Plant a distinct remote postgresql.auto.conf to prove dle:received strips it on clone creation.
printf "work_mem = '13MB'\n" | sudo tee "${PULL_SRC_MOUNT}/dataset_1/data/postgresql.auto.conf" >/dev/null
# Add a 6 MB random file so partial zfs receive reliably produces a native OpenZFS resume token.
sudo dd if=/dev/urandom of="${PULL_SRC_MOUNT}/dataset_1/data/pull_payload.bin" bs=1M count=6 status=none
sudo zfs snapshot "${PULL_SRC_POOL}/dataset_1@snap_1"

# an intermediate snapshot, so that the -I stream from snap_1 to snap_2 carries two streams.
printf "intermediate-marker\n" | sudo tee "${PULL_SRC_MOUNT}/dataset_1/data/pull_mid.marker" >/dev/null
sudo zfs snapshot "${PULL_SRC_POOL}/dataset_1@snap_mid"

printf "snap2-incremental-marker\n" | sudo tee "${PULL_SRC_MOUNT}/dataset_1/data/pull_snap2.marker" >/dev/null
sudo zfs snapshot "${PULL_SRC_POOL}/dataset_1@snap_2"

### Step 6. Governance trust check: self-declared X-DLE-Masked-Only header MUST be rejected (403)
POLICY_SHA="0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
curl -fsS -X PUT -H "Verification-Token: ${VERIFICATION_TOKEN}" -H "Content-Type: application/json" \
  -d "{\"requireMaskedForPull\":true,\"allowedMaskingShas\":[\"${POLICY_SHA}\"]}" \
  "${BASE_URL}/governance/policy" >/dev/null

DENIED_STATUS=$(sudo zfs send "${PULL_SRC_POOL}/dataset_1@snap_1" | \
  curl -sS -o /tmp/pull_denied.json -w "%{http_code}" -X POST \
  -H "Verification-Token: ${VERIFICATION_TOKEN}" \
  -H "Content-Type: application/octet-stream" \
  -H "X-DLE-Arch: ${SRC_ARCH}" \
  -H "X-DLE-PG-Major: ${SRC_PG_MAJOR}" \
  -H "X-DLE-Glibc-Version: ${SRC_GLIBC}" \
  -H "X-DLE-Collation-Version: ${SRC_COLLATION}" \
  -H "X-DLE-Masked-Only: true" \
  -H "X-DLE-Masking-Policy-SHA: sha256:${POLICY_SHA}" \
  -H "X-DLE-Snapshot-Name: ${PULL_SRC_POOL}/dataset_1@snap_1" \
  -H "X-DLE-Data-State-At: 20261128120000" \
  --data-binary @- \
  "${BASE_URL}/pull/receive?branch=pulled&target_dataset=${DLE_TEST_POOL_NAME}/received")

[[ "${DENIED_STATUS}" == "403" ]] || { echo "ERROR: expected 403 for untrusted masked push, got ${DENIED_STATUS}: $(cat /tmp/pull_denied.json)" >&2; exit 1; }
echo "PASS: requireMaskedForPull rejected self-declared X-DLE-Masked-Only inbound push with HTTP 403"

# Relax requireMaskedForPull for the live stream receive tests below.
curl -fsS -X PUT -H "Verification-Token: ${VERIFICATION_TOKEN}" -H "Content-Type: application/json" \
  -d '{"requireMaskedForPull":false}' \
  "${BASE_URL}/governance/policy" >/dev/null

### Step 7. Full + incremental POST /pull/receive with dle:received=true stamping
RECV1=$(sudo zfs send "${PULL_SRC_POOL}/dataset_1@snap_1" | \
  curl_expect_2xx -X POST \
  -H "Verification-Token: ${VERIFICATION_TOKEN}" \
  -H "Content-Type: application/octet-stream" \
  -H "X-DLE-Arch: ${SRC_ARCH}" \
  -H "X-DLE-PG-Major: ${SRC_PG_MAJOR}" \
  -H "X-DLE-Glibc-Version: ${SRC_GLIBC}" \
  -H "X-DLE-Collation-Version: ${SRC_COLLATION}" \
  -H "X-DLE-Snapshot-Name: ${PULL_SRC_POOL}/dataset_1@snap_1" \
  -H "X-DLE-Data-State-At: 20261128120001" \
  --data-binary @- \
  "${BASE_URL}/pull/receive?branch=pulled&target_dataset=${DLE_TEST_POOL_NAME}/received")

[[ "$(echo "${RECV1}" | jq -r '.snapshot')" == "${DLE_TEST_POOL_NAME}/received@snap_1" ]] || { echo "ERROR: unexpected full receive response: ${RECV1}" >&2; exit 1; }
[[ "$(sudo zfs get -H -o value dle:received "${DLE_TEST_POOL_NAME}/received@snap_1")" == "true" ]] || { echo "ERROR: dle:received not stamped on snap_1" >&2; exit 1; }

RECV2=$(sudo zfs send -I "${PULL_SRC_POOL}/dataset_1@snap_1" "${PULL_SRC_POOL}/dataset_1@snap_2" | \
  curl_expect_2xx -X POST \
  -H "Verification-Token: ${VERIFICATION_TOKEN}" \
  -H "Content-Type: application/octet-stream" \
  -H "X-DLE-Arch: ${SRC_ARCH}" \
  -H "X-DLE-PG-Major: ${SRC_PG_MAJOR}" \
  -H "X-DLE-Glibc-Version: ${SRC_GLIBC}" \
  -H "X-DLE-Collation-Version: ${SRC_COLLATION}" \
  -H "X-DLE-Snapshot-Name: ${PULL_SRC_POOL}/dataset_1@snap_2" \
  -H "X-DLE-Data-State-At: 20261128120002" \
  --data-binary @- \
  "${BASE_URL}/pull/receive?branch=pulled&target_dataset=${DLE_TEST_POOL_NAME}/received")

[[ "$(echo "${RECV2}" | jq -r '.snapshot')" == "${DLE_TEST_POOL_NAME}/received@snap_2" ]] || { echo "ERROR: unexpected incremental receive response: ${RECV2}" >&2; exit 1; }
[[ "$(sudo zfs get -H -o value dle:received "${DLE_TEST_POOL_NAME}/received@snap_2")" == "true" ]] || { echo "ERROR: dle:received not stamped on snap_2" >&2; exit 1; }
[[ "$(sudo zfs get -H -o value dle:received "${DLE_TEST_POOL_NAME}/received@snap_mid")" == "true" ]] || { echo "ERROR: intermediate snap_mid missing or not stamped" >&2; exit 1; }
echo "PASS: full + incremental (-I) POST /pull/receive succeeded and stamped dle:received=true"

### Step 8. Real OpenZFS native receive_resume_token resume + POST /pull/abort-receive (zfs receive -A)
set +o pipefail
sudo zfs send "${PULL_SRC_POOL}/dataset_1@snap_1" | head -c 1048576 | sudo zfs receive -s -u "${DLE_TEST_POOL_NAME}/partial_rx" || true
set -o pipefail

RESUME_TOK=$(sudo zfs get -H -o value receive_resume_token "${DLE_TEST_POOL_NAME}/partial_rx")
[[ "${RESUME_TOK}" == 1-* ]] || { echo "ERROR: expected native OpenZFS resume token starting with 1-, got: ${RESUME_TOK}" >&2; exit 1; }

RESUME_RESP=$(sudo zfs send -t "${RESUME_TOK}" | \
  curl_expect_2xx -X POST \
  -H "Verification-Token: ${VERIFICATION_TOKEN}" \
  -H "Content-Type: application/octet-stream" \
  -H "X-DLE-Arch: ${SRC_ARCH}" \
  -H "X-DLE-PG-Major: ${SRC_PG_MAJOR}" \
  -H "X-DLE-Glibc-Version: ${SRC_GLIBC}" \
  -H "X-DLE-Collation-Version: ${SRC_COLLATION}" \
  -H "X-DLE-Snapshot-Name: ${PULL_SRC_POOL}/dataset_1@snap_1" \
  -H "X-DLE-Data-State-At: 20261128120003" \
  --data-binary @- \
  "${BASE_URL}/pull/receive?branch=resumed&target_dataset=${DLE_TEST_POOL_NAME}/partial_rx&resume_token=${RESUME_TOK}")

[[ "$(echo "${RESUME_RESP}" | jq -r '.resumed')" == "true" ]] || { echo "ERROR: expected resumed=true: ${RESUME_RESP}" >&2; exit 1; }
[[ "$(sudo zfs get -H -o value receive_resume_token "${DLE_TEST_POOL_NAME}/partial_rx")" == "-" ]] || { echo "ERROR: resume token was not cleared after resume" >&2; exit 1; }
echo "PASS: native OpenZFS receive_resume_token decoded and resumed live across pools"

# Create a second partial receive and verify POST /pull/abort-receive clears it via zfs receive -A.
set +o pipefail
sudo zfs send "${PULL_SRC_POOL}/dataset_1@snap_1" | head -c 1048576 | sudo zfs receive -s -u "${DLE_TEST_POOL_NAME}/abort_rx" || true
set -o pipefail

ABORT_TOK=$(sudo zfs get -H -o value receive_resume_token "${DLE_TEST_POOL_NAME}/abort_rx")
[[ "${ABORT_TOK}" == 1-* ]] || { echo "ERROR: expected partial token on abort_rx, got: ${ABORT_TOK}" >&2; exit 1; }

ABORT_RESP=$(curl_expect_2xx -X POST \
  -H "Verification-Token: ${VERIFICATION_TOKEN}" \
  -H "Content-Type: application/json" \
  -d "{\"target_dataset\":\"${DLE_TEST_POOL_NAME}/abort_rx\"}" \
  "${BASE_URL}/pull/abort-receive")
[[ "$(echo "${ABORT_RESP}" | jq -r '.aborted')" == "true" ]] || { echo "ERROR: unexpected abort response: ${ABORT_RESP}" >&2; exit 1; }
[[ "$(sudo zfs get -H -o value receive_resume_token "${DLE_TEST_POOL_NAME}/abort_rx" 2>/dev/null || echo -)" == "-" ]] || { echo "ERROR: receive_resume_token remained after /pull/abort-receive" >&2; exit 1; }

# Empty body on POST /pull/abort-receive must also succeed (idempotent no-op).
EMPTY_ABORT_STATUS=$(curl -sS -o /tmp/pull_empty_abort.json -w "%{http_code}" -X POST \
  -H "Verification-Token: ${VERIFICATION_TOKEN}" \
  "${BASE_URL}/pull/abort-receive")
[[ "${EMPTY_ABORT_STATUS}" == "200" ]] || { echo "ERROR: expected 200 on empty-body /pull/abort-receive, got ${EMPTY_ABORT_STATUS}: $(cat /tmp/pull_empty_abort.json)" >&2; exit 1; }
echo "PASS: POST /pull/abort-receive cleared live partial receive and accepted empty body"

### Step 9. Replication stream (zfs send -R) must be refused before zfs receive executes
REP_STATUS=$(sudo zfs send -R "${PULL_SRC_POOL}/dataset_1@snap_1" | \
  curl -sS -o /tmp/pull_rep.json -w "%{http_code}" -X POST \
  -H "Verification-Token: ${VERIFICATION_TOKEN}" \
  -H "Content-Type: application/octet-stream" \
  -H "X-DLE-Arch: ${SRC_ARCH}" \
  -H "X-DLE-PG-Major: ${SRC_PG_MAJOR}" \
  -H "X-DLE-Glibc-Version: ${SRC_GLIBC}" \
  -H "X-DLE-Collation-Version: ${SRC_COLLATION}" \
  --data-binary @- \
  "${BASE_URL}/pull/receive?branch=rep&target_dataset=${DLE_TEST_POOL_NAME}/rep_rx")
[[ "${REP_STATUS}" == "400" ]] || { echo "ERROR: expected 400 for replication stream, got ${REP_STATUS}: $(cat /tmp/pull_rep.json)" >&2; exit 1; }
grep -qi "replication stream" /tmp/pull_rep.json || { echo "ERROR: expected replication stream message: $(cat /tmp/pull_rep.json)" >&2; exit 1; }
echo "PASS: replication stream (-R) refused with HTTP 400"

# the same stream wrapped in the opening and closing records of a real -I stream: a 312-byte begin
# record and its 312-byte end record in front, the 312-byte end of the package behind.
sudo zfs send -I "${PULL_SRC_POOL}/dataset_1@snap_1" "${PULL_SRC_POOL}/dataset_1@snap_2" | tee /tmp/pull_inc.zstream >/dev/null
sudo zfs send -R "${PULL_SRC_POOL}/dataset_1@snap_1" | tee /tmp/pull_repl.zstream >/dev/null
WRAPPED_STATUS=$({ head -c 624 /tmp/pull_inc.zstream; cat /tmp/pull_repl.zstream; tail -c 312 /tmp/pull_inc.zstream; } | \
  curl -sS -o /tmp/pull_wrapped.json -w "%{http_code}" -X POST \
  -H "Verification-Token: ${VERIFICATION_TOKEN}" \
  -H "Content-Type: application/octet-stream" \
  -H "X-DLE-Arch: ${SRC_ARCH}" \
  -H "X-DLE-PG-Major: ${SRC_PG_MAJOR}" \
  -H "X-DLE-Glibc-Version: ${SRC_GLIBC}" \
  -H "X-DLE-Collation-Version: ${SRC_COLLATION}" \
  --data-binary @- \
  "${BASE_URL}/pull/receive?branch=wrapped&target_dataset=${DLE_TEST_POOL_NAME}/wrapped_rx")
[[ "${WRAPPED_STATUS}" == "400" ]] || { echo "ERROR: expected 400 for a wrapped replication stream, got ${WRAPPED_STATUS}: $(cat /tmp/pull_wrapped.json)" >&2; exit 1; }
grep -qi "carries another package" /tmp/pull_wrapped.json || { echo "ERROR: expected nested package message: $(cat /tmp/pull_wrapped.json)" >&2; exit 1; }
if sudo zfs list "${DLE_TEST_POOL_NAME}/wrapped_rx" >/dev/null 2>&1; then
  echo "ERROR: the wrapped replication stream created ${DLE_TEST_POOL_NAME}/wrapped_rx" >&2
  exit 1
fi
rm -f /tmp/pull_inc.zstream /tmp/pull_repl.zstream
echo "PASS: replication stream wrapped in an -I package refused with HTTP 400"

### Step 10. Clone from received snapshot strips remote postgresql.auto.conf; local clone keeps it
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

# Verify received snapshot is immediately visible in GET /snapshots.
curl_expect_2xx -H "Verification-Token: ${VERIFICATION_TOKEN}" "${BASE_URL}/snapshots" \
  | jq -e ".[] | select(.id == \"${DLE_TEST_POOL_NAME}/received@snap_2\")" >/dev/null \
  || { echo "ERROR: ${DLE_TEST_POOL_NAME}/received@snap_2 not listed in GET /snapshots" >&2; exit 1; }

curl_expect_2xx -X POST -H "Verification-Token: ${VERIFICATION_TOKEN}" -H "Content-Type: application/json" \
  -d "{\"id\":\"local-clone\",\"snapshot\":{\"id\":\"${LOCAL_SNAP_ID}\"},\"db\":{\"username\":\"${CLONE_USER}\",\"password\":\"${CLONE_PASS}\"}}" \
  "${BASE_URL}/clone" >/dev/null
wait_clone_ok "local-clone"

LOCAL_WORK_MEM=$(sudo docker exec local-clone sh -c 'psql -h "$PG_UNIX_SOCKET_DIR" -p "$PG_SERVER_PORT" -U postgres -d postgres -tAc "show work_mem;"')
[[ "${LOCAL_WORK_MEM}" == "17MB" ]] || { echo "ERROR: expected local clone work_mem=17MB, got ${LOCAL_WORK_MEM}" >&2; exit 1; }

RECV_CLONE_JSON=$(curl_expect_2xx -X POST -H "Verification-Token: ${VERIFICATION_TOKEN}" -H "Content-Type: application/json" \
  -d "{\"id\":\"received-clone\",\"snapshot\":{\"id\":\"${DLE_TEST_POOL_NAME}/received@snap_2\"},\"db\":{\"username\":\"${CLONE_USER}\",\"password\":\"${CLONE_PASS}\"}}" \
  "${BASE_URL}/clone")
wait_clone_ok "received-clone"

RECV_BRANCH=$(echo "${RECV_CLONE_JSON}" | jq -r '.branch // "main"')
RECV_WORK_MEM=$(sudo docker exec received-clone sh -c 'psql -h "$PG_UNIX_SOCKET_DIR" -p "$PG_SERVER_PORT" -U postgres -d postgres -tAc "show work_mem;"')
[[ "${RECV_WORK_MEM}" != "13MB" ]] || { echo "ERROR: remote postgresql.auto.conf (work_mem=13MB) leaked into received clone!" >&2; exit 1; }

RECV_DATA_DIR="${DLE_TEST_MOUNT_DIR}/${DLE_TEST_POOL_NAME}/branch/${RECV_BRANCH}/received-clone/r0/data"
RECV_AUTOCONF="${RECV_DATA_DIR}/postgresql.auto.conf"
[[ ! -f "${RECV_AUTOCONF}" ]] || { echo "ERROR: ${RECV_AUTOCONF} was not stripped from received clone" >&2; exit 1; }

RECV_MARKER="${RECV_DATA_DIR}/pull_snap2.marker"
[[ -f "${RECV_MARKER}" ]] || { echo "ERROR: incremental snapshot marker missing in ${RECV_DATA_DIR}" >&2; exit 1; }
echo "PASS: local clone kept work_mem=17MB while received clone stripped remote postgresql.auto.conf (work_mem=${RECV_WORK_MEM})"

# a branch of a received snapshot holds the same files, so its clones drop the remote configuration too.
curl_expect_2xx -X POST -H "Verification-Token: ${VERIFICATION_TOKEN}" -H "Content-Type: application/json" \
  -d "{\"branchName\":\"from-pull\",\"snapshotID\":\"${DLE_TEST_POOL_NAME}/received@snap_2\"}" \
  "${BASE_URL}/branch" >/dev/null
curl_expect_2xx -X POST -H "Verification-Token: ${VERIFICATION_TOKEN}" -H "Content-Type: application/json" \
  -d "{\"id\":\"branch-clone\",\"branch\":\"from-pull\",\"db\":{\"username\":\"${CLONE_USER}\",\"password\":\"${CLONE_PASS}\"}}" \
  "${BASE_URL}/clone" >/dev/null
wait_clone_ok "branch-clone"

BRANCH_DATA_DIR="${DLE_TEST_MOUNT_DIR}/${DLE_TEST_POOL_NAME}/branch/from-pull/branch-clone/r0/data"
[[ -f "${BRANCH_DATA_DIR}/pull_snap2.marker" ]] || { echo "ERROR: received data missing in ${BRANCH_DATA_DIR}" >&2; exit 1; }
[[ ! -f "${BRANCH_DATA_DIR}/postgresql.auto.conf" ]] || { echo "ERROR: remote postgresql.auto.conf survived branching into ${BRANCH_DATA_DIR}" >&2; exit 1; }
BRANCH_WORK_MEM=$(sudo docker exec branch-clone sh -c 'psql -h "$PG_UNIX_SOCKET_DIR" -p "$PG_SERVER_PORT" -U postgres -d postgres -tAc "show work_mem;"')
[[ "${BRANCH_WORK_MEM}" != "13MB" ]] || { echo "ERROR: remote work_mem=13MB applies to a clone of the branch" >&2; exit 1; }
echo "PASS: clone of a branch of the received snapshot stripped remote postgresql.auto.conf"

curl -fsS -X DELETE -H "Verification-Token: ${VERIFICATION_TOKEN}" "${BASE_URL}/clone/local-clone" >/dev/null || true
curl -fsS -X DELETE -H "Verification-Token: ${VERIFICATION_TOKEN}" "${BASE_URL}/clone/received-clone" >/dev/null || true
curl -fsS -X DELETE -H "Verification-Token: ${VERIFICATION_TOKEN}" "${BASE_URL}/clone/branch-clone" >/dev/null || true

report_pull_push_test "executed"
echo "ALL V5 PULL/PUSH E2E CHECKS PASSED!"
