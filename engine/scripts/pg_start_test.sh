#!/usr/bin/env bash
# 2026 © Postgres.ai
#
# Unit tests for scripts/pg_start.sh syntax, env var precedence, empty PGDATA
# idling, intentional pg_ctl stop handling, and crash detection.

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
PG_START="${SCRIPT_DIR}/pg_start.sh"

fail() {
    echo "FAIL: $*" >&2
    exit 1
}

assert_eq() {
    local expected="$1"
    local actual="$2"
    local label="$3"
    if [ "${expected}" != "${actual}" ]; then
        fail "${label}: expected '${expected}', got '${actual}'"
    fi
}

# 1. Syntax check.
bash -n "${PG_START}"

# 2. Env var resolution precedence.
# shellcheck source=pg_start.sh
source "${PG_START}"

unset PG_SERVER_PORT PGPORT PG_UNIX_SOCKET_DIR PGSOCKET_DIR PGDATA DBLAB_UNHEALTHY_MARKER
resolve_pg_env
assert_eq "5432" "${PG_PORT}" "default port"
assert_eq "/var/run/postgresql" "${SOCKET_DIR}" "default socket dir"
assert_eq "/var/lib/postgresql/data" "${PGDATA}" "default pgdata"

PGPORT="6432" PGSOCKET_DIR="/tmp/sock-fallback" resolve_pg_env
assert_eq "6432" "${PG_PORT}" "PGPORT fallback"
assert_eq "/tmp/sock-fallback" "${SOCKET_DIR}" "PGSOCKET_DIR fallback"

PG_SERVER_PORT="7432" PGPORT="6432" PG_UNIX_SOCKET_DIR="/tmp/sock-dblab" PGSOCKET_DIR="/tmp/sock-fallback" resolve_pg_env
assert_eq "7432" "${PG_PORT}" "PG_SERVER_PORT overrides PGPORT"
assert_eq "/tmp/sock-dblab" "${SOCKET_DIR}" "PG_UNIX_SOCKET_DIR overrides PGSOCKET_DIR"

TMP_ROOT="$(mktemp -d)"
trap 'rm -rf "${TMP_ROOT}"' EXIT

# 3. Empty PGDATA idles cleanly without writing unhealthy marker and exits 0 on SIGTERM.
EMPTY_DATA="${TMP_ROOT}/empty_data"
SOCK_DIR="${TMP_ROOT}/sock_empty"
MARKER="${TMP_ROOT}/unhealthy_empty"
mkdir -p "${EMPTY_DATA}"

PGDATA="${EMPTY_DATA}" PG_UNIX_SOCKET_DIR="${SOCK_DIR}" DBLAB_UNHEALTHY_MARKER="${MARKER}" \
    bash "${PG_START}" >/dev/null 2>&1 &
pid=$!
sleep 0.3
if ! kill -0 "${pid}" 2>/dev/null; then
    fail "empty PGDATA caused pg_start.sh to exit instead of idling"
fi
if [ -f "${MARKER}" ]; then
    fail "empty PGDATA should not create unhealthy marker"
fi
kill -TERM "${pid}"
set +e
wait "${pid}"
rc=$?
set -e
assert_eq "0" "${rc}" "empty PGDATA SIGTERM exit code"

# 4. Mock postgres receiving resolved PG_SERVER_PORT and PG_UNIX_SOCKET_DIR, plus stale postmaster.pid cleanup.
MOCK_BIN="${TMP_ROOT}/mock_bin"
mkdir -p "${MOCK_BIN}"
ARGS_FILE="${TMP_ROOT}/postgres_args"

cat > "${MOCK_BIN}/postgres" <<EOF
#!/usr/bin/env bash
printf '%s\n' "\$@" > "${ARGS_FILE}"
exit "\${MOCK_PG_EXIT:-0}"
EOF
chmod +x "${MOCK_BIN}/postgres"

# 4a. Clean exit (intentional pg_ctl stop) must NOT create unhealthy marker and must idle cleanly.
CLEAN_DATA="${TMP_ROOT}/clean_data"
CLEAN_SOCK="${TMP_ROOT}/sock_clean"
CLEAN_MARKER="${TMP_ROOT}/unhealthy_clean"
mkdir -p "${CLEAN_DATA}"
echo "18" > "${CLEAN_DATA}/PG_VERSION"
echo "999999" > "${CLEAN_DATA}/postmaster.pid"

PATH="${MOCK_BIN}:${PATH}" PGDATA="${CLEAN_DATA}" PG_SERVER_PORT="6001" PG_UNIX_SOCKET_DIR="${CLEAN_SOCK}" \
    DBLAB_UNHEALTHY_MARKER="${CLEAN_MARKER}" MOCK_PG_EXIT="0" \
    bash "${PG_START}" >/dev/null 2>&1 &
pid=$!
sleep 0.4
if ! kill -0 "${pid}" 2>/dev/null; then
    fail "clean postgres exit (0) should idle cleanly for DBLab container lifecycle"
fi
if [ -f "${CLEAN_MARKER}" ]; then
    fail "clean postgres exit (0) must not create unhealthy marker"
fi
if [ -f "${CLEAN_DATA}/postmaster.pid" ]; then
    fail "stale postmaster.pid was not removed"
fi
kill -TERM "${pid}"
set +e
wait "${pid}"
rc=$?
set -e
assert_eq "0" "${rc}" "clean stop SIGTERM exit code"

got_args="$(tr '\n' ' ' < "${ARGS_FILE}")"
case "${got_args}" in
    *"-D ${CLEAN_DATA} -p 6001 -k ${CLEAN_SOCK}"*) ;;
    *) fail "postgres args did not use resolved PG_SERVER_PORT/PG_UNIX_SOCKET_DIR: ${got_args}" ;;
esac

# 4b. Unexpected crash (non-zero exit) writes unhealthy marker and exits immediately with same code.
CRASH_DATA="${TMP_ROOT}/crash_data"
CRASH_SOCK="${TMP_ROOT}/sock_crash"
CRASH_MARKER="${TMP_ROOT}/unhealthy_crash"
mkdir -p "${CRASH_DATA}"
echo "18" > "${CRASH_DATA}/PG_VERSION"

set +e
PATH="${MOCK_BIN}:${PATH}" PGDATA="${CRASH_DATA}" PG_SERVER_PORT="6002" PG_UNIX_SOCKET_DIR="${CRASH_SOCK}" \
    DBLAB_UNHEALTHY_MARKER="${CRASH_MARKER}" MOCK_PG_EXIT="42" \
    bash "${PG_START}" >/dev/null 2>&1
rc=$?
set -e
assert_eq "42" "${rc}" "crash exit code propagation"
if [ ! -f "${CRASH_MARKER}" ]; then
    fail "unexpected postgres crash must create unhealthy marker"
fi

echo "PASS: all pg_start.sh tests succeeded"
