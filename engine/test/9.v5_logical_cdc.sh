#!/bin/bash
set -euxo pipefail

# End-to-end acceptance test for DBLab 5 Continuous Logical CDC + Unified Masking
# on real Docker + real PostgreSQL source & target + real dblab-server:
# - Partitioned tables (masking & exclusion inheritance on initial copy + live CDC, zero duplicates)
# - REPLICA IDENTITY FULL + json/jsonb/uuid/numeric/boolean/timestamptz/bytea + TOAST (>8KB)
# - GENERATED ALWAYS AS IDENTITY + GENERATED ALWAYS AS (...) STORED columns + table without PK
# - Row identity: NULL-key DELETE on a keyless table with a nullable unique column, REPLICA IDENTITY USING INDEX
# - Engine restart with CDC running: started with password references it restarts by itself and resumes from
#   its checkpoint; an embedded password comes back stopped; divergence (rows_not_found) survives the restart
# - force_resync keeps dynamic rules, truncates without CASCADE and clears the divergence of copied tables
# - Strong masking checks: masked IDs != source IDs, phones masked, live UPDATE mutates masked email,
#   PK update, DELETE on masked PK, TRUNCATE, drop_column, exclude_table
# - Restart safety: dynamic auto_obfuscate rule persists across stop/start (loyalty_note='offline-note'
#   stays masked and non-null), applied_lsn == confirmed_flush_lsn, events_applied == 1, and across
#   new slot names (loyalty_note/offline_code stay masked on the second and third slot)
# - Live DDL: CREATE TABLE mid-stream, typed ADD COLUMN (timestamptz, boolean), DROP COLUMN
# - A column dropped and added again in one transaction is new (masked, never raw); backlog rows of a column
#   dropped while the engine is down are applied without it and infer no rule for it
# - C6 fail_closed hold persists across stop/start until POST /cdc/approve-column
# - Teardown: POST /cdc/stop with drop_slot=true removes the slot on source

TAG=${TAG:-${CI_COMMIT_REF_SLUG:-"master"}}
IMAGE2TEST="registry.gitlab.com/postgres-ai/database-lab/dblab-server:${TAG}"
DLE_SERVER_NAME="dblab_server_v5_cdc_test"
CDC_NET="dblab_v5_cdc_net"
SRC_PG="dblab_v5_cdc_source"
DST_PG="dblab_v5_cdc_target"

export POSTGRES_VERSION="${POSTGRES_VERSION:-18}"
export DLE_SERVER_PORT="${DLE_SERVER_PORT:-12346}"
export DLE_PORT_POOL_FROM="${DLE_PORT_POOL_FROM:-9100}"
export DLE_PORT_POOL_TO="${DLE_PORT_POOL_TO:-9199}"
export DLE_TEST_MOUNT_DIR="/var/lib/test/dblab_mount"
export DLE_TEST_POOL_NAME="test_dblab_pool"

VERIFICATION_TOKEN="secret_v5_cdc_token"
DIR=${0%/*}

# The oldest PostgreSQL major this test runs on: the source needs max_slot_wal_keep_size and
# publish_via_partition_root (PostgreSQL 13), and the seed a stored generated column (PostgreSQL 12).
# .bash-test-base calls the script for every POSTGRES_VERSION of the matrix; an older one reports a
# skip instead of running.
V5_LOGICAL_CDC_MIN_MAJOR=13

# A skipped run and a completed run both say what they did, so the trace can be checked for it.
report_logical_cdc_test() {
  echo "V5_LOGICAL_CDC_RESULT: $1 postgres=${POSTGRES_VERSION}"
}

### Step 0. Decide whether this PostgreSQL version is covered. This runs before the prerequisites and
### the cleanup trap because it needs nothing but the version.
if [[ "${POSTGRES_VERSION}" -lt "${V5_LOGICAL_CDC_MIN_MAJOR}" ]]; then
  report_logical_cdc_test "skipped-version-not-supported"
  echo "SKIP: v5 logical CDC is exercised on PostgreSQL ${V5_LOGICAL_CDC_MIN_MAJOR} and newer only"
  exit 0
fi

cleanup_cdc() {
  local rc=$?
  if [[ "${rc}" -ne 0 ]]; then
    echo "=== CDC FAILURE DIAGNOSTICS (exit=${rc}) ===" >&2
    curl -s -H "Verification-Token: ${VERIFICATION_TOKEN}" "http://localhost:${DLE_SERVER_PORT}/cdc/status" >&2 || true
    echo "" >&2
    sudo docker logs --tail 40 "${DLE_SERVER_NAME}" >&2 || true
  fi
  sudo docker rm -f "${DLE_SERVER_NAME}" "${SRC_PG}" "${DST_PG}" >/dev/null 2>&1 || true
  sudo docker network rm "${CDC_NET}" >/dev/null 2>&1 || true
}
trap cleanup_cdc EXIT

### Step 1. Prepare host with Docker and file-backed ZFS pool
# shellcheck source=_prerequisites.ubuntu.sh
source "${DIR}/_prerequisites.ubuntu.sh"
# shellcheck source=_zfs.file.sh
source "${DIR}/_zfs.file.sh"

cleanup_cdc
sudo docker network create "${CDC_NET}"

### Step 2. Start real PostgreSQL source (wal_level=logical) and target containers
sudo docker run \
  --name "${SRC_PG}" \
  --network "${CDC_NET}" \
  --label dblab_test \
  --env POSTGRES_PASSWORD=srcpass \
  --env POSTGRES_DB=appdb \
  --detach \
  "postgres:${POSTGRES_VERSION}-alpine" \
  postgres -c wal_level=logical -c max_replication_slots=8 -c max_wal_senders=8 -c max_slot_wal_keep_size=256MB

sudo docker run \
  --name "${DST_PG}" \
  --network "${CDC_NET}" \
  --label dblab_test \
  --env POSTGRES_PASSWORD=dstpass \
  --env POSTGRES_DB=appdb \
  --detach \
  "postgres:${POSTGRES_VERSION}-alpine"

wait_pg() {
  local ctr="$1"
  local pw="$2"
  for _ in {1..120}; do
    if sudo docker exec -e "PGPASSWORD=${pw}" "${ctr}" psql -h 127.0.0.1 -U postgres -d appdb -c 'select 1' >/dev/null 2>&1; then
      return 0
    fi
    sleep 1
  done
  echo "ERROR: ${ctr} did not become ready" >&2
  return 1
}

wait_pg "${SRC_PG}" "srcpass"
wait_pg "${DST_PG}" "dstpass"

### Step 3. Seed source schema (standard, partitioned, REPLICA IDENTITY FULL, identity/generated, no-PK)
sudo docker exec -i "${SRC_PG}" psql -U postgres -d appdb -v ON_ERROR_STOP=1 <<'SQL'
create table public.users (
  id bigint primary key,
  email text not null,
  phone text not null,
  secret_token text not null
);

create table public.orders (
  id bigint primary key,
  user_id bigint not null references public.users(id),
  amount_cents int not null
);

create table public.audit_raw (
  id bigserial primary key,
  raw_payload text not null
);

-- Partitioned table with rule on parent + excluded partitioned table
create table public.events (
  id bigint not null,
  created_day date not null,
  actor_email text not null,
  secret_blob text not null,
  primary key (id, created_day)
) partition by range (created_day);

create table public.events_2026_11 partition of public.events
  for values from ('2026-11-01') to ('2026-12-01');

create table public.raw_events (
  id bigint not null,
  created_day date not null,
  payload text not null,
  primary key (id, created_day)
) partition by range (created_day);

create table public.raw_events_2026_11 partition of public.raw_events
  for values from ('2026-11-01') to ('2026-12-01');

-- REPLICA IDENTITY FULL with json, TOAST, uuid, numeric, boolean, timestamptz, bytea
create table public.profiles (
  id bigint primary key,
  email text not null,
  bio text not null,
  prefs json not null,
  ext_uid uuid not null,
  score numeric(10,2) not null,
  active boolean not null,
  seen_at timestamptz not null,
  raw_bytes bytea not null
);
alter table public.profiles replica identity full;

-- GENERATED ALWAYS AS IDENTITY + STORED generated column
create table public.items (
  id bigint generated always as identity primary key,
  label text not null,
  full_label text generated always as (label || '_tag') stored
);

-- Table without primary key (REPLICA IDENTITY FULL)
create table public.notes (
  body text not null
);
alter table public.notes replica identity full;

-- Table without primary key whose only unique index is on a nullable column (REPLICA IDENTITY FULL)
create table public.tags (
  code text unique,
  label text not null
);
alter table public.tags replica identity full;

-- REPLICA IDENTITY USING INDEX on a table that also has a primary key
create table public.devices (
  id bigint primary key,
  serial text not null,
  label text not null
);
create unique index devices_serial_key on public.devices (serial);
alter table public.devices replica identity using index devices_serial_key;

insert into public.tags (code, label) values (null, 'tag-a'), (null, 'tag-b'), ('T1', 'tag-c');
insert into public.devices (id, serial, label) values (1, 'SER-1', 'dev-one'), (2, 'SER-2', 'dev-two');

insert into public.users (id, email, phone, secret_token) values
  (1, 'alice@corp.io', '+1-415-555-0101', 'tok_live_alice_999'),
  (2, 'bob@corp.io',   '+1-415-555-0102', 'tok_live_bob_888');

insert into public.orders (id, user_id, amount_cents) values
  (10, 1, 2500),
  (11, 2, 4900);

insert into public.audit_raw (raw_payload) values ('top-secret-audit-1');

insert into public.events (id, created_day, actor_email, secret_blob) values
  (100, '2026-11-15', 'part.alice@corp.io', 'part_secret_1');

insert into public.raw_events (id, created_day, payload) values
  (200, '2026-11-15', 'raw_partition_secret');

insert into public.profiles (id, email, bio, prefs, ext_uid, score, active, seen_at, raw_bytes) values
  (1, 'prof@corp.io', repeat('X', 12000), '{"tier":"gold"}'::json, '11111111-1111-1111-1111-111111111111', 42.50, true, '2026-11-20T12:00:00Z', E'\\xdeadbeef');

insert into public.items (label) values ('alpha');
insert into public.notes (body) values ('first-note');
SQL

sudo docker exec -i "${DST_PG}" psql -U postgres -d appdb -v ON_ERROR_STOP=1 <<'SQL'
-- Target omits dropped columns secret_token and secret_blob intentionally.
create table public.users (
  id bigint primary key,
  email text not null,
  phone text not null
);

create table public.orders (
  id bigint primary key,
  user_id bigint not null references public.users(id),
  amount_cents int not null
);

create table public.audit_raw (
  id bigserial primary key,
  raw_payload text not null
);

create table public.events (
  id bigint not null,
  created_day date not null,
  actor_email text not null,
  primary key (id, created_day)
) partition by range (created_day);

create table public.events_2026_11 partition of public.events
  for values from ('2026-11-01') to ('2026-12-01');

create table public.raw_events (
  id bigint not null,
  created_day date not null,
  payload text not null,
  primary key (id, created_day)
) partition by range (created_day);

create table public.raw_events_2026_11 partition of public.raw_events
  for values from ('2026-11-01') to ('2026-12-01');

create table public.profiles (
  id bigint primary key,
  email text not null,
  bio text not null,
  prefs json not null,
  ext_uid uuid not null,
  score numeric(10,2) not null,
  active boolean not null,
  seen_at timestamptz not null,
  raw_bytes bytea not null
);

create table public.items (
  id bigint generated always as identity primary key,
  label text not null,
  full_label text generated always as (label || '_tag') stored
);

create table public.notes (
  body text not null
);

create table public.tags (
  code text unique,
  label text not null
);

create table public.devices (
  id bigint primary key,
  serial text not null unique,
  label text not null
);
SQL

### Step 4. Launch real dblab-server on CDC_NET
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
seed_ready() {
  sudo docker exec dblab_pg_initdb psql -h 127.0.0.1 -U postgres -c 'select 1' >/dev/null 2>&1
}

for _ in {1..120}; do
  seed_ready && break
  sleep 1
done
seed_ready || { echo "ERROR: seed Postgres never became ready" >&2; exit 1; }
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

sudo docker run \
  --name "${DLE_SERVER_NAME}" \
  --network "${CDC_NET}" \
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
  --env "DBLAB_CDC_SOURCE_PASSWORD=srcpass" \
  --env "DBLAB_CDC_TARGET_PASSWORD=dstpass" \
  --env "DBLAB_MASKING_SALT_CI=ci-deterministic-salt-2026" \
  --detach \
  "${IMAGE2TEST}"

BASE_URL="http://localhost:${DLE_SERVER_PORT}"

for _ in {1..180}; do
  STATUS=$(curl --silent --header "Verification-Token: ${VERIFICATION_TOKEN}" "${BASE_URL}/status" | jq -r '.retrieving.status // empty' || true)
  if [[ "${STATUS}" == "finished" ]]; then
    break
  fi
  sleep 1
done
test "${STATUS}" = "finished"

wait_cdc_state() {
  local want="$1"
  local cur=""
  for _ in {1..60}; do
    cur=$(curl -fsS -H "Verification-Token: ${VERIFICATION_TOKEN}" "${BASE_URL}/cdc/status" | jq -r '.state // empty')
    if [[ "${cur}" == "${want}" ]]; then
      return 0
    fi
    sleep 1
  done
  echo "ERROR: expected CDC state=${want}, got ${cur}" >&2
  curl -s -H "Verification-Token: ${VERIFICATION_TOKEN}" "${BASE_URL}/cdc/status" >&2
  return 1
}

### Step 5. Start continuous masked CDC (HTTP 202 async start) and wait for streaming
MASKING_YAML=$(cat <<'YAML'
version: "1"
salt_env: DBLAB_MASKING_SALT_CI
new_column_policy: auto_obfuscate
rules:
  - table: public.users
    column: id
    transform: deterministic_fk_hash
    fk_group: user_pk
  - table: public.orders
    column: user_id
    transform: deterministic_fk_hash
    fk_group: user_pk
  - table: public.users
    column: email
    transform: format_preserving_email
    domain: masked.invalid
  - table: public.users
    column: phone
    transform: format_preserving_phone
  - table: public.users
    column: secret_token
    transform: drop_column
  - table: public.audit_raw
    transform: exclude_table
  - table: public.events
    column: actor_email
    transform: format_preserving_email
    domain: masked.invalid
  - table: public.events
    column: secret_blob
    transform: drop_column
  - table: public.raw_events
    transform: exclude_table
  - table: public.profiles
    column: email
    transform: format_preserving_email
    domain: masked.invalid
YAML
)

START_PAYLOAD=$(jq -n \
  --arg src "postgres://postgres@${SRC_PG}:5432/appdb?sslmode=disable" \
  --arg dst "postgres://postgres@${DST_PG}:5432/appdb?sslmode=disable" \
  --arg pool "${DLE_TEST_POOL_NAME}" \
  --arg yaml "${MASKING_YAML}" \
  '{
    source_dsn: $src,
    target_dsn: $dst,
    pool: $pool,
    source_password_env: "DBLAB_CDC_SOURCE_PASSWORD",
    target_password_env: "DBLAB_CDC_TARGET_PASSWORD",
    slot_name: "dblab_ci_cdc_slot",
    publication_name: "dblab_ci_cdc_pub",
    create_publication: true,
    create_slot: true,
    install_ddl_trigger: true,
    run_initial_copy: true,
    slot_poll_seconds: 1,
    masking_config_yaml: $yaml
  }')

START_HTTP=$(curl -s -o /tmp/cdc_start.json -w '%{http_code}' -X POST \
  -H "Verification-Token: ${VERIFICATION_TOKEN}" \
  -H "Content-Type: application/json" \
  -d "${START_PAYLOAD}" \
  "${BASE_URL}/cdc/start")
test "${START_HTTP}" -eq 202

wait_cdc_state "streaming"

# Duplicate start must return HTTP 409 Conflict.
DUP_HTTP=$(curl -s -o /dev/null -w '%{http_code}' -X POST \
  -H "Verification-Token: ${VERIFICATION_TOKEN}" \
  -H "Content-Type: application/json" \
  -d "${START_PAYLOAD}" \
  "${BASE_URL}/cdc/start")
test "${DUP_HTTP}" -eq 409

### Step 6. Strong initial copy assertions (masked IDs/phones/emails, partitions, REPLICA IDENTITY FULL, identity/generated, no-PK)
INIT_JOIN=$(sudo docker exec "${DST_PG}" psql -U postgres -d appdb -tAc "select count(*) from public.orders as o join public.users as u on u.id = o.user_id")
test "${INIT_JOIN}" -eq 2

# Verify deterministic_fk_hash actually changed the IDs (not identity).
RAW_ID_LEAK=$(sudo docker exec "${DST_PG}" psql -U postgres -d appdb -tAc "select count(*) from public.users where id in (1, 2)")
test "${RAW_ID_LEAK}" -eq 0

RAW_EMAIL_LEAK=$(sudo docker exec "${DST_PG}" psql -U postgres -d appdb -tAc "select count(*) from public.users where email like '%corp.io%'")
test "${RAW_EMAIL_LEAK}" -eq 0

RAW_PHONE_LEAK=$(sudo docker exec "${DST_PG}" psql -U postgres -d appdb -tAc "select count(*) from public.users where phone like '%415-555%'")
test "${RAW_PHONE_LEAK}" -eq 0

AUDIT_ROWS=$(sudo docker exec "${DST_PG}" psql -U postgres -d appdb -tAc "select count(*) from public.audit_raw")
test "${AUDIT_ROWS}" -eq 0

# Partitioned table: 1 masked row (no duplicate), 0 raw emails, 0 rows in excluded partitioned table.
EVENT_COUNT=$(sudo docker exec "${DST_PG}" psql -U postgres -d appdb -tAc "select count(*) from public.events")
test "${EVENT_COUNT}" -eq 1
EVENT_MASKED=$(sudo docker exec "${DST_PG}" psql -U postgres -d appdb -tAc "select count(*) from public.events where actor_email like '%@masked.invalid'")
test "${EVENT_MASKED}" -eq 1
RAW_EVENT_COUNT=$(sudo docker exec "${DST_PG}" psql -U postgres -d appdb -tAc "select count(*) from public.raw_events")
test "${RAW_EVENT_COUNT}" -eq 0

# REPLICA IDENTITY FULL + GENERATED ALWAYS + no-PK copied cleanly.
PROF_MASKED=$(sudo docker exec "${DST_PG}" psql -U postgres -d appdb -tAc "select count(*) from public.profiles where email like '%@masked.invalid' and length(bio) = 12000")
test "${PROF_MASKED}" -eq 1
ITEM_GEN=$(sudo docker exec "${DST_PG}" psql -U postgres -d appdb -tAc "select full_label from public.items limit 1")
test "${ITEM_GEN}" = "alpha_tag"
NOTE_CNT=$(sudo docker exec "${DST_PG}" psql -U postgres -d appdb -tAc "select count(*) from public.notes where body = 'first-note'")
test "${NOTE_CNT}" -eq 1
TAG_CNT=$(sudo docker exec "${DST_PG}" psql -U postgres -d appdb -tAc "select count(*) from public.tags")
test "${TAG_CNT}" -eq 3
DEVICE_CNT=$(sudo docker exec "${DST_PG}" psql -U postgres -d appdb -tAc "select count(*) from public.devices")
test "${DEVICE_CNT}" -eq 2

# Capture masked email of user 1 (via order 10) before live UPDATE.
USER1_EMAIL_BEFORE=$(sudo docker exec "${DST_PG}" psql -U postgres -d appdb -tAc "select u.email from public.users as u join public.orders as o on o.user_id = u.id where o.id = 10")
test -n "${USER1_EMAIL_BEFORE}"

### Step 7. Stream live DML across standard, partitioned, REPLICA IDENTITY FULL (unchanged TOAST + json), identity/generated, PK UPDATE, DELETE, single-tuple PK-less DELETE, TRUNCATE
sudo docker exec -i "${SRC_PG}" psql -U postgres -d appdb -v ON_ERROR_STOP=1 <<'SQL'
insert into public.users (id, email, phone, secret_token)
  values (3, 'carol@corp.io', '+1-415-555-0103', 'tok_live_carol_777');
insert into public.users (id, email, phone, secret_token)
  values (9, 'pkmove@corp.io', '+1-415-555-0109', 'tok_live_pkmove_999');
update public.users set id = 99 where id = 9;
insert into public.orders (id, user_id, amount_cents)
  values (12, 3, 9900);
update public.users set email = 'alice.updated@corp.io' where id = 1;
delete from public.orders where id = 11;
insert into public.audit_raw (raw_payload) values ('live-excluded-secret');
insert into public.events (id, created_day, actor_email, secret_blob)
  values (101, '2026-11-20', 'part.bob@corp.io', 'part_secret_2');
insert into public.raw_events (id, created_day, payload)
  values (201, '2026-11-20', 'raw_part_live');
update public.profiles set email = 'prof.new@corp.io' where id = 1;
insert into public.items (label) values ('beta');
delete from public.tags where code is null and label = 'tag-a';
update public.devices set label = 'dev-one-renamed' where id = 1;
update public.devices set serial = 'SER-2B' where id = 2;
insert into public.devices (id, serial, label) values (3, 'SER-3', 'dev-three');
delete from public.devices where id = 3;
truncate table public.notes;
insert into public.notes (body) values ('dup-note'), ('dup-note');
delete from public.notes where ctid = (select ctid from public.notes where body = 'dup-note' limit 1);
SQL

for _ in {1..30}; do
  NOTES_AFTER=$(sudo docker exec "${DST_PG}" psql -U postgres -d appdb -tAc "select count(*) from public.notes where body = 'dup-note'")
  USERS_NOW=$(sudo docker exec "${DST_PG}" psql -U postgres -d appdb -tAc "select count(*) from public.users")
  if [[ "${NOTES_AFTER}" -eq 1 && "${USERS_NOW}" -eq 4 ]]; then
    break
  fi
  sleep 1
done

test "${USERS_NOW}" -eq 4
# Duplicate-row PK-less DELETE must delete exactly 1 of the 2 identical rows (matching PG native semantics).
test "${NOTES_AFTER}" -eq 1
# Verify PK update (9 -> 99) never leaked raw IDs 9 or 99 on target.
PK_UPDATE_LEAK=$(sudo docker exec "${DST_PG}" psql -U postgres -d appdb -tAc "select count(*) from public.users where id in (9, 99)")
test "${PK_UPDATE_LEAK}" -eq 0

USER1_EMAIL_AFTER=$(sudo docker exec "${DST_PG}" psql -U postgres -d appdb -tAc "select u.email from public.users as u join public.orders as o on o.user_id = u.id where o.id = 10")
test "${USER1_EMAIL_AFTER}" != "${USER1_EMAIL_BEFORE}"
echo "${USER1_EMAIL_AFTER}" | grep -q '@masked.invalid'

LIVE_EVENTS=$(sudo docker exec "${DST_PG}" psql -U postgres -d appdb -tAc "select count(*) from public.events where actor_email like '%@masked.invalid'")
test "${LIVE_EVENTS}" -eq 2
LIVE_RAW_EVENTS=$(sudo docker exec "${DST_PG}" psql -U postgres -d appdb -tAc "select count(*) from public.raw_events")
test "${LIVE_RAW_EVENTS}" -eq 0

# Unchanged TOAST bio (12000 bytes) preserved after REPLICA IDENTITY FULL UPDATE!
PROF_BIO_LEN=$(sudo docker exec "${DST_PG}" psql -U postgres -d appdb -tAc "select length(bio) from public.profiles where id = 1")
test "${PROF_BIO_LEN}" -eq 12000

ITEMS_CNT=$(sudo docker exec "${DST_PG}" psql -U postgres -d appdb -tAc "select count(*) from public.items where full_label = 'beta_tag'")
test "${ITEMS_CNT}" -eq 1

# Keyless table with a nullable unique column: the NULL-key DELETE removes exactly the one matching row.
TAG_NULL_LEFT=$(sudo docker exec "${DST_PG}" psql -U postgres -d appdb -tAc "select count(*) from public.tags where code is null")
test "${TAG_NULL_LEFT}" -eq 1
TAG_A_LEFT=$(sudo docker exec "${DST_PG}" psql -U postgres -d appdb -tAc "select count(*) from public.tags where label = 'tag-a'")
test "${TAG_A_LEFT}" -eq 0

# REPLICA IDENTITY USING INDEX: rows are found by the index key the source sends, not by the primary key.
DEV_RENAMED=$(sudo docker exec "${DST_PG}" psql -U postgres -d appdb -tAc "select count(*) from public.devices where serial = 'SER-1' and label = 'dev-one-renamed'")
test "${DEV_RENAMED}" -eq 1
DEV_KEY_MOVED=$(sudo docker exec "${DST_PG}" psql -U postgres -d appdb -tAc "select count(*) from public.devices where serial = 'SER-2B'")
test "${DEV_KEY_MOVED}" -eq 1
DEV_OLD_KEY=$(sudo docker exec "${DST_PG}" psql -U postgres -d appdb -tAc "select count(*) from public.devices where serial in ('SER-2', 'SER-3')")
test "${DEV_OLD_KEY}" -eq 0
curl -fsS -H "Verification-Token: ${VERIFICATION_TOKEN}" "${BASE_URL}/cdc/status" | jq -e '(.rows_not_found // 0) == 0' >/dev/null

### Step 8. Live DDL: typed ADD COLUMN, new child partition, new non-public schema + bounded varchar/inet/numeric, partitioned ALTER, DROP COLUMN
sudo docker exec -i "${SRC_PG}" psql -U postgres -d appdb -v ON_ERROR_STOP=1 <<'SQL'
alter table public.users add column loyalty_note text;
alter table public.users add column checked_at timestamptz;
alter table public.users add column is_flagged boolean;
insert into public.users (id, email, phone, secret_token, loyalty_note, checked_at, is_flagged)
  values (4, 'dave@corp.io', '+1-415-555-0104', 'tok_live_dave_666', 'vip-secret-plaintext', '2026-11-27T11:11:11Z', true);
create table public.new_widgets (id bigint primary key, label text);
insert into public.new_widgets (id, label) values (1, 'raw-widget-secret');
alter table public.users drop column is_flagged;

-- Add a new monthly partition mid-stream and insert into it via the partitioned parent!
create table public.events_2026_12 partition of public.events
  for values from ('2026-12-01') to ('2027-01-01');
alter table public.events add column trace_id text;
insert into public.events (id, created_day, actor_email, secret_blob, trace_id)
  values (102, '2026-12-15', 'part.dec@corp.io', 'part_secret_dec', 'raw-trace-dec');

-- Create a new non-public schema + table with bounded varchar(8), inet, and numeric(4,2).
create schema billing;
create table billing.invoices (
  id bigint primary key,
  customer_email text not null,
  short_tag varchar(8) not null,
  client_ip inet not null,
  rate numeric(4,2) not null
);
insert into billing.invoices (id, customer_email, short_tag, client_ip, rate)
  values (1, 'bill@corp.io', 'VIPTAG01', '10.20.30.40', 12.34);
SQL

for _ in {1..30}; do
  WIDGET_CNT=$(sudo docker exec "${DST_PG}" psql -U postgres -d appdb -tAc "select count(*) from public.new_widgets" 2>/dev/null || echo 0)
  HAS_FLAGGED=$(sudo docker exec "${DST_PG}" psql -U postgres -d appdb -tAc "select count(*) from information_schema.columns where table_schema='public' and table_name='users' and column_name='is_flagged'")
  DEC_PART_CNT=$(sudo docker exec "${DST_PG}" psql -U postgres -d appdb -tAc "select count(*) from public.events_2026_12" 2>/dev/null || echo 0)
  INV_CNT=$(sudo docker exec "${DST_PG}" psql -U postgres -d appdb -tAc "select count(*) from billing.invoices" 2>/dev/null || echo 0)
  if [[ "${WIDGET_CNT}" -eq 1 && "${HAS_FLAGGED}" -eq 0 && "${DEC_PART_CNT}" -eq 1 && "${INV_CNT}" -eq 1 ]]; then
    break
  fi
  sleep 1
done

test "${WIDGET_CNT}" -eq 1
test "${HAS_FLAGGED}" -eq 0
test "${DEC_PART_CNT}" -eq 1
test "${INV_CNT}" -eq 1

RAW_WIDGET_LEAK=$(sudo docker exec "${DST_PG}" psql -U postgres -d appdb -tAc "select count(*) from public.new_widgets where label = 'raw-widget-secret'")
test "${RAW_WIDGET_LEAK}" -eq 0

# New partition must inherit parent masking & obfuscate newly added trace_id column.
DEC_MASKED=$(sudo docker exec "${DST_PG}" psql -U postgres -d appdb -tAc "select count(*) from public.events_2026_12 where actor_email like '%@masked.invalid' and trace_id is not null and trace_id <> 'raw-trace-dec'")
test "${DEC_MASKED}" -eq 1

# Non-public schema table must auto-obfuscate email, varchar(8), inet, and numeric(4,2) cleanly.
INV_MASKED=$(sudo docker exec "${DST_PG}" psql -U postgres -d appdb -tAc "select count(*) from billing.invoices where customer_email <> 'bill@corp.io' and short_tag <> 'VIPTAG01' and length(short_tag) <= 8 and host(client_ip) like '198.51.100.%' and rate <> 12.34")
test "${INV_MASKED}" -eq 1

# Assert loyalty_note and checked_at are non-null AND obfuscated (not raw).
DAVE_MASKED_NOTE=$(sudo docker exec "${DST_PG}" psql -U postgres -d appdb -tAc "select count(*) from public.users where loyalty_note is not null and loyalty_note <> 'vip-secret-plaintext'")
test "${DAVE_MASKED_NOTE}" -eq 1

DAVE_MASKED_TS=$(sudo docker exec "${DST_PG}" psql -U postgres -d appdb -tAc "select count(*) from public.users where checked_at is not null and checked_at <> '2026-11-27T11:11:11Z'::timestamptz")
test "${DAVE_MASKED_TS}" -eq 1

### Step 9. Stop CDC, run offline DDL + insert while stopped, restart CDC -> verify dynamic rule persisted + offline DDL applied + checkpoint resumed
curl -fsS -X POST -H "Verification-Token: ${VERIFICATION_TOKEN}" "${BASE_URL}/cdc/stop" | jq -e '.running == false' >/dev/null

sudo docker exec -i "${SRC_PG}" psql -U postgres -d appdb -v ON_ERROR_STOP=1 <<'SQL'
alter table public.users add column offline_code varchar(6);
insert into public.users (id, email, phone, secret_token, loyalty_note, checked_at, offline_code)
  values (5, 'eve@corp.io', '+1-415-555-0105', 'tok_live_eve_555', 'offline-note', '2026-11-27T12:12:12Z', 'OFF123');
SQL

RESUME_PAYLOAD=$(echo "${START_PAYLOAD}" | jq '.run_initial_copy = false')
RESUME_HTTP=$(curl -s -o /dev/null -w '%{http_code}' -X POST \
  -H "Verification-Token: ${VERIFICATION_TOKEN}" \
  -H "Content-Type: application/json" \
  -d "${RESUME_PAYLOAD}" \
  "${BASE_URL}/cdc/start")
test "${RESUME_HTTP}" -eq 202
wait_cdc_state "streaming"

for _ in {1..30}; do
  USERS_AFTER=$(sudo docker exec "${DST_PG}" psql -U postgres -d appdb -tAc "select count(*) from public.users")
  if [[ "${USERS_AFTER}" -eq 6 ]]; then
    break
  fi
  sleep 1
done
test "${USERS_AFTER}" -eq 6

# CRITICAL check: offline-note and offline_code MUST both be obfuscated (not raw and not null) after restart!
RAW_OFFLINE_LEAK=$(sudo docker exec "${DST_PG}" psql -U postgres -d appdb -tAc "select count(*) from public.users where loyalty_note = 'offline-note' or offline_code = 'OFF123'")
test "${RAW_OFFLINE_LEAK}" -eq 0
MASKED_NOTES_TOTAL=$(sudo docker exec "${DST_PG}" psql -U postgres -d appdb -tAc "select count(*) from public.users where loyalty_note is not null and loyalty_note not in ('vip-secret-plaintext', 'offline-note')")
test "${MASKED_NOTES_TOTAL}" -eq 2
MASKED_OFFLINE_CODE=$(sudo docker exec "${DST_PG}" psql -U postgres -d appdb -tAc "select count(*) from public.users where offline_code is not null and offline_code <> 'OFF123' and length(offline_code) <= 6")
test "${MASKED_OFFLINE_CODE}" -eq 1
RAW_EMAIL_AFTER_RESTART=$(sudo docker exec "${DST_PG}" psql -U postgres -d appdb -tAc "select count(*) from public.users where email like '%corp.io%'")
test "${RAW_EMAIL_AFTER_RESTART}" -eq 0

# Verify checkpoint resumed cleanly: events_applied == 1 and applied_lsn matches confirmed_flush_lsn.
CDC_RESUME_ST=$(curl -fsS -H "Verification-Token: ${VERIFICATION_TOKEN}" "${BASE_URL}/cdc/status")
echo "${CDC_RESUME_ST}" | jq -e '.events_applied == 1' >/dev/null
APPLIED_LSN=$(echo "${CDC_RESUME_ST}" | jq -r '.applied_lsn')
test -n "${APPLIED_LSN}"
CONFIRMED_LSN=""
for _ in {1..15}; do
  CONFIRMED_LSN=$(sudo docker exec "${SRC_PG}" psql -U postgres -d appdb -tAc "select confirmed_flush_lsn::text from pg_replication_slots where slot_name = 'dblab_ci_cdc_slot'")
  if [[ "${APPLIED_LSN}" == "${CONFIRMED_LSN}" ]]; then
    break
  fi
  sleep 1
done
test "${APPLIED_LSN}" = "${CONFIRMED_LSN}"

### Step 9b. Divergence survives an engine restart; CDC started with password references restarts by itself and resumes from its checkpoint
# Remove a row on the target behind CDC's back, then update it on the source: the change finds no row and is counted.
sudo docker exec "${DST_PG}" psql -U postgres -d appdb -v ON_ERROR_STOP=1 -c "delete from public.devices where serial = 'SER-1'"
sudo docker exec "${SRC_PG}" psql -U postgres -d appdb -v ON_ERROR_STOP=1 -c "update public.devices set label = 'dev-one-again' where id = 1"
for _ in {1..30}; do
  ROWS_NOT_FOUND=$(curl -fsS -H "Verification-Token: ${VERIFICATION_TOKEN}" "${BASE_URL}/cdc/status" | jq -r '.rows_not_found // 0')
  if [[ "${ROWS_NOT_FOUND}" -eq 1 ]]; then
    break
  fi
  sleep 1
done
test "${ROWS_NOT_FOUND}" -eq 1

sudo docker restart "${DLE_SERVER_NAME}"

sudo docker exec -i "${SRC_PG}" psql -U postgres -d appdb -v ON_ERROR_STOP=1 <<'SQL'
insert into public.orders (id, user_id, amount_cents) values (13, 3, 1300);
SQL

# No POST /cdc/start: the engine starts CDC again from the stored state.
RESTART_STATE=""
for _ in {1..180}; do
  RESTART_STATE=$(curl --silent --header "Verification-Token: ${VERIFICATION_TOKEN}" "${BASE_URL}/cdc/status" | jq -r '.state // empty' || true)
  if [[ "${RESTART_STATE}" == "streaming" ]]; then
    break
  fi
  sleep 1
done
test "${RESTART_STATE}" = "streaming"

for _ in {1..30}; do
  ORDERS_AFTER_RESTART=$(sudo docker exec "${DST_PG}" psql -U postgres -d appdb -tAc "select count(*) from public.orders")
  if [[ "${ORDERS_AFTER_RESTART}" -eq 3 ]]; then
    break
  fi
  sleep 1
done
test "${ORDERS_AFTER_RESTART}" -eq 3

# The divergence is read back from the target after the restart.
curl -fsS -H "Verification-Token: ${VERIFICATION_TOKEN}" "${BASE_URL}/cdc/status" | jq -e '.rows_not_found == 1 and (.pending_resync_tables | index("public.devices") != null)' >/dev/null

# The restart resumed from the checkpoint: no copy ran, so the row removed on the target is still missing.
curl -fsS -H "Verification-Token: ${VERIFICATION_TOKEN}" "${BASE_URL}/cdc/status" | jq -e '(.initial_copy_completed // false) == false and ((.initial_rows_applied // 0) == 0)' >/dev/null
SER1_AFTER_RESTART=$(sudo docker exec "${DST_PG}" psql -U postgres -d appdb -tAc "select count(*) from public.devices where serial = 'SER-1'")
test "${SER1_AFTER_RESTART}" -eq 0

# The stored state keeps the variable names and never a password or the masking salt.
sudo test -f "${metaDir}/cdc.json"
sudo jq -e '.running == true and (.omitted_secrets // [] | length == 0) and .start.source_password_env == "DBLAB_CDC_SOURCE_PASSWORD"' "${metaDir}/cdc.json" >/dev/null
STATE_FILE_LEAK=$(sudo grep -c -e 'srcpass' -e 'dstpass' -e 'ci-deterministic-salt-2026' "${metaDir}/cdc.json" || true)
test "${STATE_FILE_LEAK}" -eq 0

# A start request that embeds the password still works, and after a restart comes back stopped naming the reference to use.
EMBEDDED_PAYLOAD=$(echo "${RESUME_PAYLOAD}" | jq \
  --arg src "postgres://postgres:srcpass@${SRC_PG}:5432/appdb?sslmode=disable" \
  --arg dst "postgres://postgres:dstpass@${DST_PG}:5432/appdb?sslmode=disable" \
  '.source_dsn = $src | .target_dsn = $dst | del(.source_password_env, .target_password_env)')
curl -fsS -X POST -H "Verification-Token: ${VERIFICATION_TOKEN}" "${BASE_URL}/cdc/stop" >/dev/null
EMBEDDED_HTTP=$(curl -s -o /dev/null -w '%{http_code}' -X POST \
  -H "Verification-Token: ${VERIFICATION_TOKEN}" \
  -H "Content-Type: application/json" \
  -d "${EMBEDDED_PAYLOAD}" \
  "${BASE_URL}/cdc/start")
test "${EMBEDDED_HTTP}" -eq 202
wait_cdc_state "streaming"

sudo docker restart "${DLE_SERVER_NAME}"

RESTART_STATE=""
for _ in {1..180}; do
  RESTART_STATE=$(curl --silent --header "Verification-Token: ${VERIFICATION_TOKEN}" "${BASE_URL}/cdc/status" | jq -r '.state // empty' || true)
  if [[ "${RESTART_STATE}" == "stopped" ]]; then
    break
  fi
  sleep 1
done
test "${RESTART_STATE}" = "stopped"
curl -fsS -H "Verification-Token: ${VERIFICATION_TOKEN}" "${BASE_URL}/cdc/status" | jq -e '(.running == false) and (.last_error | contains("source_password_env"))' >/dev/null
STATE_FILE_LEAK=$(sudo grep -c -e 'srcpass' -e 'dstpass' -e 'ci-deterministic-salt-2026' "${metaDir}/cdc.json" || true)
test "${STATE_FILE_LEAK}" -eq 0

RESTART_HTTP=$(curl -s -o /dev/null -w '%{http_code}' -X POST \
  -H "Verification-Token: ${VERIFICATION_TOKEN}" \
  -H "Content-Type: application/json" \
  -d "${RESUME_PAYLOAD}" \
  "${BASE_URL}/cdc/start")
test "${RESTART_HTTP}" -eq 202
wait_cdc_state "streaming"

### Step 9c. A column dropped and added again in one transaction is a new column: masked by new_column_policy, never raw
# profiles.bio is a baseline column (copied as is). Re-added under the same name it is another column (new attnum).
sudo docker exec -i "${SRC_PG}" psql -U postgres -d appdb -v ON_ERROR_STOP=1 <<'SQL'
begin;
alter table public.profiles drop column bio;
alter table public.profiles add column bio text;
update public.profiles set bio = 'raw-bio-after-readd' where id = 1;
commit;
SQL

READDED_BIO=""
for _ in {1..30}; do
  # the update has landed once the old 12000-byte bio is replaced; the new value is masked (or nullified), never raw.
  READDED_BIO=$(sudo docker exec "${DST_PG}" psql -U postgres -d appdb -tAc "select count(*) from public.profiles where id = 1 and bio is distinct from repeat('X', 12000) and bio is distinct from 'raw-bio-after-readd'")
  if [[ "${READDED_BIO}" -eq 1 ]]; then
    break
  fi
  sleep 1
done
test "${READDED_BIO}" -eq 1
RAW_READDED_BIO=$(sudo docker exec "${DST_PG}" psql -U postgres -d appdb -tAc "select count(*) from public.profiles where bio = 'raw-bio-after-readd'")
test "${RAW_READDED_BIO}" -eq 0
curl -fsS -H "Verification-Token: ${VERIFICATION_TOKEN}" "${BASE_URL}/cdc/status" | jq -e '.state == "streaming" and (.pending_resync_tables | index("public.profiles") != null)' >/dev/null

### Step 9d. A column dropped while the engine is down: its backlog values are left out and infer no rule
sudo docker exec "${SRC_PG}" psql -U postgres -d appdb -v ON_ERROR_STOP=1 -c "alter table public.devices add column note text"
NOTE_ON_TARGET=""
for _ in {1..30}; do
  NOTE_ON_TARGET=$(sudo docker exec "${DST_PG}" psql -U postgres -d appdb -tAc "select count(*) from information_schema.columns where table_schema = 'public' and table_name = 'devices' and column_name = 'note'")
  if [[ "${NOTE_ON_TARGET}" -eq 1 ]]; then
    break
  fi
  sleep 1
done
test "${NOTE_ON_TARGET}" -eq 1

sudo docker stop "${DLE_SERVER_NAME}"

sudo docker exec -i "${SRC_PG}" psql -U postgres -d appdb -v ON_ERROR_STOP=1 <<'SQL'
insert into public.devices (id, serial, label, note) values (3, 'SER-3', 'dev-three', 'raw-note-before-drop');
alter table public.devices drop column note;
SQL

sudo docker start "${DLE_SERVER_NAME}"

RESTART_STATE=""
for _ in {1..180}; do
  RESTART_STATE=$(curl --silent --header "Verification-Token: ${VERIFICATION_TOKEN}" "${BASE_URL}/cdc/status" | jq -r '.state // empty' || true)
  if [[ "${RESTART_STATE}" == "streaming" ]]; then
    break
  fi
  sleep 1
done
test "${RESTART_STATE}" = "streaming"

DEVICE3=""
for _ in {1..30}; do
  DEVICE3=$(sudo docker exec "${DST_PG}" psql -U postgres -d appdb -tAc "select count(*) from public.devices where serial = 'SER-3'")
  if [[ "${DEVICE3}" -eq 1 ]]; then
    break
  fi
  sleep 1
done
test "${DEVICE3}" -eq 1
RAW_NOTE=$(sudo docker exec "${DST_PG}" psql -U postgres -d appdb -tAc "select count(*) from public.devices where note = 'raw-note-before-drop'")
test "${RAW_NOTE}" -eq 0
NOTE_RULE=$(sudo docker exec "${DST_PG}" psql -U postgres -d appdb -tAc "select count(*) from _dblab_cdc.masking_state where coalesce(state_json->'dynamic_rules'->'public.devices', '{}'::jsonb) ? 'note' or coalesce(state_json->'held_columns'->'public.devices', '{}'::jsonb) ? 'note'")
test "${NOTE_RULE}" -eq 0
curl -fsS -H "Verification-Token: ${VERIFICATION_TOKEN}" "${BASE_URL}/cdc/status" | jq -e '(.held_promotion // false) == false and (.initial_copy_completed // false) == false' >/dev/null

### Step 10. C6 fail_closed: hold survives restart, resumes after POST /cdc/approve-column, AND auto-releases via GitOps PR rule
curl -fsS -X POST -H "Verification-Token: ${VERIFICATION_TOKEN}" -H "Content-Type: application/json" \
  -d '{"drop_slot":true}' "${BASE_URL}/cdc/stop" >/dev/null

# Verify teardown dropped the first slot cleanly.
SLOT1_LEFT=$(sudo docker exec "${SRC_PG}" psql -U postgres -d appdb -tAc "select count(*) from pg_replication_slots where slot_name = 'dblab_ci_cdc_slot'")
test "${SLOT1_LEFT}" -eq 0

FAIL_CLOSED_YAML="${MASKING_YAML//auto_obfuscate/fail_closed}"
FC_PAYLOAD=$(jq -n \
  --arg src "postgres://postgres@${SRC_PG}:5432/appdb?sslmode=disable" \
  --arg dst "postgres://postgres@${DST_PG}:5432/appdb?sslmode=disable" \
  --arg pool "${DLE_TEST_POOL_NAME}" \
  --arg yaml "${FAIL_CLOSED_YAML}" \
  '{
    source_dsn: $src,
    target_dsn: $dst,
    pool: $pool,
    source_password_env: "DBLAB_CDC_SOURCE_PASSWORD",
    target_password_env: "DBLAB_CDC_TARGET_PASSWORD",
    slot_name: "dblab_ci_cdc_fc_slot",
    publication_name: "dblab_ci_cdc_pub",
    create_publication: false,
    create_slot: true,
    install_ddl_trigger: true,
    run_initial_copy: false,
    slot_poll_seconds: 1,
    masking_config_yaml: $yaml
  }')

# The target was written through the first slot, so the first start of another slot name needs force_resync;
# the later starts of this slot resume it without it.
curl -fsS -X POST \
  -H "Verification-Token: ${VERIFICATION_TOKEN}" \
  -H "Content-Type: application/json" \
  -d "$(echo "${FC_PAYLOAD}" | jq '.force_resync = true')" \
  "${BASE_URL}/cdc/start" >/dev/null
wait_cdc_state "streaming"

sudo docker exec -i "${SRC_PG}" psql -U postgres -d appdb -v ON_ERROR_STOP=1 <<'SQL'
alter table public.users add column ssn_unmapped text;
insert into public.users (id, email, phone, secret_token, loyalty_note, checked_at, offline_code, ssn_unmapped)
  values (6, 'frank@corp.io', '+1-415-555-0106', 'tok_live_frank_444', 'note', '2026-11-27T13:13:13Z', 'FRK001', '123-45-6789');
SQL

wait_cdc_state "held"

# Restart CDC WITHOUT approving -> state MUST remain held and 0 new rows may land!
curl -fsS -X POST -H "Verification-Token: ${VERIFICATION_TOKEN}" "${BASE_URL}/cdc/stop" >/dev/null
curl -fsS -X POST \
  -H "Verification-Token: ${VERIFICATION_TOKEN}" \
  -H "Content-Type: application/json" \
  -d "${FC_PAYLOAD}" \
  "${BASE_URL}/cdc/start" >/dev/null
wait_cdc_state "held"

USERS_HELD=$(sudo docker exec "${DST_PG}" psql -U postgres -d appdb -tAc "select count(*) from public.users")
test "${USERS_HELD}" -eq 6

# Approve held column via POST /cdc/approve-column, THEN resume CDC and verify held ADD COLUMN + INSERT replay cleanly!
APPROVE_RESP=$(curl -fsS -X POST \
  -H "Verification-Token: ${VERIFICATION_TOKEN}" \
  -H "Content-Type: application/json" \
  -d '{"table":"public.users","column":"ssn_unmapped","allow_unmasked":true,"resume":false}' \
  "${BASE_URL}/cdc/approve-column")
echo "${APPROVE_RESP}" | jq -e '.held_promotion == false' >/dev/null

curl -fsS -X POST \
  -H "Verification-Token: ${VERIFICATION_TOKEN}" \
  -H "Content-Type: application/json" \
  -d "${FC_PAYLOAD}" \
  "${BASE_URL}/cdc/start" >/dev/null
wait_cdc_state "streaming"

for _ in {1..30}; do
  USERS_RESUMED=$(sudo docker exec "${DST_PG}" psql -U postgres -d appdb -tAc "select count(*) from public.users")
  if [[ "${USERS_RESUMED}" -eq 7 ]]; then
    break
  fi
  sleep 1
done
test "${USERS_RESUMED}" -eq 7
FRANK_EMAIL_LEAK=$(sudo docker exec "${DST_PG}" psql -U postgres -d appdb -tAc "select count(*) from public.users where email = 'frank@corp.io'")
test "${FRANK_EMAIL_LEAK}" -eq 0

# The masking state belongs to the target: dynamic rules recorded under the first slot keep loyalty_note and offline_code masked on the second slot.
FC_RAW_LEAK=$(sudo docker exec "${DST_PG}" psql -U postgres -d appdb -tAc "select count(*) from public.users where loyalty_note = 'note' or offline_code = 'FRK001'")
test "${FC_RAW_LEAK}" -eq 0
FC_MASKED_NOTES=$(sudo docker exec "${DST_PG}" psql -U postgres -d appdb -tAc "select count(*) from public.users where loyalty_note is not null and loyalty_note not in ('vip-secret-plaintext', 'offline-note', 'note')")
test "${FC_MASKED_NOTES}" -eq 3
FC_MASKED_CODES=$(sudo docker exec "${DST_PG}" psql -U postgres -d appdb -tAc "select count(*) from public.users where offline_code is not null and offline_code not in ('OFF123', 'FRK001') and length(offline_code) <= 6")
test "${FC_MASKED_CODES}" -eq 2

# GitOps PR auto-release: add unmapped tax_id -> triggers hold -> restart with explicit format_preserving_ssn rule (no approve-column needed!).
sudo docker exec -i "${SRC_PG}" psql -U postgres -d appdb -v ON_ERROR_STOP=1 <<'SQL'
alter table public.users add column tax_id text;
insert into public.users (id, email, phone, secret_token, loyalty_note, checked_at, offline_code, ssn_unmapped, tax_id)
  values (7, 'grace@corp.io', '+1-415-555-0107', 'tok_live_grace_333', 'note', '2026-11-27T14:14:14Z', 'GRC001', '000-00-0000', '999-88-7777');
SQL

wait_cdc_state "held"

GITOPS_YAML=$(cat <<YAML
${FAIL_CLOSED_YAML}
  - table: public.users
    column: tax_id
    transform: format_preserving_ssn
YAML
)
GITOPS_PAYLOAD=$(echo "${FC_PAYLOAD}" | jq --arg yaml "${GITOPS_YAML}" '.masking_config_yaml = $yaml')
curl -fsS -X POST -H "Verification-Token: ${VERIFICATION_TOKEN}" "${BASE_URL}/cdc/stop" >/dev/null
curl -fsS -X POST \
  -H "Verification-Token: ${VERIFICATION_TOKEN}" \
  -H "Content-Type: application/json" \
  -d "${GITOPS_PAYLOAD}" \
  "${BASE_URL}/cdc/start" >/dev/null
wait_cdc_state "streaming"

for _ in {1..30}; do
  USERS_GITOPS=$(sudo docker exec "${DST_PG}" psql -U postgres -d appdb -tAc "select count(*) from public.users")
  if [[ "${USERS_GITOPS}" -eq 8 ]]; then
    break
  fi
  sleep 1
done
test "${USERS_GITOPS}" -eq 8
TAX_MASKED=$(sudo docker exec "${DST_PG}" psql -U postgres -d appdb -tAc "select count(*) from public.users where tax_id like '000-00-%' and tax_id <> '999-88-7777'")
test "${TAX_MASKED}" -eq 1
GRACE_RAW_LEAK=$(sudo docker exec "${DST_PG}" psql -U postgres -d appdb -tAc "select count(*) from public.users where loyalty_note = 'note' or offline_code in ('FRK001', 'GRC001')")
test "${GRACE_RAW_LEAK}" -eq 0
GRACE_MASKED_CODES=$(sudo docker exec "${DST_PG}" psql -U postgres -d appdb -tAc "select count(*) from public.users where offline_code is not null and offline_code not in ('OFF123', 'FRK001', 'GRC001') and length(offline_code) <= 6")
test "${GRACE_MASKED_CODES}" -eq 3

# Teardown second slot + uninstall DDL event triggers.
curl -fsS -X POST -H "Verification-Token: ${VERIFICATION_TOKEN}" -H "Content-Type: application/json" \
  -d '{"drop_slot":true,"uninstall_ddl_trigger":true}' "${BASE_URL}/cdc/stop" >/dev/null

SLOT2_LEFT=$(sudo docker exec "${SRC_PG}" psql -U postgres -d appdb -tAc "select count(*) from pg_replication_slots where slot_name = 'dblab_ci_cdc_fc_slot'")
test "${SLOT2_LEFT}" -eq 0

### Step 11. catalog_diff mode (zero event triggers — RDS/Aurora/Cloud SQL simulation): zero-race live DDL + masking
CATDIFF_PAYLOAD=$(jq -n \
  --arg src "postgres://postgres@${SRC_PG}:5432/appdb?sslmode=disable" \
  --arg dst "postgres://postgres@${DST_PG}:5432/appdb?sslmode=disable" \
  --arg pool "${DLE_TEST_POOL_NAME}" \
  --arg yaml "${MASKING_YAML}" \
  '{
    source_dsn: $src,
    target_dsn: $dst,
    pool: $pool,
    source_password_env: "DBLAB_CDC_SOURCE_PASSWORD",
    target_password_env: "DBLAB_CDC_TARGET_PASSWORD",
    slot_name: "dblab_ci_cdc_catdiff_slot",
    publication_name: "dblab_ci_cdc_pub",
    create_publication: false,
    create_slot: true,
    install_ddl_trigger: false,
    ddl_capture_mode: "catalog_diff",
    run_initial_copy: false,
    slot_poll_seconds: 1,
    catalog_poll_seconds: 60,
    masking_config_yaml: $yaml
  }')

# A third slot name on the same target: force_resync moves the target to it.
curl -fsS -X POST \
  -H "Verification-Token: ${VERIFICATION_TOKEN}" \
  -H "Content-Type: application/json" \
  -d "$(echo "${CATDIFF_PAYLOAD}" | jq '.force_resync = true')" \
  "${BASE_URL}/cdc/start" >/dev/null
wait_cdc_state "streaming"

curl -fsS -H "Verification-Token: ${VERIFICATION_TOKEN}" "${BASE_URL}/cdc/status" | jq -e '.ddl_capture_mode == "catalog_diff"' >/dev/null

# Run DDL + immediate INSERT with catalog_poll_seconds=60 -> RelationMessage must sync DDL synchronously without waiting 60s!
sudo docker exec -i "${SRC_PG}" psql -U postgres -d appdb -v ON_ERROR_STOP=1 <<'SQL'
alter table public.users add column rds_note text;
insert into public.users (id, email, phone, secret_token, loyalty_note, checked_at, offline_code, ssn_unmapped, tax_id, rds_note)
  values (8, 'heidi@corp.io', '+1-415-555-0108', 'tok_live_heidi_222', 'n', '2026-11-27T15:15:15Z', 'HDI001', '000-00-0000', '111-22-3333', 'rds-raw-secret');
create table public.rds_items (id bigint primary key, secret_label text not null);
insert into public.rds_items (id, secret_label) values (1, 'rds-item-plaintext');
SQL

for _ in {1..20}; do
  RDS_USERS=$(sudo docker exec "${DST_PG}" psql -U postgres -d appdb -tAc "select count(*) from public.users")
  RDS_ITEMS=$(sudo docker exec "${DST_PG}" psql -U postgres -d appdb -tAc "select count(*) from public.rds_items" 2>/dev/null || echo 0)
  if [[ "${RDS_USERS}" -eq 9 && "${RDS_ITEMS}" -eq 1 ]]; then
    break
  fi
  sleep 1
done

test "${RDS_USERS}" -eq 9
test "${RDS_ITEMS}" -eq 1
RDS_NOTE_MASKED=$(sudo docker exec "${DST_PG}" psql -U postgres -d appdb -tAc "select count(*) from public.users where rds_note is not null and rds_note <> 'rds-raw-secret'")
test "${RDS_NOTE_MASKED}" -eq 1
RDS_ITEM_MASKED=$(sudo docker exec "${DST_PG}" psql -U postgres -d appdb -tAc "select count(*) from public.rds_items where secret_label <> 'rds-item-plaintext'")
test "${RDS_ITEM_MASKED}" -eq 1
# Third slot: loyalty_note and offline_code keep the dynamic rules of the target masking state.
CATDIFF_RAW_LEAK=$(sudo docker exec "${DST_PG}" psql -U postgres -d appdb -tAc "select count(*) from public.users where loyalty_note = 'n' or offline_code = 'HDI001'")
test "${CATDIFF_RAW_LEAK}" -eq 0
CATDIFF_MASKED_CODES=$(sudo docker exec "${DST_PG}" psql -U postgres -d appdb -tAc "select count(*) from public.users where offline_code is not null and offline_code not in ('OFF123', 'FRK001', 'GRC001', 'HDI001') and length(offline_code) <= 6")
test "${CATDIFF_MASKED_CODES}" -eq 4

### Step 11b. force_resync keeps the masking state of the target, truncates without CASCADE, and clears the divergence of the copied tables
curl -fsS -X POST -H "Verification-Token: ${VERIFICATION_TOKEN}" "${BASE_URL}/cdc/stop" >/dev/null
RESYNC_PAYLOAD=$(echo "${CATDIFF_PAYLOAD}" | jq '.force_resync = true | .run_initial_copy = true')
RESYNC_HTTP=$(curl -s -o /dev/null -w '%{http_code}' -X POST \
  -H "Verification-Token: ${VERIFICATION_TOKEN}" \
  -H "Content-Type: application/json" \
  -d "${RESYNC_PAYLOAD}" \
  "${BASE_URL}/cdc/start")
test "${RESYNC_HTTP}" -eq 202
wait_cdc_state "streaming"

curl -fsS -H "Verification-Token: ${VERIFICATION_TOKEN}" "${BASE_URL}/cdc/status" | jq -e '.initial_copy_completed == true and ((.rows_not_found // 0) == 0)' >/dev/null
RESYNC_USERS=$(sudo docker exec "${DST_PG}" psql -U postgres -d appdb -tAc "select count(*) from public.users")
test "${RESYNC_USERS}" -eq 9
# Dynamic rules recorded before the resync apply to every copied row.
RESYNC_RAW_NOTES=$(sudo docker exec "${DST_PG}" psql -U postgres -d appdb -tAc "select count(*) from public.users where loyalty_note in ('vip-secret-plaintext', 'offline-note', 'note', 'n') or offline_code in ('OFF123', 'FRK001', 'GRC001', 'HDI001')")
test "${RESYNC_RAW_NOTES}" -eq 0
RESYNC_EMAIL_LEAK=$(sudo docker exec "${DST_PG}" psql -U postgres -d appdb -tAc "select count(*) from public.users where email like '%corp.io%'")
test "${RESYNC_EMAIL_LEAK}" -eq 0
# The row deleted on the target behind CDC's back is back.
RESYNC_DEVICE=$(sudo docker exec "${DST_PG}" psql -U postgres -d appdb -tAc "select count(*) from public.devices where serial = 'SER-1' and label = 'dev-one-again'")
test "${RESYNC_DEVICE}" -eq 1

# Final teardown: drop slot + publication cleanly.
curl -fsS -X POST -H "Verification-Token: ${VERIFICATION_TOKEN}" -H "Content-Type: application/json" \
  -d '{"drop_slot":true,"drop_publication":true,"uninstall_ddl_trigger":true}' "${BASE_URL}/cdc/stop" >/dev/null

SLOT3_LEFT=$(sudo docker exec "${SRC_PG}" psql -U postgres -d appdb -tAc "select count(*) from pg_replication_slots where slot_name = 'dblab_ci_cdc_catdiff_slot'")
test "${SLOT3_LEFT}" -eq 0

echo "SUCCESS: V5 Continuous Masked Logical CDC E2E (partitions + mid-stream new partition, non-public schema, bounded varchar/inet/numeric, REPLICA IDENTITY FULL + TOAST + single-tuple PK-less delete, PK update, identity/generated, offline DDL, persisted dynamic rules + fail_closed hold + approve-column resume + GitOps PR auto-release, catalog_diff zero-race mode, slot teardown) passed!"

report_logical_cdc_test "executed"

sudo docker stop "${DLE_SERVER_NAME}" || true

### Finish. clean up
# shellcheck source=_cleanup.sh
source "${DIR}/_cleanup.sh"
