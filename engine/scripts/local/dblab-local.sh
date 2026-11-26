#!/bin/bash
# Standalone one-command local CLI for DBLab 5 (zero Cloud account required).
# Supports macOS (Apple Silicon & Intel via Colima/Lima) and Ubuntu 22.04/24.04.
#
# Subcommands: up | down | status | reset | doctor

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

ACTION="${1:-help}"
if [[ $# -gt 0 ]]; then
  shift
fi

FROM_SPEC="empty"
PG_VERSION="18"
SUPABASE=false
MAX_IDLE_MINUTES=60
POOL_SIZE="64G"
POOL_NAME="dblab_pool"
DATASET_NAME="dataset_1"
MOUNT_DIR="/var/lib/dblab"
SERVER_PORT=2345
UI_PORT=2346
JOE_PORT=2400
CONFIG_DIR="${HOME}/.dblab/local"
VERIFICATION_TOKEN="${DBLAB_VERIFICATION_TOKEN:-}"
COLIMA_PROFILE="${DBLAB_COLIMA_PROFILE:-dblab}"
DBLAB_IMAGE="${DBLAB_SERVER_IMAGE:-postgresai/dblab-server:latest}"
UI_IMAGE="${DBLAB_UI_IMAGE:-postgresai/ce-ui:latest}"
JOE_IMAGE="${DBLAB_JOE_IMAGE:-postgresai/joe:latest}"
DRY_RUN=false
FORCE=false

usage() {
  cat <<'EOF'
Usage: dblab-local.sh <command> [options]

Commands:
  up       Bootstrap local ZFS, generate server.yml, initialize data, and start DBLab
  down     Stop local DBLab containers
  status   Show ZFS pool, mount propagation, containers, and access URLs
  reset    Stop containers and remove local config/state (use --force to wipe pool)
  doctor   Verify OS, arch, Docker/Colima, OpenZFS, rshared mount, and watchdog health

Options:
  --from <source>              Data source: empty | pg_dump:<path> | dsn:<connstr> (default: empty)
  --pg-version <17|18|19>      PostgreSQL major version (default: 18)
  --supabase                   Use Supabase Postgres image and supabase_admin user
  --max-idle-minutes <N>       Auto-delete idle clones after N minutes (default: 60)
  --pool-size <size>           Sparse ZFS pool max size (default: 64G)
  --port <N>                   DBLab API port (default: 2345)
  --ui-port <N>                Embedded UI port (default: 2346)
  --joe-port <N>               Embedded Joe port (default: 2400)
  --token <secret>             API verification token (auto-generated if omitted)
  --config-dir <dir>           Local config directory (default: ~/.dblab/local)
  --colima-profile <name>      Colima profile on macOS (default: dblab)
  --dry-run                    Print generated config and commands without executing
  --force                      Skip confirmation prompts (used with reset)
  -h, --help                   Show this help
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --from) FROM_SPEC="$2"; shift 2 ;;
    --pg-version) PG_VERSION="$2"; shift 2 ;;
    --supabase) SUPABASE=true; shift ;;
    --max-idle-minutes) MAX_IDLE_MINUTES="$2"; shift 2 ;;
    --pool-size) POOL_SIZE="$2"; shift 2 ;;
    --port) SERVER_PORT="$2"; shift 2 ;;
    --ui-port) UI_PORT="$2"; shift 2 ;;
    --joe-port) JOE_PORT="$2"; shift 2 ;;
    --token) VERIFICATION_TOKEN="$2"; shift 2 ;;
    --config-dir) CONFIG_DIR="$2"; shift 2 ;;
    --colima-profile) COLIMA_PROFILE="$2"; shift 2 ;;
    --dry-run) DRY_RUN=true; shift ;;
    --force) FORCE=true; shift ;;
    -h|--help) usage; exit 0 ;;
    *) echo "Unknown option: $1" >&2; usage; exit 1 ;;
  esac
done

case "${PG_VERSION}" in
  17|18|19) ;;
  *) echo "Unsupported --pg-version '${PG_VERSION}'. Choose 17, 18, or 19." >&2; exit 1 ;;
esac

if ! [[ "${MAX_IDLE_MINUTES}" =~ ^[0-9]+$ ]]; then
  echo "--max-idle-minutes must be a non-negative integer" >&2
  exit 1
fi

OS_NAME="$(uname -s)"
ARCH_RAW="$(uname -m)"
case "${ARCH_RAW}" in
  arm64|aarch64) DOCKER_PLATFORM="linux/arm64" ;;
  x86_64|amd64)  DOCKER_PLATFORM="linux/amd64" ;;
  *) echo "Unsupported architecture: ${ARCH_RAW}" >&2; exit 1 ;;
esac

IS_MACOS=false
if [[ "${OS_NAME}" == "Darwin" ]]; then
  IS_MACOS=true
fi

vm_exec() {
  if [[ "${IS_MACOS}" == "true" ]]; then
    colima ssh --profile "${COLIMA_PROFILE}" -- "$@"
  else
    sudo "$@"
  fi
}

ensure_token() {
  mkdir -p "${CONFIG_DIR}"
  local token_file="${CONFIG_DIR}/token"
  if [[ -n "${VERIFICATION_TOKEN}" ]]; then
    printf '%s' "${VERIFICATION_TOKEN}" > "${token_file}"
    chmod 600 "${token_file}"
    return
  fi

  if [[ -f "${token_file}" ]]; then
    VERIFICATION_TOKEN="$(cat "${token_file}")"
    return
  fi

  if command -v openssl >/dev/null 2>&1; then
    VERIFICATION_TOKEN="$(openssl rand -hex 16)"
  else
    VERIFICATION_TOKEN="dblab-local-$(date +%s)"
  fi
  printf '%s' "${VERIFICATION_TOKEN}" > "${token_file}"
  chmod 600 "${token_file}"
}

resolve_db_image() {
  if [[ "${SUPABASE}" == "true" ]]; then
    echo "public.ecr.aws/supabase/postgres:17.6.1.064"
    return
  fi
  echo "postgresai/extended-postgres:${PG_VERSION}"
}

resolve_db_user() {
  if [[ "${SUPABASE}" == "true" ]]; then
    echo "supabase_admin"
    return
  fi
  echo "postgres"
}

parse_from_spec() {
  FROM_KIND=""
  FROM_VALUE=""

  if [[ "${FROM_SPEC}" == "empty" ]]; then
    FROM_KIND="empty"
    return
  fi

  if [[ "${FROM_SPEC}" == pg_dump:* ]]; then
    FROM_KIND="pg_dump"
    FROM_VALUE="${FROM_SPEC#pg_dump:}"
    if [[ -z "${FROM_VALUE}" || ! -e "${FROM_VALUE}" ]]; then
      echo "Dump path does not exist: ${FROM_VALUE}" >&2
      exit 1
    fi
    return
  fi

  if [[ "${FROM_SPEC}" == dsn:* ]]; then
    FROM_KIND="dsn"
    FROM_VALUE="${FROM_SPEC#dsn:}"
    if [[ -z "${FROM_VALUE}" ]]; then
      echo "DSN cannot be empty in --from dsn:<connstr>" >&2
      exit 1
    fi
    return
  fi

  echo "Invalid --from value '${FROM_SPEC}'. Use empty, pg_dump:<path>, or dsn:<connstr>." >&2
  exit 1
}

generate_config() {
  local db_image db_user data_subdir retrieval_block
  db_image="$(resolve_db_image)"
  db_user="$(resolve_db_user)"
  data_subdir=""
  if [[ "${FROM_KIND}" == "dsn" ]]; then
    data_subdir="data"
    retrieval_block="$(cat <<RET_EOF
retrieval:
  refresh:
    timetable: ""
    skipStartRefresh: false
  jobs:
    - logicalDump
    - logicalRestore
    - logicalSnapshot
  spec:
    logicalDump:
      options:
        dockerImage: "${db_image}"
        dumpLocation: "${MOUNT_DIR}/${POOL_NAME}/dump"
        parallelJobs: 2
        source:
          type: remote
          connectionString: "${FROM_VALUE}"
          connection:
            dbname: postgres
            username: "${db_user}"
    logicalRestore:
      options:
        dockerImage: "${db_image}"
        dumpLocation: "${MOUNT_DIR}/${POOL_NAME}/dump"
        parallelJobs: 2
        customOptions:
          - "--no-tablespaces"
          - "--no-privileges"
          - "--no-owner"
          - "--exit-on-error"
    logicalSnapshot:
      options:
        configs:
          shared_buffers: "256MB"
RET_EOF
)"
  else
    retrieval_block="$(cat <<RET_EOF
retrieval:
  refresh:
    timetable: ""
    skipStartRefresh: true
  jobs:
    - physicalSnapshot
  spec:
    physicalSnapshot:
      options:
        skipStartSnapshot: false
        promotion:
          enabled: false
RET_EOF
)"
  fi

  cat <<CFG_EOF > "${CONFIG_DIR}/server.yml"
# Auto-generated by dblab-local.sh (zero Cloud account required).
server:
  verificationToken: "${VERIFICATION_TOKEN}"
  host: "0.0.0.0"
  port: ${SERVER_PORT}

retention:
  unusedSnapshotMinutes: 0
  unusedBranchMinutes: 0
  checkIntervalMinutes: 5

embeddedUI:
  enabled: true
  dockerImage: "${UI_IMAGE}"
  host: "127.0.0.1"
  port: ${UI_PORT}

embeddedJoe:
  enabled: true
  dockerImage: "${JOE_IMAGE}"
  host: "127.0.0.1"
  port: ${JOE_PORT}

global:
  engine: postgres
  debug: true
  database:
    username: "${db_user}"
    dbname: postgres

poolManager:
  mountDir: "${MOUNT_DIR}/${POOL_NAME}"
  dataSubDir: "${data_subdir}"
  clonesMountSubDir: clones
  socketSubDir: sockets
  observerSubDir: observer
  preSnapshotSuffix: "_pre"
  selectedPool: "${DATASET_NAME}"

databaseContainer:
  dockerImage: "${db_image}"
  containerConfig:
    "shm-size": 512mb

provision:
  dockerImage: "${db_image}"
  portPool:
    from: 6000
    to: 6099
  useSudo: false
  keepUserPasswords: true
  cloneAccessAddresses: "127.0.0.1"

${retrieval_block}

cloning:
  accessHost: "localhost"
  maxIdleMinutes: ${MAX_IDLE_MINUTES}

diagnostic:
  logsRetentionDays: 7

platform:
  enableTelemetry: false
CFG_EOF
  chmod 600 "${CONFIG_DIR}/server.yml"
}

ensure_vm_and_zfs() {
  if [[ "${IS_MACOS}" == "true" ]]; then
    if ! command -v colima >/dev/null 2>&1; then
      echo "Colima is required on macOS. Install with: brew install colima docker" >&2
      exit 1
    fi
    if ! colima status --profile "${COLIMA_PROFILE}" >/dev/null 2>&1; then
      echo "==> Starting Colima profile '${COLIMA_PROFILE}' (vz, ${DOCKER_PLATFORM})"
      colima start --profile "${COLIMA_PROFILE}" --vm-type vz --cpu 4 --memory 8 --disk 80
    fi
    docker context use "colima-${COLIMA_PROFILE}" >/dev/null 2>&1 || docker context use colima >/dev/null 2>&1 || true

    echo "==> Bootstrapping ZFS inside Colima VM (${POOL_NAME}, ${POOL_SIZE})"
    vm_exec bash -s -- --pool-name "${POOL_NAME}" --pool-size "${POOL_SIZE}" --pg-version "${PG_VERSION}" --skip-pull \
      < "${SCRIPT_DIR}/ubuntu-zfs-setup.sh"
  else
    echo "==> Bootstrapping local Ubuntu ZFS (${POOL_NAME}, ${POOL_SIZE})"
    local supa_flag=()
    if [[ "${SUPABASE}" == "true" ]]; then
      supa_flag=(--supabase)
    fi
    "${SCRIPT_DIR}/ubuntu-zfs-setup.sh" \
      --pool-name "${POOL_NAME}" \
      --pool-size "${POOL_SIZE}" \
      --pg-version "${PG_VERSION}" \
      --platform "${DOCKER_PLATFORM}" \
      "${supa_flag[@]}"
  fi
}

seed_initial_data() {
  local db_image db_user pgdata_dir snap_name
  db_image="$(resolve_db_image)"
  db_user="$(resolve_db_user)"
  pgdata_dir="${MOUNT_DIR}/${POOL_NAME}/${DATASET_NAME}"
  snap_name="${POOL_NAME}/${DATASET_NAME}@initial_local"

  if [[ "${FROM_KIND}" == "dsn" ]]; then
    echo "==> DSN retrieval configured; DBLab engine will run logical sync on startup"
    return
  fi

  if vm_exec zfs list -t snapshot -H "${snap_name}" >/dev/null 2>&1; then
    echo "==> Initial snapshot ${snap_name} already exists; skipping seed"
    return
  fi

  echo "==> Initializing local PostgreSQL cluster (${db_image}) in ${pgdata_dir}"
  docker rm -f dblab-local-init >/dev/null 2>&1 || true
  docker run -d --name dblab-local-init \
    --platform "${DOCKER_PLATFORM}" \
    -e POSTGRES_PASSWORD=postgres \
    -e POSTGRES_USER="${db_user}" \
    -v "${pgdata_dir}:/var/lib/postgresql/data" \
    "${db_image}" >/dev/null

  echo "==> Waiting for Postgres init container to become ready"
  for _ in $(seq 1 45); do
    if docker exec dblab-local-init pg_isready -U "${db_user}" >/dev/null 2>&1; then
      break
    fi
    sleep 1
  done

  if [[ "${FROM_KIND}" == "pg_dump" ]]; then
    echo "==> Restoring dump from ${FROM_VALUE}"
    if [[ -d "${FROM_VALUE}" ]]; then
      docker cp "${FROM_VALUE}" dblab-local-init:/tmp/dblab_dump
      docker exec dblab-local-init pg_restore -U "${db_user}" -d postgres --no-owner --no-privileges -j 2 /tmp/dblab_dump
    elif [[ "${FROM_VALUE}" == *.sql ]]; then
      docker exec -i dblab-local-init psql -v ON_ERROR_STOP=1 -U "${db_user}" -d postgres < "${FROM_VALUE}"
    elif [[ "${FROM_VALUE}" == *.sql.gz ]]; then
      gzip -dc "${FROM_VALUE}" | docker exec -i dblab-local-init psql -v ON_ERROR_STOP=1 -U "${db_user}" -d postgres
    else
      docker cp "${FROM_VALUE}" dblab-local-init:/tmp/dblab_dump.dump
      docker exec dblab-local-init pg_restore -U "${db_user}" -d postgres --no-owner --no-privileges /tmp/dblab_dump.dump
    fi
  fi

  docker stop dblab-local-init >/dev/null
  docker rm dblab-local-init >/dev/null

  echo "==> Creating initial ZFS snapshot ${snap_name}"
  vm_exec zfs snapshot "${snap_name}"
}

cmd_up() {
  parse_from_spec
  ensure_token
  generate_config

  if [[ "${DRY_RUN}" == "true" ]]; then
    echo "==> Dry run: generated ${CONFIG_DIR}/server.yml"
    cat "${CONFIG_DIR}/server.yml"
    return
  fi

  ensure_vm_and_zfs
  seed_initial_data

  echo "==> Syncing config to ${MOUNT_DIR}/configs/server.yml"
  vm_exec mkdir -p "${MOUNT_DIR}/configs"
  vm_exec tee "${MOUNT_DIR}/configs/server.yml" < "${CONFIG_DIR}/server.yml" >/dev/null

  echo "==> Starting dblab-server (${DOCKER_PLATFORM})"
  docker rm -f dblab-server >/dev/null 2>&1 || true
  # Mount /var/lib/dblab with rshared and keep configs at /etc/dblab-configs (outside /var/lib/dblab inside container)
  # to avoid nested bind mounts under a shared parent.
  docker run -d --name dblab-server \
    --platform "${DOCKER_PLATFORM}" \
    --privileged \
    --restart unless-stopped \
    -v /var/run/docker.sock:/var/run/docker.sock \
    -v "${MOUNT_DIR}:${MOUNT_DIR}:rshared" \
    -v /var/lib/docker:/var/lib/docker \
    -v "${CONFIG_DIR}/server.yml:/home/dblab/configs/server.yml:ro" \
    -e HOSTNAME=dblab-server \
    -p "127.0.0.1:${SERVER_PORT}:2345" \
    "${DBLAB_IMAGE}" >/dev/null

  echo ""
  echo "DBLab local is running (zero Cloud account required)."
  echo "  API:   http://127.0.0.1:${SERVER_PORT}"
  echo "  UI:    http://127.0.0.1:${UI_PORT}"
  echo "  Joe:   http://127.0.0.1:${JOE_PORT}"
  echo "  Token: ${VERIFICATION_TOKEN}"
  echo "  Config: ${CONFIG_DIR}/server.yml"
}

cmd_down() {
  echo "==> Stopping local DBLab containers"
  docker rm -f dblab-server dblab-local-init >/dev/null 2>&1 || true
  echo "Stopped."
}

cmd_status() {
  echo "==> Host: ${OS_NAME} (${DOCKER_PLATFORM})"
  echo "==> Config: ${CONFIG_DIR}/server.yml"
  if command -v docker >/dev/null 2>&1; then
    echo "==> Containers:"
    docker ps -a --filter "name=dblab" --format "table {{.Names}}\t{{.Status}}\t{{.Ports}}" || true
  fi
  echo "==> ZFS Pool:"
  vm_exec zpool list "${POOL_NAME}" 2>/dev/null || echo "Pool ${POOL_NAME} not found"
  echo "==> Mount Propagation (${MOUNT_DIR}):"
  vm_exec findmnt -no TARGET,PROPAGATION "${MOUNT_DIR}" 2>/dev/null || echo "Not mounted"
}

cmd_reset() {
  cmd_down
  if [[ "${FORCE}" != "true" ]]; then
    echo "Local containers removed. Pass --force to also destroy ZFS pool ${POOL_NAME} and ${CONFIG_DIR}."
    return
  fi

  echo "==> Destroying ZFS pool ${POOL_NAME} and removing ${CONFIG_DIR}"
  vm_exec zpool destroy -f "${POOL_NAME}" 2>/dev/null || true
  vm_exec rm -f "${MOUNT_DIR}/zfs-disk.img" 2>/dev/null || true
  rm -rf "${CONFIG_DIR}"
  echo "Reset complete."
}

cmd_doctor() {
  local failures=0
  echo "==> DBLab local doctor (${OS_NAME} / ${DOCKER_PLATFORM})"

  check() {
    local label="$1"
    shift
    if "$@" >/dev/null 2>&1; then
      echo "  [OK]   ${label}"
    else
      echo "  [FAIL] ${label}"
      failures=$((failures + 1))
    fi
  }

  check_vm_eq() {
    local expected="$1"
    shift
    local actual
    actual="$(vm_exec "$@" 2>/dev/null || true)"
    [[ "${actual}" == "${expected}" ]]
  }

  check "Docker CLI available" command -v docker
  check "Docker daemon reachable" docker info
  if [[ "${IS_MACOS}" == "true" ]]; then
    check "Colima installed" command -v colima
    check "Colima profile '${COLIMA_PROFILE}' running" colima status --profile "${COLIMA_PROFILE}"
  fi
  check "OpenZFS installed in host/VM" vm_exec command -v zpool
  check "ZFS pool '${POOL_NAME}' ONLINE" check_vm_eq "ONLINE" zpool list -H -o health "${POOL_NAME}"
  check "ZFS autoexpand=on" check_vm_eq "on" zpool get -H -o value autoexpand "${POOL_NAME}"
  check "Mount propagation rshared on ${MOUNT_DIR}" check_vm_eq "shared" findmnt -no PROPAGATION "${MOUNT_DIR}"
  check "Watchdog service active" vm_exec systemctl is-active --quiet dblab-zfs-watchdog.service

  if [[ "${failures}" -gt 0 ]]; then
    echo "Doctor found ${failures} issue(s). Run 'dblab-local.sh up' to repair." >&2
    exit 1
  fi
  echo "All checks passed."
}

case "${ACTION}" in
  up) cmd_up ;;
  down) cmd_down ;;
  status) cmd_status ;;
  reset) cmd_reset ;;
  doctor) cmd_doctor ;;
  help|-h|--help) usage ;;
  *) echo "Unknown command: ${ACTION}" >&2; usage; exit 1 ;;
esac
