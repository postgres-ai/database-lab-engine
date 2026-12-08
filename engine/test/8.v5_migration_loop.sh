#!/bin/bash
set -euxo pipefail

# End-to-end acceptance test for DBLab 5 Slice 1 (migration-check loop) on real
# file-backed OpenZFS, Docker, and PostgreSQL:
# - G1: ZFS checkpoint & rewind preserving exact DSN + recorded latency bound
# - G3: POST /diff (clone vs ZFS checkpoint) with zero leaked containers/datasets
# - G4: /api/v5/clone/{id}/verify-migration (pass + rollback verification, HTTP 422
#       CHECK_FAILED rewrite rollback preserving user checkpoints, zero pre-verify-* leaks,
#       AccessExclusiveLock held 3.1 s reported as >= 3000 ms with the rewrite and no lock named by a
#       bare oid, a table created inside the migration's transaction passing, DELETE without WHERE
#       failing as data loss, a concurrent verification refused with HTTP 409)
# - E1: embedded Joe (/joe/sessions, /joe/explain, /joe/exec, /joe/format; a statement cancelled by Postgres at
#       server.joe.statementTimeout, set to 5s here)
# - AuthZ: restricted clone returns HTTP 403 on /joe/explain and /verify-migration
# - E6: with platform.bindClonesToUser on, a clone and a Joe session created under a forwarded identity answer
#       HTTP 403 to another forwarded identity, and stay open to their owner and to the bare shared token; the
#       session survives a SIGKILL of dblab-server with its owner and clone, and goes away with its clone; a
#       session switched to branch b2 explains on a new clone of b2, a SIGKILL mid-switch leaves it on that clone
#       with no clone behind, a session clone no session holds after a restart is destroyed, and deleting the
#       session deletes the clone the engine created for it
# - Failure injection: SIGKILL dblab-server mid-rewind (gated on the pending-rewind marker) and
#   while a checkpoint create request is racing the kill, restart, and verify the clone is never
#   FATAL and opens via the same DSN with consistent data. A checkpoint create is one atomic
#   `zfs snapshot` with no state observable from outside while it runs, so that kill is a
#   best-effort race: the assertion is that the checkpoint ends up either fully present (ZFS
#   snapshot with dle:checkpoint=true, listed by the API) or absent from both.

TAG=${TAG:-${CI_COMMIT_REF_SLUG:-"master"}}
IMAGE2TEST="registry.gitlab.com/postgres-ai/database-lab/dblab-server:${TAG}"
DLE_SERVER_NAME="dblab_server_v5_slice1_test"

export POSTGRES_VERSION="${POSTGRES_VERSION:-18}"
export DLE_SERVER_PORT="${DLE_SERVER_PORT:-12345}"
export DLE_PORT_POOL_FROM="${DLE_PORT_POOL_FROM:-9000}"
export DLE_PORT_POOL_TO="${DLE_PORT_POOL_TO:-9099}"
export DLE_TEST_MOUNT_DIR="/var/lib/test/dblab_mount"
export DLE_TEST_POOL_NAME="test_dblab_pool"

VERIFICATION_TOKEN="secret_v5_slice1_token"
CLONE_ID="v5-slice1-clone"
RESTRICTED_CLONE_ID="v5-slice1-restricted"
CLONE_USER="slice1_user"
CLONE_PASS="Slice1Pass!2026"
LOG_FOLLOWER_PID=""

# The PostgreSQL majors this test has been exercised on. .bash-test-base calls the script for every
# POSTGRES_VERSION of the matrix; a version outside this list reports a skip instead of running.
V5_MIGRATION_LOOP_MAJORS="${V5_MIGRATION_LOOP_MAJORS:-17 18}"

# Set by the CI jobs whose POSTGRES_VERSION is on the list above. Those jobs are the coverage this
# test exists for, so a skip in one of them is a failure.
V5_MIGRATION_LOOP_REQUIRED="${V5_MIGRATION_LOOP_REQUIRED:-false}"

DIR=${0%/*}

# A skipped run and a completed run both say what they did, so the trace can be checked for it.
report_migration_loop_test() {
  echo "V5_MIGRATION_LOOP_RESULT: $1 postgres=${POSTGRES_VERSION}"
}

### Step 0. Decide whether this PostgreSQL version is covered. This runs before the prerequisites
### because it needs nothing but the version.
if [[ " ${V5_MIGRATION_LOOP_MAJORS} " != *" ${POSTGRES_VERSION} "* ]]; then
  report_migration_loop_test "skipped-version-not-supported"
  echo "SKIP: the v5 migration loop is exercised on PostgreSQL ${V5_MIGRATION_LOOP_MAJORS} only"

  if [[ "${V5_MIGRATION_LOOP_REQUIRED}" == "true" ]]; then
    echo "ERROR: this job is expected to run the v5 migration loop on PostgreSQL ${POSTGRES_VERSION}" >&2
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

start_log_follower() {
  stop_log_follower
  sudo docker logs --follow "${DLE_SERVER_NAME}" 2>&1 | sed 's/^/[CONTAINER] /' &
  LOG_FOLLOWER_PID=$!
}

trap stop_log_follower EXIT

### Step 1. Prepare host with Docker and file-backed ZFS pool
# shellcheck source=_prerequisites.ubuntu.sh
source "${DIR}/_prerequisites.ubuntu.sh"
# shellcheck source=_zfs.file.sh
source "${DIR}/_zfs.file.sh"

### Step 2. Seed synthetic PostgreSQL data directory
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

# probe over tcp: the temporary server of initdb listens on the unix socket only, and stops right after.
check_database_readiness() {
  sudo docker exec dblab_pg_initdb psql -h 127.0.0.1 -U postgres -c 'select 1' > /dev/null 2>&1
}

for _ in {1..300}; do
  check_database_readiness && break || echo "test database is not ready yet"
  sleep 1
done
check_database_readiness || { echo "ERROR: seed database never became ready" >&2; exit 1; }

sudo docker restart dblab_pg_initdb

for _ in {1..300}; do
  check_database_readiness && break || echo "test database is not ready yet"
  sleep 1
done
check_database_readiness || { echo "ERROR: seed database never became ready after restart" >&2; exit 1; }

sudo docker exec -i dblab_pg_initdb psql -U postgres -d postgres -v ON_ERROR_STOP=1 <<'SQL'
create table public.orders (
  id bigserial primary key,
  user_id int not null,
  status text not null,
  amount int not null
);
insert into public.orders (user_id, status, amount)
select (g % 100) + 1, case when g % 2 = 0 then 'paid' else 'open' end, g
from generate_series(1, 500) as g;
analyze public.orders;
SQL

sudo docker stop dblab_pg_initdb
sudo docker rm dblab_pg_initdb

configDir="$HOME/.dblab/engine/configs"
metaDir="$HOME/.dblab/engine/meta"
logsDir="$HOME/.dblab/engine/logs"

mkdir -p "${configDir}" "${metaDir}" "${logsDir}"

cp "${DIR}/../configs/config.example.logical_generic.yml" "${configDir}/server.yml"

# shellcheck disable=SC2016
yq eval -i '
  .global.debug = true |
  .platform.enableTelemetry = false |
  .platform.bindClonesToUser = true |
  .embeddedUI.enabled = false |
  .server.port = env(DLE_SERVER_PORT) |
  .server.verificationToken = "${DBLAB_VERIFICATION_TOKEN}" |
  .server.joe.statementTimeout = "5s" |
  .provision.portPool.from = env(DLE_PORT_POOL_FROM) |
  .provision.portPool.to = env(DLE_PORT_POOL_TO) |
  .poolManager.mountDir = env(DLE_TEST_MOUNT_DIR) |
  del(.retrieval.jobs[] | select(. == "logicalDump")) |
  del(.retrieval.jobs[] | select(. == "logicalRestore")) |
  .databaseContainer.dockerImage = "registry.gitlab.com/postgres-ai/custom-images/extended-postgres:" + strenv(POSTGRES_VERSION)
' "${configDir}/server.yml"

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

start_log_follower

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

wait_clone_ok() {
  local cid="$1"
  local body=""
  for _ in {1..60}; do
    body=$(curl -fsS -H "Verification-Token: ${VERIFICATION_TOKEN}" "${BASE_URL}/clone/${cid}" || true)
    if [[ "$(echo "${body}" | jq -r '.status.code // empty')" == "OK" ]]; then
      echo "${body}"
      return 0
    fi
    sleep 1
  done
  echo "ERROR: clone ${cid} did not reach OK; last response: ${body}" >&2
  return 1
}

wait_clone_usable() {
  local cid="$1"
  local body=""
  local code=""
  for _ in {1..60}; do
    body=$(curl -fsS -H "Verification-Token: ${VERIFICATION_TOKEN}" "${BASE_URL}/clone/${cid}" || true)
    code=$(echo "${body}" | jq -r '.status.code // empty')
    if [[ "${code}" == "OK" || "${code}" == "WARNING" ]]; then
      echo "${body}"
      return 0
    fi
    if [[ "${code}" == "FATAL" ]]; then
      echo "ERROR: clone ${cid} entered FATAL after crash recovery; response: ${body}" >&2
      return 1
    fi
    sleep 1
  done
  echo "ERROR: clone ${cid} did not reach OK/WARNING; last response: ${body}" >&2
  return 1
}

wait_engine_ok() {
  local body=""
  for _ in {1..120}; do
    body=$(curl -fsS -H "Verification-Token: ${VERIFICATION_TOKEN}" "${BASE_URL}/status" || true)
    if [[ "$(echo "${body}" | jq -r '.status.code // empty')" == "OK" ]]; then
      return 0
    fi
    sleep 1
  done
  echo "ERROR: engine /status did not return OK; last response: ${body}" >&2
  return 1
}

# seconds_to_ms turns curl's %{time_total} into whole milliseconds. Durations come from curl, which reads a monotonic
# clock: the difference of two `date` readings is not one, since the CI host's wall clock is stepped by up to a second
# while a job runs.
seconds_to_ms() {
  LC_ALL=C awk -v seconds="$1" 'BEGIN { printf "%d", seconds * 1000 }'
}

### Step 4. Create unrestricted clone and wait for OK
curl -fsS -X POST \
  -H "Verification-Token: ${VERIFICATION_TOKEN}" \
  -H "Content-Type: application/json" \
  -d "{\"id\":\"${CLONE_ID}\",\"db\":{\"username\":\"${CLONE_USER}\",\"password\":\"${CLONE_PASS}\"}}" \
  "${BASE_URL}/clone" > /dev/null

CLONE_JSON=$(wait_clone_ok "${CLONE_ID}")
CLONE_PORT=$(echo "${CLONE_JSON}" | jq -er '.db.port')
ORIG_CONNSTR=$(echo "${CLONE_JSON}" | jq -er '.db.connStr')

### Step 5. G1 — Checkpoint and mutate
CP_RESP=$(curl -fsS -X POST \
  -H "Verification-Token: ${VERIFICATION_TOKEN}" \
  -H "Content-Type: application/json" \
  -d '{"name":"base_cp"}' \
  "${BASE_URL}/clone/${CLONE_ID}/checkpoint")
echo "${CP_RESP}" | jq -e '.name == "base_cp" and (.snapshotId | length > 0)' > /dev/null

PGPASSWORD="${CLONE_PASS}" psql "host=localhost port=${CLONE_PORT} user=${CLONE_USER} dbname=postgres" -v ON_ERROR_STOP=1 \
  -c "delete from public.orders where id <= 100; create table public.temp_mut (x int);"

MUTATED_COUNT=$(PGPASSWORD="${CLONE_PASS}" psql -tAc "select count(*) from public.orders" "host=localhost port=${CLONE_PORT} user=${CLONE_USER} dbname=postgres")
test "${MUTATED_COUNT}" -eq 400

### Step 6. G3 — Clone-vs-checkpoint POST /diff and zero container/dataset leak check
DIFF_RESP=$(curl -fsS -X POST \
  -H "Verification-Token: ${VERIFICATION_TOKEN}" \
  -H "Content-Type: application/json" \
  -d "{\"sourceCloneId\":\"${CLONE_ID}\",\"checkpointName\":\"base_cp\"}" \
  "${BASE_URL}/diff")
echo "${DIFF_RESP}" | jq -e '.hasSchemaChanges == true and (.targetCloneId | startswith("diff-cp-")) and any(.schemaDiff.tables[]; .name == "temp_mut" and .change == "dropped")' > /dev/null

LEAKED_DIFF_CONTAINERS=$(sudo docker ps -a --filter 'name=diff-cp-' -q | wc -l)
test "${LEAKED_DIFF_CONTAINERS}" -eq 0

ZFS_DATASETS=$(sudo zfs list -H -o name)
LEAKED_DIFF_ZFS=$(printf '%s\n' "${ZFS_DATASETS}" | grep -c 'diff-cp-' || true)
test "${LEAKED_DIFF_ZFS}" -eq 0

### Step 7. G1 — Rewind to base_cp, assert latency bound, DSN stability, and restored data
REWIND_TIME=$(curl -fsS -o /dev/null -w '%{time_total}' -X POST \
  -H "Verification-Token: ${VERIFICATION_TOKEN}" \
  -H "Content-Type: application/json" \
  "${BASE_URL}/clone/${CLONE_ID}/checkpoint/base_cp/rewind")
REWIND_MS=$(seconds_to_ms "${REWIND_TIME}")
echo "V5_SLICE1_REWIND_MS=${REWIND_MS}"
test "${REWIND_MS}" -lt 5000

POST_CLONE_JSON=$(curl -fsS -H "Verification-Token: ${VERIFICATION_TOKEN}" "${BASE_URL}/clone/${CLONE_ID}")
test "$(echo "${POST_CLONE_JSON}" | jq -er '.db.connStr')" = "${ORIG_CONNSTR}"
RESTORED_COUNT=$(PGPASSWORD="${CLONE_PASS}" psql -tAc "select count(*) from public.orders" "host=localhost port=${CLONE_PORT} user=${CLONE_USER} dbname=postgres")
test "${RESTORED_COUNT}" -eq 500
TEMP_EXISTS=$(PGPASSWORD="${CLONE_PASS}" psql -tAc "select to_regclass('public.temp_mut') is not null" "host=localhost port=${CLONE_PORT} user=${CLONE_USER} dbname=postgres")
test "${TEMP_EXISTS}" = "f"

### Step 8. G4 — /api/v5/clone/{id}/verify-migration (safe pass + rollback, rewrite 422 + rollback, zero pre-verify-* leaks,
### lock duration, DELETE without WHERE, concurrent verification 409)
SAFE_HTTP=$(curl -s -o /tmp/v5_safe.json -w '%{http_code}' -X POST \
  -H "Verification-Token: ${VERIFICATION_TOKEN}" \
  -H "Content-Type: application/json" \
  -d '{"sql":"create index concurrently idx_orders_uid on public.orders (user_id);","reset_after":true}' \
  "${BASE_URL}/api/v5/clone/${CLONE_ID}/verify-migration")
if [[ "${SAFE_HTTP}" -ne 200 ]]; then
  cat /tmp/v5_safe.json >&2
  exit 1
fi
jq -e '.ok == true and .data.verdict == "pass"' /tmp/v5_safe.json > /dev/null || { cat /tmp/v5_safe.json >&2; exit 1; }

# Verify reset_after rolled back the index created by the passing migration.
IDX_GONE=$(PGPASSWORD="${CLONE_PASS}" psql -tAc "select to_regclass('public.idx_orders_uid') is null" "host=localhost port=${CLONE_PORT} user=${CLONE_USER} dbname=postgres")
test "${IDX_GONE}" = "t"

FAIL_HTTP=$(curl -s -o /tmp/v5_fail.json -w '%{http_code}' -X POST \
  -H "Verification-Token: ${VERIFICATION_TOKEN}" \
  -H "Content-Type: application/json" \
  -d '{"sql":"alter table public.orders alter column amount type bigint;","reset_after":true}' \
  "${BASE_URL}/api/v5/clone/${CLONE_ID}/verify-migration")
if [[ "${FAIL_HTTP}" -ne 422 ]]; then
  cat /tmp/v5_fail.json >&2
  exit 1
fi
jq -e '.ok == false and .exitCode == 4 and .error.code == "CHECK_FAILED" and (.data.rewrites | length >= 1)' /tmp/v5_fail.json > /dev/null || { cat /tmp/v5_fail.json >&2; exit 1; }

# Verify reset_after rolled back the column type, preserved base_cp, and left no pre-verify-* checkpoint.
COL_TYPE=$(PGPASSWORD="${CLONE_PASS}" psql -tAc "select data_type from information_schema.columns where table_schema='public' and table_name='orders' and column_name='amount'" "host=localhost port=${CLONE_PORT} user=${CLONE_USER} dbname=postgres")
test "${COL_TYPE}" = "integer"
CP_LIST=$(curl -fsS -H "Verification-Token: ${VERIFICATION_TOKEN}" "${BASE_URL}/clone/${CLONE_ID}/checkpoints")
echo "${CP_LIST}" | jq -e 'any(.[]; .name == "base_cp") and (all(.[]; (.name | startswith("pre-verify-")) | not))' > /dev/null

clone_sql() {
  PGPASSWORD="${CLONE_PASS}" psql -tAc "$1" "host=localhost port=${CLONE_PORT} user=${CLONE_USER} dbname=postgres"
}

verify_migration() {
  curl -s -o "$2" -w '%{http_code}' -X POST \
    -H "Verification-Token: ${VERIFICATION_TOKEN}" \
    -H "Content-Type: application/json" \
    -d "$1" \
    "${BASE_URL}/api/v5/clone/${CLONE_ID}/verify-migration"
}

# A transaction holding AccessExclusiveLock for 3.1 s reports at least 3000 ms on public.orders and the rewrite. The
# lock sampler polls every 20 ms; the extra 100 ms keeps the bound clear of that granularity.
LOCK_HTTP=$(verify_migration \
  '{"sql":"begin; alter table public.orders alter column user_id type bigint; select pg_sleep(3.1); commit;","reset_after":true}' \
  /tmp/v5_lock.json)
if [[ "${LOCK_HTTP}" -ne 422 ]]; then
  cat /tmp/v5_lock.json >&2
  exit 1
fi
# The rewrite's transient heap and toast exist only inside the migration's transaction, so no lock may be reported by
# a bare oid.
jq -e '.data.verdict == "fail"
  and any(.data.locks[]; .relation == "public.orders" and .lock_mode == "AccessExclusiveLock" and .max_duration_ms >= 3000)
  and all(.data.locks[]; .relation | test("^[0-9]+$") | not)
  and any(.data.rewrites[]; .schema == "public" and .table == "orders")' /tmp/v5_lock.json > /dev/null \
  || { cat /tmp/v5_lock.json >&2; exit 1; }
echo "V5_SLICE1_LOCK_MS=$(jq -r '[.data.locks[] | select(.relation == "public.orders" and .lock_mode == "AccessExclusiveLock") | .max_duration_ms] | max' /tmp/v5_lock.json)"
test "$(clone_sql "select data_type from information_schema.columns where table_schema='public' and table_name='orders' and column_name='user_id'")" = "integer"

# A table created inside the migration's transaction is invisible to every other session, so holding its lock for a
# second blocks nobody and the verdict passes.
NEW_TABLE_HTTP=$(verify_migration \
  '{"sql":"begin; create table public.g4_new (id int); select pg_sleep(1); commit;","reset_after":true}' \
  /tmp/v5_new_table.json)
if [[ "${NEW_TABLE_HTTP}" -ne 200 ]]; then
  cat /tmp/v5_new_table.json >&2
  exit 1
fi
jq -e '.ok == true and .data.verdict == "pass"' /tmp/v5_new_table.json > /dev/null || { cat /tmp/v5_new_table.json >&2; exit 1; }
test "$(clone_sql "select to_regclass('public.g4_new') is null")" = "t"

# DELETE without WHERE is a data-loss hazard: the verdict fails, and reset_after brings every row back.
DELETE_HTTP=$(verify_migration '{"sql":"delete from public.orders;","reset_after":true}' /tmp/v5_delete.json)
if [[ "${DELETE_HTTP}" -ne 422 ]]; then
  cat /tmp/v5_delete.json >&2
  exit 1
fi
jq -e '.data.verdict == "fail"
  and any(.data.hazards[]; .code == "DELETE_WITHOUT_WHERE" and .relation == "public.orders" and .severity == "error")' \
  /tmp/v5_delete.json > /dev/null || { cat /tmp/v5_delete.json >&2; exit 1; }
test "$(clone_sql "select count(*) from public.orders")" -eq 500

# One verification runs on a clone at a time. A second request while the first is inside its migration answers 409
# and runs nothing; the first still returns its verdict and rewinds the clone to its pre-verify state.
rm -f /tmp/v5_slow.json /tmp/v5_slow.http
verify_migration '{"sql":"update public.orders set amount = 0 where id = 1; select pg_sleep(5);","reset_after":true}' \
  /tmp/v5_slow.json > /tmp/v5_slow.http &
SLOW_VERIFY_PID=$!

SLOW_RUNNING=0
for _ in {1..300}; do
  if [[ "$(clone_sql "select count(*) from pg_stat_activity where application_name = 'dblab_migration_verifier' and state = 'active' and query like '%pg_sleep%'" 2>/dev/null)" == "1" ]]; then
    SLOW_RUNNING=1
    break
  fi
  sleep 0.1
done
if [[ "${SLOW_RUNNING}" -ne 1 ]]; then
  echo "ERROR: the first verification never reached its pg_sleep statement" >&2
  wait "${SLOW_VERIFY_PID}" || true
  cat /tmp/v5_slow.json >&2 || true
  exit 1
fi

BUSY_HTTP=$(verify_migration '{"sql":"update public.orders set amount = 0 where id = 2;"}' /tmp/v5_busy.json)
if [[ "${BUSY_HTTP}" -ne 409 ]]; then
  cat /tmp/v5_busy.json >&2
  exit 1
fi
jq -e '.ok == false and .error.code == "CONFLICT"' /tmp/v5_busy.json > /dev/null || { cat /tmp/v5_busy.json >&2; exit 1; }

wait "${SLOW_VERIFY_PID}"
test "$(cat /tmp/v5_slow.http)" -eq 200 || { cat /tmp/v5_slow.json >&2; exit 1; }
jq -e '.ok == true and .data.verdict == "pass"' /tmp/v5_slow.json > /dev/null || { cat /tmp/v5_slow.json >&2; exit 1; }
test "$(clone_sql "select amount from public.orders where id = 1")" -eq 1
test "$(clone_sql "select amount from public.orders where id = 2")" -eq 2
CP_LIST=$(curl -fsS -H "Verification-Token: ${VERIFICATION_TOKEN}" "${BASE_URL}/clone/${CLONE_ID}/checkpoints")
echo "${CP_LIST}" | jq -e 'any(.[]; .name == "base_cp") and (all(.[]; (.name | startswith("pre-verify-")) | not))' > /dev/null

### Step 9. E1 — Embedded Joe (/joe/sessions, /joe/explain, /joe/exec, /joe/format, statement timeout)
JOE_SESS=$(curl -fsS -X POST \
  -H "Verification-Token: ${VERIFICATION_TOKEN}" \
  -H "Content-Type: application/json" \
  -d "{\"clone_id\":\"${CLONE_ID}\"}" \
  "${BASE_URL}/joe/sessions")
JOE_SESS_ID=$(echo "${JOE_SESS}" | jq -er '.id')

JOE_EXPLAIN=$(curl -fsS -X POST \
  -H "Verification-Token: ${VERIFICATION_TOKEN}" \
  -H "Content-Type: application/json" \
  -d "{\"session_id\":\"${JOE_SESS_ID}\",\"clone_id\":\"${CLONE_ID}\",\"query\":\"select count(*) from public.orders where user_id = 42\"}" \
  "${BASE_URL}/joe/explain")
echo "${JOE_EXPLAIN}" | jq -e '(.plan_text | length > 0) and (.summary.total_buffer_blocks > 0)' > /dev/null

JOE_EXEC=$(curl -fsS -X POST \
  -H "Verification-Token: ${VERIFICATION_TOKEN}" \
  -H "Content-Type: application/json" \
  -d "{\"session_id\":\"${JOE_SESS_ID}\",\"clone_id\":\"${CLONE_ID}\",\"query\":\"analyze public.orders\"}" \
  "${BASE_URL}/joe/exec")
echo "${JOE_EXEC}" | jq -e '.status == "ok"' > /dev/null

# server.joe.statementTimeout is 5s in this config, so Postgres cancels a 30 s statement after about 5 s. The message
# says "statement timeout": a cancel by the engine's context deadline would say "user request" and come 10 s later.
JOE_TIMEOUT_RESULT=$(curl -s -o /tmp/v5_joe_timeout.json -w '%{http_code} %{time_total}' -X POST \
  -H "Verification-Token: ${VERIFICATION_TOKEN}" \
  -H "Content-Type: application/json" \
  -d "{\"session_id\":\"${JOE_SESS_ID}\",\"clone_id\":\"${CLONE_ID}\",\"query\":\"select pg_sleep(30)\"}" \
  "${BASE_URL}/joe/exec")
JOE_TIMEOUT_HTTP=${JOE_TIMEOUT_RESULT%% *}
JOE_TIMEOUT_MS=$(seconds_to_ms "${JOE_TIMEOUT_RESULT##* }")
if [[ "${JOE_TIMEOUT_HTTP}" -ne 400 ]]; then
  cat /tmp/v5_joe_timeout.json >&2
  exit 1
fi
jq -e '.code == "BAD_REQUEST" and (.message | contains("statement timeout") and contains("SQLSTATE 57014"))' \
  /tmp/v5_joe_timeout.json > /dev/null || { cat /tmp/v5_joe_timeout.json >&2; exit 1; }
echo "V5_SLICE1_JOE_TIMEOUT_MS=${JOE_TIMEOUT_MS}"
test "${JOE_TIMEOUT_MS}" -ge 4900
test "${JOE_TIMEOUT_MS}" -lt 14000

JOE_PLAN_JSON=$(echo "${JOE_EXPLAIN}" | jq -c '.plan_json')
JOE_FMT=$(curl -fsS -X POST \
  -H "Verification-Token: ${VERIFICATION_TOKEN}" \
  -H "Content-Type: application/json" \
  -d "{\"plan_json\":${JOE_PLAN_JSON}}" \
  "${BASE_URL}/joe/format")
echo "${JOE_FMT}" | jq -e '(.plan_text | length > 0)' > /dev/null

### Step 10. Restricted clone refuses superuser-executed Joe explain and verify-migration (HTTP 403)
curl -fsS -X POST \
  -H "Verification-Token: ${VERIFICATION_TOKEN}" \
  -H "Content-Type: application/json" \
  -d "{\"id\":\"${RESTRICTED_CLONE_ID}\",\"db\":{\"username\":\"restricted_u\",\"password\":\"${CLONE_PASS}\",\"restricted\":true}}" \
  "${BASE_URL}/clone" > /dev/null

wait_clone_ok "${RESTRICTED_CLONE_ID}" > /dev/null

RESTR_JOE_HTTP=$(curl -s -o /dev/null -w '%{http_code}' -X POST \
  -H "Verification-Token: ${VERIFICATION_TOKEN}" \
  -H "Content-Type: application/json" \
  -d "{\"clone_id\":\"${RESTRICTED_CLONE_ID}\",\"query\":\"select 1\"}" \
  "${BASE_URL}/joe/explain")
test "${RESTR_JOE_HTTP}" -eq 403

RESTR_VERIFY_HTTP=$(curl -s -o /dev/null -w '%{http_code}' -X POST \
  -H "Verification-Token: ${VERIFICATION_TOKEN}" \
  -H "Content-Type: application/json" \
  -d '{"sql":"select 1"}' \
  "${BASE_URL}/api/v5/clone/${RESTRICTED_CLONE_ID}/verify-migration")
test "${RESTR_VERIFY_HTTP}" -eq 403

curl -fsS -X DELETE -H "Verification-Token: ${VERIFICATION_TOKEN}" "${BASE_URL}/clone/${RESTRICTED_CLONE_ID}" > /dev/null

### Step 11. E6 — Per-user isolation. A forwarded identity (shared token plus X-Forwarded-User-Email) owns what it
### creates; another identity gets 403, and the bare shared token acts as engine admin. Joe sessions survive an
### engine crash and are removed with their clone. A branch switch gives the session a new clone of the branch.
E6_ALICE="alice@example.com"
E6_BOB="bob@example.com"
E6_CLONE_ID="v5-e6-alice-clone"

# e6_http_code METHOD PATH IDENTITY [BODY] prints the HTTP status; an empty IDENTITY sends the bare shared token.
e6_http_code() {
  local method="$1" path="$2" identity="$3" body="${4:-}"
  local args=(-s -o /tmp/v5_e6_response.json -w '%{http_code}' -X "${method}" -H "Verification-Token: ${VERIFICATION_TOKEN}")

  if [[ -n "${identity}" ]]; then
    args+=(-H "X-Forwarded-User-Email: ${identity}")
  fi

  if [[ -n "${body}" ]]; then
    args+=(-H "Content-Type: application/json" -d "${body}")
  fi

  curl "${args[@]}" "${BASE_URL}${path}"
}

expect_e6_status() {
  local want="$1" got
  shift
  got=$(e6_http_code "$@")
  if [[ "${got}" != "${want}" ]]; then
    echo "ERROR: E6 $1 $2 as '${3}' returned ${got}, want ${want}" >&2
    cat /tmp/v5_e6_response.json >&2 || true
    exit 1
  fi
}

expect_e6_status 201 POST /clone "${E6_ALICE}" \
  "{\"id\":\"${E6_CLONE_ID}\",\"db\":{\"username\":\"${CLONE_USER}\",\"password\":\"${CLONE_PASS}\"}}"
wait_clone_ok "${E6_CLONE_ID}" | jq -e --arg owner "${E6_ALICE}" '.db.ownerUser == $owner' > /dev/null

expect_e6_status 201 POST /joe/sessions "${E6_ALICE}" "{\"clone_id\":\"${E6_CLONE_ID}\"}"
E6_SESS_ID=$(jq -er --arg owner "${E6_ALICE}" 'select(.user == $owner) | .id' /tmp/v5_e6_response.json)
E6_EXPLAIN_BODY="{\"session_id\":\"${E6_SESS_ID}\",\"query\":\"select count(*) from public.orders\"}"
expect_e6_status 200 POST /joe/explain "${E6_ALICE}" "${E6_EXPLAIN_BODY}"

expect_e6_status 403 GET "/clone/${E6_CLONE_ID}" "${E6_BOB}"
expect_e6_status 403 PATCH "/clone/${E6_CLONE_ID}" "${E6_BOB}" '{"protected":false}'
expect_e6_status 403 POST "/clone/${E6_CLONE_ID}/reset" "${E6_BOB}" '{"latest":true}'
expect_e6_status 403 DELETE "/clone/${E6_CLONE_ID}" "${E6_BOB}"
expect_e6_status 403 POST /joe/explain "${E6_BOB}" "{\"clone_id\":\"${E6_CLONE_ID}\",\"query\":\"select 1\"}"
expect_e6_status 403 GET "/joe/sessions/${E6_SESS_ID}" "${E6_BOB}"
expect_e6_status 403 POST /joe/explain "${E6_BOB}" "${E6_EXPLAIN_BODY}"
expect_e6_status 403 GET "/joe/history?session_id=${E6_SESS_ID}" "${E6_BOB}"
expect_e6_status 200 GET /joe/sessions "${E6_BOB}"
jq -e --arg id "${E6_SESS_ID}" 'all(.[]; .id != $id)' /tmp/v5_e6_response.json > /dev/null

expect_e6_status 200 GET "/clone/${E6_CLONE_ID}" "${E6_ALICE}"
expect_e6_status 200 GET "/clone/${E6_CLONE_ID}" ""
expect_e6_status 200 GET "/joe/sessions/${E6_SESS_ID}" ""

expect_e6_status 201 POST /joe/sessions "${E6_ALICE}" "{\"clone_id\":\"${E6_CLONE_ID}\"}"
E6_DELETED_SESS_ID=$(jq -er '.id' /tmp/v5_e6_response.json)
expect_e6_status 204 DELETE "/joe/sessions/${E6_DELETED_SESS_ID}" "${E6_ALICE}"

# SIGKILL skips the graceful shutdown, so only what the engine wrote at each session change can bring it back.
sudo docker kill "${DLE_SERVER_NAME}"
sudo docker start "${DLE_SERVER_NAME}"
start_log_follower
wait_engine_ok
wait_clone_ok "${E6_CLONE_ID}" > /dev/null

expect_e6_status 200 GET "/joe/sessions/${E6_SESS_ID}" "${E6_ALICE}"
jq -e --arg owner "${E6_ALICE}" --arg clone "${E6_CLONE_ID}" '.user == $owner and .clone_id == $clone' \
  /tmp/v5_e6_response.json > /dev/null
expect_e6_status 200 POST /joe/explain "${E6_ALICE}" "${E6_EXPLAIN_BODY}"
expect_e6_status 403 GET "/joe/sessions/${E6_SESS_ID}" "${E6_BOB}"
expect_e6_status 404 GET "/joe/sessions/${E6_DELETED_SESS_ID}" "${E6_ALICE}"

expect_e6_status 200 DELETE "/clone/${E6_CLONE_ID}" "${E6_ALICE}"
E6_SESS_CODE=""
for _ in {1..60}; do
  E6_SESS_CODE=$(e6_http_code GET "/joe/sessions/${E6_SESS_ID}" "${E6_ALICE}")
  if [[ "${E6_SESS_CODE}" == "404" ]]; then
    break
  fi
  sleep 1
done
if [[ "${E6_SESS_CODE}" != "404" ]]; then
  echo "ERROR: Joe session ${E6_SESS_ID} still answers ${E6_SESS_CODE} after its clone was destroyed" >&2
  exit 1
fi

# wait_clone_gone CLONE_ID waits until /clones answers without the clone; a failed request is not an answer.
wait_clone_gone() {
  local clones
  for _ in {1..60}; do
    if clones=$(curl -fsS -H "Verification-Token: ${VERIFICATION_TOKEN}" "${BASE_URL}/clones") \
      && jq -e --arg id "$1" 'all(.[]; .id != $id)' <<< "${clones}" > /dev/null; then
      return 0
    fi
    sleep 1
  done
  echo "ERROR: clone $1 is still listed" >&2
  return 1
}

# expect_no_dataset CLONE_ID fails when a dataset of the clone is still in the pool after 30 seconds: the
# engine drops a clone from /clones before it destroys the dataset.
expect_no_dataset() {
  local datasets
  for _ in {1..30}; do
    datasets=$(sudo zfs list -H -o name -r "${DLE_TEST_POOL_NAME}")
    if ! grep -q "/$1\(/\|$\)" <<< "${datasets}"; then
      return 0
    fi
    sleep 1
  done
  echo "ERROR: dataset of clone $1 is still present" >&2
  exit 1
}

# A session switched to branch b2 runs on a new clone of b2, whose head has a table main does not have.
E6_BRANCH="b2"
E6_SEED_CLONE_ID="v5-e6-b2-seed"
expect_e6_status 200 POST /branch "" "{\"branchName\":\"${E6_BRANCH}\",\"baseBranch\":\"main\"}"
expect_e6_status 201 POST /clone "" \
  "{\"id\":\"${E6_SEED_CLONE_ID}\",\"branch\":\"${E6_BRANCH}\",\"db\":{\"username\":\"${CLONE_USER}\",\"password\":\"${CLONE_PASS}\"}}"
E6_SEED_PORT=$(wait_clone_ok "${E6_SEED_CLONE_ID}" | jq -er '.db.port')
PGPASSWORD="${CLONE_PASS}" psql "host=localhost port=${E6_SEED_PORT} user=${CLONE_USER} dbname=postgres" -v ON_ERROR_STOP=1 \
  -c "create table public.e6_b2_marker (id int); insert into public.e6_b2_marker values (1);"
# the seed clone stays: its dataset holds the head of b2.
expect_e6_status 200 POST /branch/snapshot "" "{\"cloneID\":\"${E6_SEED_CLONE_ID}\",\"message\":\"e6 b2 marker\"}"

expect_e6_status 201 POST /joe/sessions "${E6_ALICE}" '{"branch":"main"}'
E6_BRANCH_SESS_ID=$(jq -er '.id' /tmp/v5_e6_response.json)
E6_MAIN_SESS_CLONE=$(jq -er 'select(.clone_created and .branch == "main") | .clone_id' /tmp/v5_e6_response.json)
E6_MARKER_EXPLAIN="{\"session_id\":\"${E6_BRANCH_SESS_ID}\",\"query\":\"select * from public.e6_b2_marker\"}"
# the main clone has no e6_b2_marker: undefined_table, SQLSTATE 42P01.
expect_e6_status 400 POST /joe/explain "${E6_ALICE}" "${E6_MARKER_EXPLAIN}"
jq -e '.message | contains("SQLSTATE 42P01")' /tmp/v5_e6_response.json > /dev/null

expect_e6_status 200 PATCH "/joe/sessions/${E6_BRANCH_SESS_ID}" "${E6_ALICE}" "{\"branch\":\"${E6_BRANCH}\"}"
E6_B2_CLONE=$(jq -er --arg branch "${E6_BRANCH}" --arg old "${E6_MAIN_SESS_CLONE}" \
  'select(.clone_created and .branch == $branch and .clone_id != $old) | .clone_id' /tmp/v5_e6_response.json)
expect_e6_status 200 GET "/clone/${E6_B2_CLONE}" "${E6_ALICE}"
jq -e --arg owner "${E6_ALICE}" --arg branch "${E6_BRANCH}" '.branch == $branch and .db.ownerUser == $owner' \
  /tmp/v5_e6_response.json > /dev/null
expect_e6_status 200 POST /joe/explain "${E6_ALICE}" "${E6_MARKER_EXPLAIN}"
expect_e6_status 403 GET "/clone/${E6_B2_CLONE}" "${E6_BOB}"
wait_clone_gone "${E6_MAIN_SESS_CLONE}"

# A session clone that no session holds, as a crash between creating the clone and saving its session
# leaves it, is destroyed at the next start. The session is taken out of the file while the engine is down.
expect_e6_status 201 POST /joe/sessions "${E6_ALICE}" '{"branch":"main"}'
E6_UNUSED_SESS_ID=$(jq -er '.id' /tmp/v5_e6_response.json)
E6_UNUSED_CLONE=$(jq -er 'select(.clone_created) | .clone_id' /tmp/v5_e6_response.json)

# SIGKILL while a switch creates its clone: after the restart the session is still on its b2 clone, and
# the clone being created is gone from the engine and from ZFS.
curl -s -o /dev/null -X PATCH -H "Verification-Token: ${VERIFICATION_TOKEN}" -H "X-Forwarded-User-Email: ${E6_ALICE}" \
  -H "Content-Type: application/json" -d '{"branch":"main"}' "${BASE_URL}/joe/sessions/${E6_BRANCH_SESS_ID}" &
E6_SWITCH_PID=$!

E6_PENDING_CLONE=""
for _ in {1..300}; do
  E6_PENDING_CLONE=$(curl -fsS -H "Verification-Token: ${VERIFICATION_TOKEN}" "${BASE_URL}/clones" \
    | jq -r --arg cur "${E6_B2_CLONE}" \
      'first(.[] | select((.id | startswith("joe-clone-")) and .id != $cur and .status.code == "CREATING") | .id) // empty')
  if [[ -n "${E6_PENDING_CLONE}" ]]; then
    break
  fi
  sleep 0.05
done
if [[ -z "${E6_PENDING_CLONE}" ]]; then
  echo "ERROR: the clone of the switch to main was never observed in CREATING before SIGKILL" >&2
  wait "${E6_SWITCH_PID}" || true
  exit 1
fi

sudo docker kill "${DLE_SERVER_NAME}"
wait "${E6_SWITCH_PID}" || true
sudo cat "${metaDir}/joe_sessions.json" | jq --arg id "${E6_UNUSED_SESS_ID}" '.sessions |= map(select(.id != $id))' \
  > /tmp/v5_e6_sessions.json
jq -e --arg clone "${E6_UNUSED_CLONE}" '.session_clones | index($clone) != null' /tmp/v5_e6_sessions.json > /dev/null
sudo cp /tmp/v5_e6_sessions.json "${metaDir}/joe_sessions.json"
sudo docker start "${DLE_SERVER_NAME}"
start_log_follower
wait_engine_ok
wait_clone_ok "${E6_B2_CLONE}" > /dev/null

expect_e6_status 200 GET "/joe/sessions/${E6_BRANCH_SESS_ID}" "${E6_ALICE}"
jq -e --arg clone "${E6_B2_CLONE}" --arg branch "${E6_BRANCH}" '.clone_id == $clone and .branch == $branch' \
  /tmp/v5_e6_response.json > /dev/null
wait_clone_gone "${E6_PENDING_CLONE}"
expect_no_dataset "${E6_PENDING_CLONE}"
wait_clone_gone "${E6_UNUSED_CLONE}"
expect_no_dataset "${E6_UNUSED_CLONE}"
# the record goes once the clone is destroyed, which saves the file after /clones stops listing the clone.
E6_UNUSED_FORGOTTEN=""
for _ in {1..30}; do
  if sudo cat "${metaDir}/joe_sessions.json" \
    | jq -e --arg clone "${E6_UNUSED_CLONE}" '.session_clones | index($clone) == null' > /dev/null; then
    E6_UNUSED_FORGOTTEN="yes"
    break
  fi
  sleep 1
done
if [[ -z "${E6_UNUSED_FORGOTTEN}" ]]; then
  echo "ERROR: the Joe sessions file still records the destroyed session clone ${E6_UNUSED_CLONE}" >&2
  exit 1
fi
expect_e6_status 200 POST /joe/explain "${E6_ALICE}" "${E6_MARKER_EXPLAIN}"

expect_e6_status 204 DELETE "/joe/sessions/${E6_BRANCH_SESS_ID}" "${E6_ALICE}"
wait_clone_gone "${E6_B2_CLONE}"

### Step 12. Failure injection — SIGKILL mid-rewind and SIGKILL racing a checkpoint create, verify recovery on same DSN
PGPASSWORD="${CLONE_PASS}" psql "host=localhost port=${CLONE_PORT} user=${CLONE_USER} dbname=postgres" -v ON_ERROR_STOP=1 \
  -c "delete from public.orders where id <= 50;"

PENDING_REWIND_MARKER="${DLE_TEST_MOUNT_DIR}/${DLE_TEST_POOL_NAME}/branch/main/${CLONE_ID}/.dblab_pending_rewind_r0.json"

# Trigger rewind in background and wait until the engine records the pending-rewind marker before SIGKILL.
curl -s -X POST \
  -H "Verification-Token: ${VERIFICATION_TOKEN}" \
  -H "Content-Type: application/json" \
  "${BASE_URL}/clone/${CLONE_ID}/checkpoint/base_cp/rewind" > /dev/null 2>&1 &
INFLIGHT_REWIND_PID=$!

MARKER_SEEN=0
for _ in {1..150}; do
  if sudo test -f "${PENDING_REWIND_MARKER}"; then
    MARKER_SEEN=1
    break
  fi
  sleep 0.02
done
if [[ "${MARKER_SEEN}" -ne 1 ]]; then
  echo "ERROR: pending-rewind marker ${PENDING_REWIND_MARKER} was never observed before SIGKILL" >&2
  wait "${INFLIGHT_REWIND_PID}" || true
  exit 1
fi

sudo docker kill "${DLE_SERVER_NAME}"
wait "${INFLIGHT_REWIND_PID}" || true

sudo docker start "${DLE_SERVER_NAME}"
start_log_follower
wait_engine_ok

wait_clone_pg_ready() {
  local err_out=""
  for _ in {1..30}; do
    if err_out=$(PGPASSWORD="${CLONE_PASS}" psql -tAc "select 1" "host=localhost port=${CLONE_PORT} user=${CLONE_USER} dbname=postgres" 2>&1); then
      return 0
    fi
    sleep 1
  done
  echo "ERROR: clone Postgres on port ${CLONE_PORT} did not become ready; last error: ${err_out}" >&2
  sudo docker ps -a --filter "name=${CLONE_ID}" >&2 || true
  return 1
}

RECOVERED_CLONE=$(wait_clone_usable "${CLONE_ID}")
test "$(echo "${RECOVERED_CLONE}" | jq -er '.status.code')" != "FATAL"
echo "${RECOVERED_CLONE}" | jq -e '.status.message | contains("Rewind was interrupted")' > /dev/null
test "$(echo "${RECOVERED_CLONE}" | jq -er '.db.connStr')" = "${ORIG_CONNSTR}"
wait_clone_pg_ready

POST_KILL_COUNT=$(PGPASSWORD="${CLONE_PASS}" psql -tAc "select count(*) from public.orders" "host=localhost port=${CLONE_PORT} user=${CLONE_USER} dbname=postgres")
if [[ "${POST_KILL_COUNT}" -ne 450 && "${POST_KILL_COUNT}" -ne 500 ]]; then
  echo "ERROR: inconsistent row count after mid-rewind kill: ${POST_KILL_COUNT}" >&2
  exit 1
fi

# Send a checkpoint create in background and SIGKILL the engine while the request is racing. The create is a
# single `zfs snapshot -o dle:checkpoint=true ...` with no marker to wait for, so the kill may land before,
# during or after it; the HTTP status of the request is kept to tell which outcomes are acceptable.
MID_KILL_CP="mid_kill_cp"
CLONE_DATASET="${DLE_TEST_POOL_NAME}/branch/main/${CLONE_ID}/r0"
MID_KILL_SNAPSHOT="${CLONE_DATASET}@cp_${MID_KILL_CP}"

rm -f /tmp/v5_mid_kill_cp.json /tmp/v5_mid_kill_cp.http
curl -s -o /tmp/v5_mid_kill_cp.json -w '%{http_code}' -X POST \
  -H "Verification-Token: ${VERIFICATION_TOKEN}" \
  -H "Content-Type: application/json" \
  -d "{\"name\":\"${MID_KILL_CP}\"}" \
  "${BASE_URL}/clone/${CLONE_ID}/checkpoint" > /tmp/v5_mid_kill_cp.http 2>/dev/null &
INFLIGHT_CP_PID=$!
sleep 0.05
sudo docker kill "${DLE_SERVER_NAME}"
wait "${INFLIGHT_CP_PID}" || true

sudo docker start "${DLE_SERVER_NAME}"
start_log_follower
wait_engine_ok

RECOVERED_CLONE2=$(wait_clone_usable "${CLONE_ID}")
test "$(echo "${RECOVERED_CLONE2}" | jq -er '.status.code')" != "FATAL"
test "$(echo "${RECOVERED_CLONE2}" | jq -er '.db.connStr')" = "${ORIG_CONNSTR}"
wait_clone_pg_ready

CP_LIST_AFTER_KILL=$(curl -fsS -H "Verification-Token: ${VERIFICATION_TOKEN}" "${BASE_URL}/clone/${CLONE_ID}/checkpoints")
echo "${CP_LIST_AFTER_KILL}" | jq -e 'any(.[]; .name == "base_cp")' > /dev/null

# The checkpoint that raced the kill must be either fully present or absent: a ZFS snapshot carrying
# dle:checkpoint=true that the API lists with its name and snapshotId, or neither of the two.
CLONE_SNAPSHOTS=$(sudo zfs list -H -t snapshot -d 1 -o name,dle:checkpoint "${CLONE_DATASET}")

snapshot_checkpoint_prop() {
  printf '%s\n' "${CLONE_SNAPSHOTS}" | awk -F '\t' -v snap="$1" '$1 == snap { print $2 }'
}

# base_cp is known to exist, so reading it proves the listing covers the dataset the engine uses.
test "$(snapshot_checkpoint_prop "${CLONE_DATASET}@cp_base_cp")" = "true"

MID_KILL_HTTP=$(cat /tmp/v5_mid_kill_cp.http)
MID_KILL_ZFS_PROP=$(snapshot_checkpoint_prop "${MID_KILL_SNAPSHOT}")
MID_KILL_API_COUNT=$(echo "${CP_LIST_AFTER_KILL}" | jq --arg name "${MID_KILL_CP}" '[.[] | select(.name == $name)] | length')

fail_mid_kill_cp() {
  echo "ERROR: $1 (http=${MID_KILL_HTTP}, zfs dle:checkpoint='${MID_KILL_ZFS_PROP}', api entries=${MID_KILL_API_COUNT})" >&2
  echo "zfs snapshots of ${CLONE_DATASET}: ${CLONE_SNAPSHOTS}" >&2
  echo "api checkpoints: ${CP_LIST_AFTER_KILL}" >&2
  if [[ -s /tmp/v5_mid_kill_cp.json ]]; then
    cat /tmp/v5_mid_kill_cp.json >&2
  fi
  exit 1
}

case "${MID_KILL_ZFS_PROP}/${MID_KILL_API_COUNT}" in
  "true/1")
    echo "${CP_LIST_AFTER_KILL}" | jq -e --arg name "${MID_KILL_CP}" --arg snap "${MID_KILL_SNAPSHOT}" \
      'any(.[]; .name == $name and .snapshotId == $snap)' > /dev/null \
      || fail_mid_kill_cp "checkpoint ${MID_KILL_CP} is listed without the snapshotId ${MID_KILL_SNAPSHOT}"
    MID_KILL_CP_STATE="present"
    ;;
  "/0")
    MID_KILL_CP_STATE="absent"
    ;;
  *)
    fail_mid_kill_cp "checkpoint ${MID_KILL_CP} is in an inconsistent state after the kill"
    ;;
esac

# 201 means the engine acknowledged the create before the kill, so the checkpoint has to exist; 000 means the
# connection died with the engine and either state is acceptable. Any other status is a refused create, which
# never raced the kill.
case "${MID_KILL_HTTP}" in
  201)
    test "${MID_KILL_CP_STATE}" = "present" \
      || fail_mid_kill_cp "the engine acknowledged checkpoint ${MID_KILL_CP}, but it does not exist"
    jq -e --arg name "${MID_KILL_CP}" --arg snap "${MID_KILL_SNAPSHOT}" '.name == $name and .snapshotId == $snap' \
      /tmp/v5_mid_kill_cp.json > /dev/null \
      || fail_mid_kill_cp "unexpected response to the acknowledged checkpoint create"
    ;;
  000)
    ;;
  *)
    fail_mid_kill_cp "the checkpoint create was answered with an unexpected HTTP status"
    ;;
esac

echo "V5_SLICE1_MID_KILL_CP: http=${MID_KILL_HTTP} state=${MID_KILL_CP_STATE}"

# Final rewind to base_cp must still restore all 500 rows cleanly.
curl -fsS -X POST \
  -H "Verification-Token: ${VERIFICATION_TOKEN}" \
  -H "Content-Type: application/json" \
  "${BASE_URL}/clone/${CLONE_ID}/checkpoint/base_cp/rewind" > /dev/null

POST_RESTART_COUNT=$(PGPASSWORD="${CLONE_PASS}" psql -tAc "select count(*) from public.orders" "host=localhost port=${CLONE_PORT} user=${CLONE_USER} dbname=postgres")
test "${POST_RESTART_COUNT}" -eq 500

echo "SUCCESS: V5 Slice 1 E2E (checkpoints, rewind ${REWIND_MS}ms, diff, verify-migration with lock duration, data loss and concurrency, Joe explain/exec/format and timeout ${JOE_TIMEOUT_MS}ms, restricted 403, per-user 403 on clones and Joe sessions, Joe sessions across SIGKILL, Joe branch switch with SIGKILL mid-switch, mid-rewind SIGKILL recovery, SIGKILL racing a checkpoint create: ${MID_KILL_CP_STATE}) passed!"
report_migration_loop_test "executed"

stop_log_follower
sudo docker stop "${DLE_SERVER_NAME}"

### Finish. clean up
# shellcheck source=_cleanup.sh
source "${DIR}/_cleanup.sh"
