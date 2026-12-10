#!/usr/bin/env bash
set -euo pipefail

script=$1
step=${2:-$(basename "${script}" .sh)}
log_dir=engine/test/ci-logs
log_file="${log_dir}/${step}.log"
mkdir -p "${log_dir}"

printf 'Running %s\n' "${step}"
# Keep the script's output, but drop xtrace expansions, which can include credentials.
if BASH_XTRACEFD=9 bash "${script}" 9>/dev/null >"${log_file}" 2>&1; then
  printf 'Passed %s\n' "${step}"
else
  status=$?
  printf 'Failed %s (exit %s). Full output: %s\n' "${step}" "${status}" "${log_file}" >&2
  tail -n 100 "${log_file}" | tail -c 32768 >&2
  exit "${status}"
fi
