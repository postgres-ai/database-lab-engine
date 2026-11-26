#!/usr/bin/env bash
# 2026 © Postgres.ai
#
# Foreground PostgreSQL entrypoint for DBLab multi-arch containers.
# Supports DBLab container lifecycle:
# - Honors PG_SERVER_PORT (fallback PGPORT, default 5432) and
#   PG_UNIX_SOCKET_DIR (fallback PGSOCKET_DIR, default /var/run/postgresql).
# - Idles cleanly when PGDATA has not been initialized yet so DBLab can exec
#   restore/initdb/pg_ctl workflows into the container.
# - Treats exit code 0 (intentional pg_ctl stop) as a clean stop and idles
#   until container termination without marking the container unhealthy.
# - On unexpected PostgreSQL exit (non-zero), writes UNHEALTHY_MARKER and exits
#   immediately with PostgreSQL's exit code so Docker health checks and the
#   DBLab sync watchdog detect outages without delay.

set -euo pipefail

PG_PID=""
IDLE_PID=""
STOP_REQUESTED=0

resolve_pg_env() {
    UNHEALTHY_MARKER="${DBLAB_UNHEALTHY_MARKER:-/tmp/pg_unhealthy}"
    PGDATA="${PGDATA:-/var/lib/postgresql/data}"
    PG_PORT="${PG_SERVER_PORT:-${PGPORT:-5432}}"
    SOCKET_DIR="${PG_UNIX_SOCKET_DIR:-${PGSOCKET_DIR:-/var/run/postgresql}}"
}

forward_signal() {
    local sig="$1"
    STOP_REQUESTED=1

    if [ -n "${PG_PID}" ] && kill -0 "${PG_PID}" 2>/dev/null; then
        kill "-${sig}" "${PG_PID}" 2>/dev/null || true
        wait "${PG_PID}" 2>/dev/null || true
    fi

    if [ -n "${IDLE_PID}" ] && kill -0 "${IDLE_PID}" 2>/dev/null; then
        kill "-${sig}" "${IDLE_PID}" 2>/dev/null || true
        wait "${IDLE_PID}" 2>/dev/null || true
    fi

    exit 0
}

idle_until_signal() {
    while [ "${STOP_REQUESTED}" -eq 0 ]; do
        sleep 3600 &
        IDLE_PID=$!
        wait "${IDLE_PID}" 2>/dev/null || true
        IDLE_PID=""
    done
    exit 0
}

main() {
    resolve_pg_env

    rm -f "${UNHEALTHY_MARKER}"

    if [ -n "${PG_MAJOR:-}" ] && [ -d "/usr/lib/postgresql/${PG_MAJOR}/bin" ]; then
        export PATH="/usr/lib/postgresql/${PG_MAJOR}/bin:${PATH}"
    fi

    mkdir -p "${SOCKET_DIR}"
    if [ "$(id -u)" -eq 0 ]; then
        chown -R postgres:postgres "${SOCKET_DIR}"
        chmod 2775 "${SOCKET_DIR}"
    fi

    trap 'forward_signal INT' SIGINT
    trap 'forward_signal TERM' SIGTERM
    trap 'forward_signal QUIT' SIGQUIT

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
            echo "pg_start.sh: PGDATA (${PGDATA}) is not initialized yet; idling for DBLab exec lifecycle" >&2
            idle_until_signal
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

    pg_args=(-D "${PGDATA}" -p "${PG_PORT}" -k "${SOCKET_DIR}" "$@")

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

    if [ "${STOP_REQUESTED}" -eq 1 ]; then
        exit 0
    fi

    if [ "${exit_code}" -eq 0 ]; then
        echo "pg_start.sh: postgres stopped cleanly (intentional pg_ctl stop)" >&2
        if [ "${DBLAB_EXIT_ON_CLEAN_STOP:-0}" = "1" ]; then
            exit 0
        fi
        PG_PID=""
        idle_until_signal
    fi

    echo "exit_code=${exit_code} at=$(date -u +%Y-%m-%dT%H:%M:%SZ)" > "${UNHEALTHY_MARKER}"
    echo "pg_start.sh: postgres exited unexpectedly with code ${exit_code}" >&2

    exit "${exit_code}"
}

if [[ "${BASH_SOURCE[0]}" == "$0" ]]; then
    main "$@"
fi
