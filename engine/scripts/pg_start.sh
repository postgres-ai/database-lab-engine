#!/usr/bin/env bash
# 2026 © Postgres.ai
#
# Foreground PostgreSQL entrypoint for DBLab multi-arch containers.
# Unlike legacy entrypoints that fall back to `sleep infinity` after a crash,
# this script forwards termination signals directly to PostgreSQL and exits
# immediately with PostgreSQL's exit code (also writing /tmp/pg_unhealthy on
# failure) so Docker health checks and the DBLab sync watchdog detect outages
# without delay.

set -euo pipefail

UNHEALTHY_MARKER="/tmp/pg_unhealthy"
PGDATA="${PGDATA:-/var/lib/postgresql/data}"
PGPORT="${PGPORT:-5432}"
SOCKET_DIR="${PGSOCKET_DIR:-/var/run/postgresql}"

rm -f "${UNHEALTHY_MARKER}"

if [ -n "${PG_MAJOR:-}" ] && [ -d "/usr/lib/postgresql/${PG_MAJOR}/bin" ]; then
    export PATH="/usr/lib/postgresql/${PG_MAJOR}/bin:${PATH}"
fi

mkdir -p "${SOCKET_DIR}"
if [ "$(id -u)" -eq 0 ]; then
    chown -R postgres:postgres "${SOCKET_DIR}"
    chmod 2775 "${SOCKET_DIR}"
fi

if [ ! -f "${PGDATA}/PG_VERSION" ]; then
    if [ "${DBLAB_INITDB:-0}" = "1" ]; then
        mkdir -p "${PGDATA}"
        if [ "$(id -u)" -eq 0 ]; then
            chown -R postgres:postgres "${PGDATA}"
            chmod 0700 "${PGDATA}"
            gosu postgres initdb -D "${PGDATA}" --username="${POSTGRES_USER:-postgres}"
        else
            chmod 0700 "${PGDATA}"
            initdb -D "${PGDATA}" --username="${POSTGRES_USER:-postgres}"
        fi
    else
        echo "pg_start.sh: PGDATA (${PGDATA}) does not contain PG_VERSION" >&2
        echo "missing PG_VERSION at $(date -u +%Y-%m-%dT%H:%M:%SZ)" > "${UNHEALTHY_MARKER}"
        exit 1
    fi
fi

# Remove stale postmaster.pid left behind by an abrupt host or container crash
# only when the recorded PID is no longer alive.
if [ -f "${PGDATA}/postmaster.pid" ]; then
    stale_pid="$(head -n 1 "${PGDATA}/postmaster.pid" 2>/dev/null || true)"
    if [ -n "${stale_pid}" ] && ! kill -0 "${stale_pid}" 2>/dev/null; then
        echo "pg_start.sh: removing stale postmaster.pid (pid ${stale_pid} not running)" >&2
        rm -f "${PGDATA}/postmaster.pid"
    fi
fi

PG_PID=""

forward_signal() {
    local sig="$1"
    if [ -n "${PG_PID}" ] && kill -0 "${PG_PID}" 2>/dev/null; then
        kill "-${sig}" "${PG_PID}" 2>/dev/null || true
        wait "${PG_PID}" 2>/dev/null || true
    fi
    exit 0
}

trap 'forward_signal INT' SIGINT
trap 'forward_signal TERM' SIGTERM
trap 'forward_signal QUIT' SIGQUIT

pg_args=(-D "${PGDATA}" -p "${PGPORT}" -k "${SOCKET_DIR}" "$@")

if [ "$(id -u)" -eq 0 ]; then
    gosu postgres postgres "${pg_args[@]}" &
else
    postgres "${pg_args[@]}" &
fi

PG_PID=$!

set +e
wait "${PG_PID}"
exit_code=$?
set -e

if [ "${exit_code}" -ne 0 ]; then
    echo "exit_code=${exit_code} at=$(date -u +%Y-%m-%dT%H:%M:%SZ)" > "${UNHEALTHY_MARKER}"
    echo "pg_start.sh: postgres exited unexpectedly with code ${exit_code}" >&2
fi

exit "${exit_code}"
