#!/bin/bash
# Standalone one-command local CLI for DBLab 5 (zero Cloud account required).
# Supports macOS (Apple Silicon & Intel via Colima/Lima) and Ubuntu 22.04/24.04.
#
# Subcommands: up | down | status | reset | doctor | ttl-sweep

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
CONFIG_DIR="${HOME}/.dblab/local"
VERIFICATION_TOKEN="${DBLAB_VERIFICATION_TOKEN:-}"
COLIMA_PROFILE="${DBLAB_COLIMA_PROFILE:-dblab}"
DBLAB_IMAGE="${DBLAB_SERVER_IMAGE:-postgresai/dblab-server:latest}"
UI_IMAGE="${DBLAB_UI_IMAGE:-postgresai/ce-ui:latest}"
DRY_RUN=false
FORCE=false

SANITIZED_DSN=""
EXTRACTED_PGPASSWORD=""
DSN_HOST=""
DSN_PORT="5432"
DSN_USER=""
DSN_DBNAME="postgres"

usage() {
  cat <<'EOF'
Usage: dblab-local.sh <command> [options]

Commands:
  up         Bootstrap local ZFS, generate server.yml, initialize data, and start DBLab
  down       Stop local DBLab containers
  status     Show ZFS pool, mount propagation, containers, and access URLs
  reset      Stop containers and remove local config/state (use --force to wipe a pool the setup created)
  doctor     Verify OS, arch, Docker/Colima, OpenZFS, rshared mount, and watchdog health
  ttl-sweep  Sweep idle agent-managed clones via the local DBLab API (requires dblab-local binary)

Options:
  --from <source>              Data source: empty | pg_dump:<path> | dsn:<connstr> (default: empty)
  --pg-version <17|18|19>      PostgreSQL major version (default: 18)
  --supabase                   Use Supabase Postgres image and supabase_admin user
  --max-idle-minutes <N>       Auto-delete idle clones after N minutes (default: 60)
  --pool-size <size>           Sparse ZFS pool max size (default: 64G)
  --port <N>                   DBLab API port (default: 2345)
  --ui-port <N>                Embedded UI port (default: 2346)
  --token <secret>             API verification token (auto-generated if omitted)
  --config-dir <dir>           Local config directory (default: ~/.dblab/local)
  --colima-profile <name>      Colima profile on macOS (default: dblab)
  --dry-run                    Print generated config without executing (never prints passwords)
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
    "$@"
  fi
}

vm_sudo() {
  if [[ "${IS_MACOS}" == "true" ]]; then
    colima ssh --profile "${COLIMA_PROFILE}" -- sudo "$@"
  elif [[ "${EUID:-$(id -u)}" -eq 0 ]]; then
    "$@"
  else
    sudo "$@"
  fi
}

find_dblab_local_bin() {
  if [[ -n "${DBLAB_LOCAL_BIN:-}" && -x "${DBLAB_LOCAL_BIN}" ]]; then
    echo "${DBLAB_LOCAL_BIN}"
    return 0
  fi
  if command -v dblab-local >/dev/null 2>&1; then
    command -v dblab-local
    return 0
  fi
  if [[ -x "${SCRIPT_DIR}/../../bin/dblab-local" ]]; then
    echo "${SCRIPT_DIR}/../../bin/dblab-local"
    return 0
  fi
  if [[ -x "${SCRIPT_DIR}/../../dblab-local" ]]; then
    echo "${SCRIPT_DIR}/../../dblab-local"
    return 0
  fi
  return 1
}

generate_random_hex() {
  local num_bytes="$1"
  if command -v openssl >/dev/null 2>&1; then
    openssl rand -hex "${num_bytes}"
    return
  fi

  if [[ -r /dev/urandom ]]; then
    if command -v od >/dev/null 2>&1; then
      od -An -tx1 -N "${num_bytes}" /dev/urandom | tr -d ' \t\r\n'
      printf '\n'
      return
    fi

    if command -v xxd >/dev/null 2>&1; then
      head -c "${num_bytes}" /dev/urandom | xxd -p -c "${num_bytes}"
      return
    fi
  fi

  echo "Error: cannot generate cryptographically random secret (neither openssl nor /dev/urandom reader available)" >&2
  exit 1
}

ensure_token() {
  install -d -m 700 "${CONFIG_DIR}"
  local token_file="${CONFIG_DIR}/token"
  if [[ -n "${VERIFICATION_TOKEN}" ]]; then
    install -m 600 /dev/null "${token_file}"
    printf '%s' "${VERIFICATION_TOKEN}" > "${token_file}"
    return
  fi

  if [[ -f "${token_file}" ]]; then
    chmod 600 "${token_file}"
    VERIFICATION_TOKEN="$(tr -d '\r\n' < "${token_file}")"
    if [[ -z "${VERIFICATION_TOKEN}" ]]; then
      echo "Error: token file ${token_file} is empty; refusing to proceed with authentication disabled." >&2
      echo "Remove ${token_file} or supply a non-empty token via --token or DBLAB_VERIFICATION_TOKEN." >&2
      exit 1
    fi
    return
  fi

  VERIFICATION_TOKEN="$(generate_random_hex 16)"
  if [[ -z "${VERIFICATION_TOKEN}" ]]; then
    echo "Error: generated verification token was empty" >&2
    exit 1
  fi
  install -m 600 /dev/null "${token_file}"
  printf '%s' "${VERIFICATION_TOKEN}" > "${token_file}"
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

urldecode_and_trim_key() {
  local s="$1"
  local out=""
  local i=0
  local len="${#s}"
  while [[ "${i}" -lt "${len}" ]]; do
    local ch="${s:${i}:1}"
    if [[ "${ch}" == "%" && $((i + 2)) -lt "${len}" ]]; then
      local hex="${s:$((i + 1)):2}"
      if [[ "${hex}" =~ ^[0-9a-fA-F]{2}$ ]]; then
        printf -v ch '%b' "\\x${hex}"
        out+="${ch}"
        i=$((i + 3))
        continue
      fi
    elif [[ "${ch}" == "+" ]]; then
      out+=" "
      i=$((i + 1))
      continue
    fi
    out+="${ch}"
    i=$((i + 1))
  done
  out="${out#"${out%%[![:space:]]*}"}"
  out="${out%"${out##*[![:space:]]}"}"
  printf '%s' "${out}"
}

strip_uri_dsn() {
  local raw="$1"
  local proto="${raw%%://*}"
  local rest="${raw#*://}"
  local base="${rest}"
  local query=""
  if [[ "${rest}" == *"?"* ]]; then
    base="${rest%%\?*}"
    query="${rest#*\?}"
  fi

  local authority="${base}"
  local path_part=""
  if [[ "${base}" == *"/"* ]]; then
    authority="${base%%/*}"
    path_part="${base#*/}"
  fi

  local hostport="${authority}"
  local clean_authority="${authority}"
  if [[ "${authority}" == *"@"* ]]; then
    local userinfo="${authority%@*}"
    hostport="${authority##*@}"
    if [[ "${userinfo}" == *":"* ]]; then
      local u="${userinfo%%:*}"
      local p="${userinfo#*:}"
      EXTRACTED_PGPASSWORD="${p}"
      if [[ -n "${u}" ]]; then
        DSN_USER="${u}"
        clean_authority="${u}@${hostport}"
      else
        clean_authority="${hostport}"
      fi
    else
      DSN_USER="${userinfo}"
    fi
  fi

  if [[ "${hostport}" == \[*\]* ]]; then
    DSN_HOST="${hostport#\[}"
    DSN_HOST="${DSN_HOST%%\]*}"
    local after_bracket="${hostport#*\]}"
    if [[ "${after_bracket}" == :* ]]; then
      DSN_PORT="${after_bracket#:}"
    fi
  elif [[ "${hostport}" == *":"* ]]; then
    DSN_HOST="${hostport%%:*}"
    DSN_PORT="${hostport#*:}"
  else
    DSN_HOST="${hostport}"
  fi

  if [[ -n "${path_part}" ]]; then
    DSN_DBNAME="${path_part}"
  fi

  local clean_query=""
  if [[ -n "${query}" ]]; then
    local IFS='&'
    local param key key_lower val
    for param in ${query}; do
      if [[ "${param}" == *"="* ]]; then
        key="${param%%=*}"
        val="${param#*=}"
      else
        key="${param}"
        val=""
      fi
      key_lower="$(urldecode_and_trim_key "${key}" | tr '[:upper:]' '[:lower:]')"
      if [[ "${key_lower}" == "sslpassword" ]]; then
        echo "Error: DSN must not contain sslpassword; supply the TLS key passphrase outside the DSN" >&2
        exit 1
      fi
      if [[ "${key_lower}" == "password" ]]; then
        if [[ -z "${EXTRACTED_PGPASSWORD}" ]]; then
          EXTRACTED_PGPASSWORD="${val}"
        fi
        continue
      fi
      if [[ -n "${clean_query}" ]]; then
        clean_query="${clean_query}&${param}"
      else
        clean_query="${param}"
      fi
    done
  fi

  SANITIZED_DSN="${proto}://${clean_authority}"
  if [[ -n "${path_part}" ]]; then
    SANITIZED_DSN="${SANITIZED_DSN}/${path_part}"
  fi
  if [[ -n "${clean_query}" ]]; then
    SANITIZED_DSN="${SANITIZED_DSN}?${clean_query}"
  fi
}

unquote_dsn_val() {
  local v="$1"
  if [[ "${#v}" -ge 2 ]]; then
    local first="${v:0:1}"
    local last="${v:${#v}-1:1}"
    if [[ ( "${first}" == "'" && "${last}" == "'" ) || ( "${first}" == '"' && "${last}" == '"' ) ]]; then
      v="${v:1:${#v}-2}"
    fi
  fi
  printf '%s' "${v}"
}

strip_keyword_dsn() {
  local raw="$1"
  local i=0
  local len="${#raw}"
  local ch=""
  local in_quote=""
  local escaped=false
  local tok=""
  local tokens=()

  while [[ "${i}" -lt "${len}" ]]; do
    ch="${raw:${i}:1}"
    i=$((i + 1))

    if [[ "${escaped}" == "true" ]]; then
      tok="${tok}${ch}"
      escaped=false
      continue
    fi

    if [[ -n "${in_quote}" ]]; then
      tok="${tok}${ch}"
      if [[ "${ch}" == "\\" ]]; then
        escaped=true
      elif [[ "${ch}" == "${in_quote}" ]]; then
        in_quote=""
      fi
      continue
    fi

    if [[ "${ch}" == "'" || "${ch}" == '"' ]]; then
      in_quote="${ch}"
      tok="${tok}${ch}"
      continue
    fi

    if [[ "${ch}" == " " || "${ch}" == $'\t' || "${ch}" == $'\n' || "${ch}" == $'\r' ]]; then
      if [[ -n "${tok}" ]]; then
        tokens+=("${tok}")
        tok=""
      fi
      continue
    fi

    tok="${tok}${ch}"
  done

  if [[ -n "${tok}" ]]; then
    tokens+=("${tok}")
  fi

  local clean_parts=()
  local item key key_lower raw_val val
  for item in "${tokens[@]}"; do
    if [[ "${item}" != *"="* ]]; then
      echo "Invalid keyword token '${item}' in DSN" >&2
      exit 1
    fi
    key="${item%%=*}"
    raw_val="${item#*=}"
    key_lower="$(printf '%s' "${key}" | tr '[:upper:]' '[:lower:]')"
    val="$(unquote_dsn_val "${raw_val}")"

    case "${key_lower}" in
      sslpassword)
        echo "Error: DSN must not contain sslpassword; supply the TLS key passphrase outside the DSN" >&2
        exit 1
        ;;
      password)
        EXTRACTED_PGPASSWORD="${val}"
        continue
        ;;
      host) DSN_HOST="${val}" ;;
      port) DSN_PORT="${val}" ;;
      user) DSN_USER="${val}" ;;
      dbname) DSN_DBNAME="${val}" ;;
    esac
    clean_parts+=("${key_lower}=${raw_val}")
  done

  if [[ -z "${DSN_HOST}" ]]; then
    echo "Keyword DSN must include host=" >&2
    exit 1
  fi

  SANITIZED_DSN="${clean_parts[*]}"
}

sanitize_dsn() {
  local raw="$1"
  SANITIZED_DSN=""
  EXTRACTED_PGPASSWORD=""
  DSN_HOST=""
  DSN_PORT="5432"
  DSN_USER="$(resolve_db_user)"
  DSN_DBNAME="postgres"

  local lower_prefix
  lower_prefix="$(printf '%s' "${raw:0:13}" | tr '[:upper:]' '[:lower:]')"
  if [[ "${lower_prefix}" == postgres://* || "${lower_prefix}" == postgresql://* ]]; then
    strip_uri_dsn "${raw}"
  else
    strip_keyword_dsn "${raw}"
  fi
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
    sanitize_dsn "${FROM_VALUE}"
    return
  fi

  echo "Invalid --from value '${FROM_SPEC}'. Use empty, pg_dump:<path>, or dsn:<connstr>." >&2
  exit 1
}

generate_config() {
  install -d -m 700 "${CONFIG_DIR}"

  local local_bin=""
  if local_bin="$(find_dblab_local_bin)"; then
    local gen_args=(
      gen-config
      --from "${FROM_SPEC}"
      --pg-version "${PG_VERSION}"
      --max-idle-minutes "${MAX_IDLE_MINUTES}"
      --pool-size "${POOL_SIZE}"
      --pool-name "${POOL_NAME}"
      --dataset-name "${DATASET_NAME}"
      --mount-dir "${MOUNT_DIR}"
      --port "${SERVER_PORT}"
      --ui-port "${UI_PORT}"
      --ui-image "${UI_IMAGE}"
      --output "${CONFIG_DIR}/server.yml"
    )
    if [[ "${SUPABASE}" == "true" ]]; then
      gen_args+=(--supabase)
    fi

    local tmp_pwd=""
    if [[ "${DRY_RUN}" != "true" && "${FROM_KIND}" == "dsn" ]]; then
      tmp_pwd="$(mktemp "${CONFIG_DIR}/.pgpass.XXXXXX")"
      chmod 600 "${tmp_pwd}"
      gen_args+=(--pgpassword-file "${tmp_pwd}")
    fi

    DBLAB_VERIFICATION_TOKEN="${VERIFICATION_TOKEN}" "${local_bin}" "${gen_args[@]}"

    if [[ -n "${tmp_pwd}" ]]; then
      if [[ -s "${tmp_pwd}" ]]; then
        EXTRACTED_PGPASSWORD="$(cat "${tmp_pwd}")"
      fi
      rm -f "${tmp_pwd}"
    fi
    chmod 600 "${CONFIG_DIR}/server.yml"
    return
  fi

  local db_image db_user data_subdir retrieval_block
  db_image="$(resolve_db_image)"
  db_user="$(resolve_db_user)"
  data_subdir=""
  if [[ "${FROM_KIND}" == "dsn" ]]; then
    data_subdir="data"
    if [[ -n "${EXTRACTED_PGPASSWORD}" ]]; then
      echo "warning: password was stripped from connectionString; passing via PGPASSWORD environment variable" >&2
    fi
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
          connectionString: "${SANITIZED_DSN}"
          connection:
            dbname: "${DSN_DBNAME}"
            host: "${DSN_HOST}"
            port: ${DSN_PORT}
            username: "${DSN_USER}"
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
        configs:
          shared_buffers: "256MB"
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

  install -m 600 /dev/null "${CONFIG_DIR}/server.yml"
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

provision:
  dockerImage: "${db_image}"
  portPool:
    from: 6000
    to: 6099
  useSudo: false
  keepUserPasswords: true
  cloneAccessAddresses: "127.0.0.1"
  containerConfig:
    "shm-size": "512mb"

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
  local db_image db_user pgdata_dir snap_name ready
  db_image="$(resolve_db_image)"
  db_user="$(resolve_db_user)"
  pgdata_dir="${MOUNT_DIR}/${POOL_NAME}/${DATASET_NAME}"
  snap_name="${POOL_NAME}/${DATASET_NAME}@initial_data"

  if [[ "${FROM_KIND}" == "dsn" ]]; then
    echo "==> DSN retrieval configured; DBLab engine will run logical sync on startup"
    return
  fi

  if vm_sudo zfs list -t snapshot -H "${snap_name}" >/dev/null 2>&1; then
    echo "==> Initial snapshot ${snap_name} already exists; skipping seed"
    return
  fi

  echo "==> Initializing local PostgreSQL cluster (${db_image}) in ${pgdata_dir}"
  local init_pg_password
  init_pg_password="$(generate_random_hex 24)"
  docker rm -f dblab-local-init >/dev/null 2>&1 || true
  POSTGRES_PASSWORD="${init_pg_password}" docker run -d --name dblab-local-init \
    --platform "${DOCKER_PLATFORM}" \
    -e POSTGRES_PASSWORD \
    -e POSTGRES_USER="${db_user}" \
    -v "${pgdata_dir}:/var/lib/postgresql/data" \
    "${db_image}" >/dev/null

  echo "==> Waiting for Postgres init container to become ready"
  ready=false
  for _ in $(seq 1 45); do
    if docker exec dblab-local-init pg_isready -U "${db_user}" >/dev/null 2>&1; then
      ready=true
      break
    fi
    sleep 1
  done

  if [[ "${ready}" != "true" ]]; then
    echo "Postgres init container failed to become ready within 45s" >&2
    docker logs dblab-local-init >&2 || true
    docker rm -f dblab-local-init >/dev/null 2>&1 || true
    exit 1
  fi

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
  vm_sudo zfs snapshot "${snap_name}"
  vm_sudo zfs set "dblab:datastateat=$(date -u +%Y%m%d%H%M%S)" "${snap_name}"
  vm_sudo zfs set "dle:branch=main" "${snap_name}"
}

cmd_up() {
  parse_from_spec
  ensure_token
  generate_config

  if [[ "${DRY_RUN}" == "true" ]]; then
    echo "==> Dry run: generated ${CONFIG_DIR}/server.yml"
    sed 's/^\([[:space:]]*verificationToken:[[:space:]]*\).*/\1"<redacted>"/' "${CONFIG_DIR}/server.yml"
    return
  fi

  ensure_vm_and_zfs
  seed_initial_data

  echo "==> Starting dblab-server (${DOCKER_PLATFORM})"
  docker rm -f dblab-server >/dev/null 2>&1 || true

  local pgpass_env=()
  local runtime_pgpassword="${EXTRACTED_PGPASSWORD:-${PGPASSWORD:-}}"
  if [[ -n "${runtime_pgpassword}" ]]; then
    pgpass_env=(-e PGPASSWORD)
  fi

  # Mount /var/lib/dblab with rshared and bind ~/.dblab/local/server.yml (0600) read-only into the container.
  PGPASSWORD="${runtime_pgpassword}" docker run -d --name dblab-server \
    --platform "${DOCKER_PLATFORM}" \
    --privileged \
    --restart unless-stopped \
    -v /var/run/docker.sock:/var/run/docker.sock \
    -v "${MOUNT_DIR}:${MOUNT_DIR}:rshared" \
    -v /var/lib/docker:/var/lib/docker \
    -v "${CONFIG_DIR}/server.yml:/home/dblab/configs/server.yml:ro" \
    -e HOSTNAME=dblab-server \
    "${pgpass_env[@]}" \
    -p "127.0.0.1:${SERVER_PORT}:${SERVER_PORT}" \
    "${DBLAB_IMAGE}" >/dev/null

  echo ""
  echo "DBLab local is running (zero Cloud account required)."
  echo "  API:    http://127.0.0.1:${SERVER_PORT}"
  echo "  UI:     http://127.0.0.1:${UI_PORT}"
  echo "  Token:  ${CONFIG_DIR}/token (mode 0600)"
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
  vm_sudo zpool list "${POOL_NAME}" 2>/dev/null || echo "Pool ${POOL_NAME} not found"
  echo "==> Mount Propagation (${MOUNT_DIR}):"
  vm_sudo findmnt -no TARGET,PROPAGATION "${MOUNT_DIR}" 2>/dev/null || echo "Not mounted"
}

cmd_reset() {
  cmd_down
  if [[ "${FORCE}" != "true" ]]; then
    echo "Local containers removed. Pass --force to also destroy ZFS pool ${POOL_NAME} and ${CONFIG_DIR}."
    return
  fi

  if ! vm_sudo zpool list -H "${POOL_NAME}" >/dev/null 2>&1; then
    echo "==> ZFS pool ${POOL_NAME} not found, removing ${CONFIG_DIR}"
    rm -rf "${CONFIG_DIR}"
    echo "Reset complete."
    return
  fi

  # only a pool that the local setup created carries this property. A pool of the same name that
  # was already on the host, for example the pool of a DBLab server, is never destroyed here.
  local created_here
  created_here="$(vm_sudo zfs get -H -o value dblab:local-setup "${POOL_NAME}" 2>/dev/null || true)"
  if [[ "${created_here}" != "on" ]]; then
    echo "ZFS pool ${POOL_NAME} was not created by the local setup and is left in place." >&2
    echo "If it is safe to remove, run: zpool destroy ${POOL_NAME}" >&2
    rm -rf "${CONFIG_DIR}"
    echo "Reset complete, the pool was kept."
    return
  fi

  echo "==> Destroying ZFS pool ${POOL_NAME} and removing ${CONFIG_DIR}"
  vm_sudo zpool destroy -f "${POOL_NAME}" 2>/dev/null || true
  vm_sudo rm -f "${MOUNT_DIR}/zfs-disk.img" 2>/dev/null || true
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
    actual="$(vm_sudo "$@" 2>/dev/null || true)"
    [[ "${actual}" == "${expected}" ]]
  }

  check "Docker CLI available" command -v docker
  check "Docker daemon reachable" docker info
  if [[ "${IS_MACOS}" == "true" ]]; then
    check "Colima installed" command -v colima
    check "Colima profile '${COLIMA_PROFILE}' running" colima status --profile "${COLIMA_PROFILE}"
  fi
  check "OpenZFS installed in host/VM" vm_sudo sh -c 'command -v zpool'
  check "ZFS pool '${POOL_NAME}' ONLINE" check_vm_eq "ONLINE" zpool list -H -o health "${POOL_NAME}"
  check "ZFS autoexpand=on" check_vm_eq "on" zpool get -H -o value autoexpand "${POOL_NAME}"
  check "Mount propagation rshared on ${MOUNT_DIR}" check_vm_eq "shared" findmnt -no PROPAGATION "${MOUNT_DIR}"
  check "Watchdog service active" vm_sudo systemctl is-active --quiet dblab-zfs-watchdog.service

  local local_bin=""
  if local_bin="$(find_dblab_local_bin)"; then
    local wd_args=(
      watchdog-check
      --pool-name "${POOL_NAME}"
      --mount-dir "${MOUNT_DIR}"
      --datasets "${DATASET_NAME}"
      --sudo
    )
    if [[ "${IS_MACOS}" == "true" ]]; then
      wd_args+=(--colima --colima-profile "${COLIMA_PROFILE}")
    fi
    check "Go watchdog health check (dblab-local)" "${local_bin}" "${wd_args[@]}"
  fi

  if [[ "${failures}" -gt 0 ]]; then
    echo "Doctor found ${failures} issue(s). Run 'dblab-local.sh up' to repair." >&2
    exit 1
  fi
  echo "All checks passed."
}

cmd_ttl_sweep() {
  local local_bin=""
  if ! local_bin="$(find_dblab_local_bin)"; then
    echo "dblab-local binary not found. Build it with: (cd engine && go build -o bin/dblab-local ./cmd/dblab-local)" >&2
    exit 1
  fi

  ensure_token
  DBLAB_VERIFICATION_TOKEN="${VERIFICATION_TOKEN}" "${local_bin}" ttl-sweep \
    --api-url "http://127.0.0.1:${SERVER_PORT}" \
    --idle-ttl "${MAX_IDLE_MINUTES}m"
}

case "${ACTION}" in
  up) cmd_up ;;
  down) cmd_down ;;
  status) cmd_status ;;
  reset) cmd_reset ;;
  doctor) cmd_doctor ;;
  ttl-sweep) cmd_ttl_sweep ;;
  help|-h|--help) usage ;;
  *) echo "Unknown command: ${ACTION}" >&2; usage; exit 1 ;;
esac
