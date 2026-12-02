#!/bin/bash
set -euxo pipefail

# end-to-end upgrade test: a dblab 5 engine started over the state that a 4.2.2 engine left behind
# (config, meta/, zfs pool, running clone containers) must report the same instance, keep every
# clone reachable on the same dsn with its data, destroy nothing, and keep working for everyday
# operations and its own restart.

export POSTGRES_VERSION="${POSTGRES_VERSION:-18}"
export DLE_SERVER_PORT="${DLE_SERVER_PORT:-12345}"
export DLE_PORT_POOL_FROM="${DLE_PORT_POOL_FROM:-9000}"
export DLE_PORT_POOL_TO="${DLE_PORT_POOL_TO:-9099}"
export DLE_TEST_MOUNT_DIR="/var/lib/test/dblab_mount"
export DLE_TEST_POOL_NAME="test_dblab_pool"

# the postgresql majors this test runs on. .bash-test-base calls the script for every
# POSTGRES_VERSION of the matrix; a version outside this list reports a skip instead of running.
V42_UPGRADE_MAJORS="${V42_UPGRADE_MAJORS:-17 18}"

# set by a job that must run this test, so a skip there is a failure.
V42_UPGRADE_REQUIRED="${V42_UPGRADE_REQUIRED:-false}"

# the release the upgrade starts from: its engine image, pinned to the digest of the 4.2.2 tag, and
# the example config of its tag. ci checkouts are shallow and carry no tags, so the config comes from
# the public raw url.
V42_VERSION="4.2.2"
V42_IMAGE="postgresai/dblab-server:${V42_VERSION}@sha256:b12601be220b37f5a450a47bdfe04e77d47e165a296bb716a594a36ee8687441"
V42_CONFIG_URL="https://gitlab.com/postgres-ai/database-lab/-/raw/v${V42_VERSION}/engine/configs/config.example.logical_generic.yml"

# the engine the upgrade goes to: the image this pipeline built, named as 1.synthetic.sh names it.
TAG=${TAG:-${CI_COMMIT_REF_SLUG:-"master"}}
V5_IMAGE="registry.gitlab.com/postgres-ai/database-lab/dblab-server:${TAG}"

DLE_SERVER_NAME="dblab_server_v42_upgrade_test"
VERIFICATION_TOKEN="secret_v42_upgrade_token"
BASE_URL="http://localhost:${DLE_SERVER_PORT}"
CLONE_USER="upg_user"
CLONE_PASS="V42UpgradePass!2026"
LOG_FOLLOWER_PID=""

configDir="$HOME/.dblab/engine/configs"
metaDir="$HOME/.dblab/engine/meta"
logsDir="$HOME/.dblab/engine/logs"

# the clones phase 1 builds, and the ones phase 3 leaves: it destroys upg-plain and adds upg-new. the
# helpers that cover a set of clones take their ids as arguments.
PHASE1_CLONE_IDS=(upg-prot upg-plain upg-src upg-onbr)
PHASE3_CLONE_IDS=(upg-prot upg-src upg-onbr upg-new)

# the marker rows each clone holds, sorted. upg-onbr starts from s2, the second snapshot of upg-src,
# so it also holds the two rows upg-src wrote before it. upg-new starts from s3, the snapshot phase 3
# takes of upg-onbr, so it holds upg-onbr's rows and then one of its own.
declare -A EXPECTED_MARKERS=(
  [upg-prot]="upg-prot"
  [upg-plain]="upg-plain"
  [upg-src]="upg-src-1,upg-src-2"
  [upg-onbr]="upg-onbr,upg-src-1,upg-src-2"
  [upg-new]="upg-new,upg-onbr,upg-src-1,upg-src-2"
)

# the scheduled deletion of upg-expiring, far beyond any run of this test.
V42_DELETE_AT="2099-12-31T00:00:00Z"

ZFS_COLUMNS="name,origin,dle:branch,dle:parent,dle:child,dle:root,dle:message,dle:protected_till,dle:delete_at"

# the recordings, one directory each; created by the script in the job's working directory.
OUT="$(pwd)/v42_upgrade_out"

DIR=$(dirname "$0")
COMPARE_JQ="${DIR}/_compare_42.jq"

report_v42_upgrade_test() {
  echo "V42_UPGRADE_RESULT: $1 postgres=${POSTGRES_VERSION}"
}

# compare_42 OLD_FILE NEW_FILE VOLATILE_JSON ALLOWED_JSON prints one line per difference.
compare_42() {
  jq -n -r \
    --slurpfile old "$1" \
    --slurpfile new "$2" \
    --argjson volatile "$3" \
    --argjson allowed "$4" \
    -f "${COMPARE_JQ}"
}

# set by print_diff_lines when it prints a difference.
DIFF_FOUND=false

# print_diff_lines LABEL FILE LINES prints "<label> <file> <line>" for each line, or that there is none.
print_diff_lines() {
  local line
  if [[ -z "$3" ]]; then
    echo "$1 $2: none"
    return 0
  fi
  DIFF_FOUND=true
  while IFS= read -r line; do
    echo "$1 $2 ${line}"
  done <<< "$3"
}

# print_recording_diff LABEL OLD_DIR NEW_DIR VOLATILE_JSON ALLOWED_JSON prints every difference
# between two recordings, each line prefixed with LABEL: the api responses under the comparison rule
# of _compare_42.jq with the given lists, the zfs listing and the clone container identities line by
# line. it sets DIFF_FOUND on a difference, so it has to run in the shell that reads DIFF_FOUND, not
# in a subshell or a pipe; a recording that cannot be compared fails.
print_recording_diff() {
  local label="$1" old="$2" new="$3" file name lines rc
  for file in "${old}"/*.json; do
    name="${file##*/}"
    if ! lines=$(compare_42 "${file}" "${new}/${name}" "$4" "$5"); then
      echo "error: cannot compare ${file} with ${new}/${name}" >&2
      return 1
    fi
    print_diff_lines "${label}" "${name}" "${lines}"
  done

  for name in zfs.txt containers.txt; do
    rc=0
    lines=$(diff -u "${old}/${name}" "${new}/${name}") || rc=$?
    if [[ "${rc}" -gt 1 ]]; then
      echo "error: cannot compare ${old}/${name} with ${new}/${name}" >&2
      return 1
    fi
    print_diff_lines "${label}" "${name}" "${lines}"
  done
}

# runs one crafted pair through the helper and fails the script unless the output is exactly the expected lines.
check_compare_case() {
  local name="$1" expected="$6" actual
  actual=$(compare_42 <(printf '%s' "$2") <(printf '%s' "$3") "$4" "$5")

  if [[ "${actual}" != "${expected}" ]]; then
    echo "error: comparison self-test '${name}' failed" >&2
    printf 'expected:\n%s\nactual:\n%s\n' "${expected}" "${actual}" >&2
    exit 1
  fi
}

# runs one crafted pair through the helper and fails the script unless the helper rejects it with the expected message.
check_compare_rejects() {
  local name="$1" expected="$6" actual
  if actual=$(compare_42 <(printf '%s' "$2") <(printf '%s' "$3") "$4" "$5" 2>&1); then
    echo "error: comparison self-test '${name}' was accepted, expected a rejection" >&2
    exit 1
  fi

  if [[ "${actual}" != *"${expected}"* ]]; then
    echo "error: comparison self-test '${name}' failed with an unexpected message: ${actual}" >&2
    exit 1
  fi
}

# check_recording_case NAME FILE CONTENT EXPECTED writes two recordings that differ only in FILE, which
# holds CONTENT in the new one (none when FILE is empty), and fails the script unless
# print_recording_diff, called in this shell as the phases call it, sets DIFF_FOUND to EXPECTED.
check_recording_case() {
  local name="$1" file="$2" content="$3" expected="$4" old new dir
  old=$(mktemp -d)
  new=$(mktemp -d)
  for dir in "${old}" "${new}"; do
    printf '%s\n' '{"id":"upg-prot","db":{"port":"6000"}}' > "${dir}/clone_upg-prot.json"
    printf '%s\n' $'test_dblab_pool\t-' > "${dir}/zfs.txt"
    printf '%s\n' 'upg-prot id-1 2026-12-01T10:00:00Z' > "${dir}/containers.txt"
  done
  if [[ -n "${file}" ]]; then
    printf '%s\n' "${content}" > "${new}/${file}"
  fi

  DIFF_FOUND=false
  print_recording_diff self-test "${old}" "${new}" "${NONE}" "${NONE}" > /dev/null
  rm -rf "${old}" "${new}"

  if [[ "${DIFF_FOUND}" != "${expected}" ]]; then
    echo "error: recording diff self-test '${name}' left DIFF_FOUND=${DIFF_FOUND}, expected ${expected}" >&2
    exit 1
  fi
}

# what phase 2 lets differ between the 4.2.2 baseline (v42-b) and the first v5 recording (v5-a), by
# path; the value of a listed path is compared by type only, every other value must match. one list
# serves every recorded file: each entry names a path that occurs in one kind of file only.
# status.json holds the clones under cloning.clones, clones.json under clones, and clone_<id>.json at
# its root, so a clone path is listed once per shape, and so is the snapshot a clone embeds, which the
# engine fills from the same snapshot list as snapshots.json.
#
# not listed, though the control diff of phase 1 shows them: retrieving.status, which changes there
# only because skipStartRefresh is switched on between the two 4.2.2 starts, and pools.*.dataStateAt,
# which the first 4.2.2 start reports empty because it reads the pool's dbmarker before its retrieval
# writes it. every later start reads the same dbmarker, with skipStartRefresh on.
V5_VOLATILE=$(jq -n \
  --arg release "intended v5 difference: the release of the running engine" \
  --arg started "the start time of the engine process" \
  --arg pool "zfs space accounting of the live pool, read on every request" \
  --arg clone "zfs used of a running clone, whose postgres keeps writing" \
  --arg cloningTime "the mean of the clones' cloningTime, summed in go map order, so the float result depends on that order (getExpectedCloningTime, same in 4.2.2)" \
  --arg snapshot "zfs used of a snapshot as of the engine's last snapshot list refresh; it grows when the live dataset frees a block only the snapshot holds, as every engine start does to the pool root by chmodding its data directory (preparePoolDirectories, same in 4.2.2) and a running clone does to its own snapshots, and a start reads it before those writes sync" \
  '[
    {path: ["engine", "version"], reason: $release},
    {path: ["engine", "startedAt"], reason: $started},
    {path: ["pools", "*", "fileSystem", "compressRatio"], reason: $pool},
    {path: ["pools", "*", "fileSystem", "dataSize"], reason: $pool},
    {path: ["pools", "*", "fileSystem", "free"], reason: $pool},
    {path: ["pools", "*", "fileSystem", "used"], reason: $pool},
    {path: ["pools", "*", "fileSystem", "usedByClones"], reason: $pool},
    {path: ["pools", "*", "fileSystem", "usedBySnapshots"], reason: $pool},
    {path: ["cloning", "expectedCloningTime"], reason: $cloningTime},
    {path: ["cloning", "clones", "*", "metadata", "cloneDiffSize"], reason: $clone},
    {path: ["clones", "*", "metadata", "cloneDiffSize"], reason: $clone},
    {path: ["metadata", "cloneDiffSize"], reason: $clone},
    {path: ["snapshots", "*", "physicalSize"], reason: $snapshot},
    {path: ["cloning", "clones", "*", "snapshot", "physicalSize"], reason: $snapshot},
    {path: ["clones", "*", "snapshot", "physicalSize"], reason: $snapshot},
    {path: ["snapshot", "physicalSize"], reason: $snapshot}
  ]')

# what the restart of phase 3 lets differ: v5 runs on both sides there, so its release must not change.
V5_RESTART_VOLATILE=$(jq -c 'map(select(.path != ["engine", "version"]))' <<< "${V5_VOLATILE}")

# allowed: keys v5 adds to a response. the recorded endpoints serialize the same pkg/models types in
# 4.2.2 and v5, and no field has been added to those types, so v5 adds none.
V5_ALLOWED='[]'

# an empty entry list, for the comparisons where every value counts: the control diff of phase 1,
# which shows all that changes across a 4.2.2 restart, and the self-test. unlike V5_ALLOWED, it stays
# empty whatever v5 adds.
NONE='[]'

echo "### step 0. self-test the comparison helper and the verdict of a recording diff"
# it needs only jq, so it runs on every major, before the version gate.
REASON='"reason":"self-test"'

check_compare_case "equal" \
  '{"id":"upg-prot","db":{"port":6000},"protected":true}' \
  '{"id":"upg-prot","db":{"port":6000},"protected":true}' "${NONE}" "${NONE}" ''

check_compare_case "missing key" \
  '{"id":"upg-prot","db":{"port":6000,"connStr":"host=x"}}' \
  '{"id":"upg-prot","db":{"port":6000}}' "${NONE}" "${NONE}" 'missing ["db","connStr"]'

check_compare_case "changed type, not compared below" \
  '{"numClones":"1","db":{"port":{"value":6000}}}' \
  '{"numClones":1,"db":{"port":[6000]}}' "${NONE}" "${NONE}" \
  $'type ["db","port"] object -> array\ntype ["numClones"] string -> number'

check_compare_case "changed stable value" \
  '{"id":"upg-prot","db":{"port":6000},"protected":true}' \
  '{"id":"upg-prot","db":{"port":6001},"protected":false}' "${NONE}" "${NONE}" \
  $'value ["db","port"] 6000 -> 6001\nvalue ["protected"] true -> false'

check_compare_case "volatile value change" \
  '{"engine":{"startedAt":"2026-12-01T10:00:00Z"}}' \
  '{"engine":{"startedAt":"2026-12-01T11:00:00Z"}}' "[{\"path\":[\"engine\",\"startedAt\"],${REASON}}]" "${NONE}" ''

check_compare_case "volatile path keeps missing and type checks" \
  '{"engine":{"startedAt":"2026-12-01T10:00:00Z","uptime":1}}' \
  '{"engine":{"startedAt":null}}' \
  "[{\"path\":[\"engine\",\"startedAt\"],${REASON}},{\"path\":[\"engine\",\"uptime\"],${REASON}}]" "${NONE}" \
  $'type ["engine","startedAt"] string -> null\nmissing ["engine","uptime"]'

check_compare_case "allowed v5 key" \
  '{"engine":{"version":"4.2.2"}}' \
  '{"engine":{"version":"4.2.2"},"cloneUpgrade":{"available":false}}' "${NONE}" "[{\"path\":[\"cloneUpgrade\"],${REASON}}]" ''

check_compare_case "unlisted v5 key, not compared below" \
  '{"engine":{"version":"4.2.2"}}' \
  '{"engine":{"version":"4.2.2","edition":"standard"},"cloneUpgrade":{"available":false}}' \
  "${NONE}" "[{\"path\":[\"cloneUpgrade\"],${REASON}}]" 'unexpected ["engine","edition"]'

check_compare_case "allowed array index" \
  '{"snapshots":[{"id":"s1"}]}' \
  '{"snapshots":[{"id":"s1"},{"id":"s2"}]}' "${NONE}" "[{\"path\":[\"snapshots\",\"*\"],${REASON}}]" ''

check_compare_case "reordered arrays" \
  '{"clones":[{"id":"upg-prot"},{"id":"upg-plain"}],"snapshots":[{"id":"s2","clones":["upg-src","upg-onbr"]},{"id":"s1"}],
    "branches":[{"name":"upg-br"},{"name":"main"}],
    "status":{"pools":[{"name":"p2","cloneList":["b","a"]},{"name":"p1"}],"cloning":{"clones":[{"id":"b"},{"id":"a"}]}},
    "branchLog":[{"id":"s2","child":["c2","c1"],"root":["upg-br","main"]}]}' \
  '{"clones":[{"id":"upg-plain"},{"id":"upg-prot"}],"snapshots":[{"id":"s1"},{"id":"s2","clones":["upg-onbr","upg-src"]}],
    "branches":[{"name":"main"},{"name":"upg-br"}],
    "status":{"pools":[{"name":"p1"},{"name":"p2","cloneList":["a","b"]}],"cloning":{"clones":[{"id":"a"},{"id":"b"}]}},
    "branchLog":[{"id":"s2","child":["c1","c2"],"root":["main","upg-br"]}]}' \
  "${NONE}" "${NONE}" ''

check_compare_case "other arrays keep their order" \
  '{"branchLog":[{"id":"s2"},{"id":"s1"}]}' \
  '{"branchLog":[{"id":"s1"},{"id":"s2"}]}' "${NONE}" "${NONE}" \
  $'value ["branchLog",0,"id"] "s2" -> "s1"\nvalue ["branchLog",1,"id"] "s1" -> "s2"'

check_compare_case "array length difference" \
  '{"clones":[{"id":"upg-plain"},{"id":"upg-prot"}],"snapshots":[{"id":"s1"}]}' \
  '{"clones":[{"id":"upg-plain"}],"snapshots":[{"id":"s1"},{"id":"s2"}]}' "${NONE}" "${NONE}" \
  $'missing ["clones",1]\nunexpected ["snapshots",1]'

check_compare_case "wildcard matches every array index" \
  '{"clones":[{"id":"upg-plain","status":{"message":"a"}},{"id":"upg-prot","status":{"message":"b"}}]}' \
  '{"clones":[{"id":"upg-plain","status":{"message":"c"},"v5":1},{"id":"upg-prot","status":{"message":"d"},"v5":2}]}' \
  "[{\"path\":[\"clones\",\"*\",\"status\",\"message\"],${REASON}}]" "[{\"path\":[\"clones\",\"*\",\"v5\"],${REASON}}]" ''

check_compare_case "wildcard does not match an object key" \
  '{"engine":{"version":"4.2.2"}}' \
  '{"engine":{"version":"5.0.0","edition":"standard"}}' \
  "[{\"path\":[\"engine\",\"*\"],${REASON}}]" "[{\"path\":[\"engine\",\"*\"],${REASON}}]" \
  $'value ["engine","version"] "4.2.2" -> "5.0.0"\nunexpected ["engine","edition"]'

check_compare_case "entries match whole paths, not prefixes" \
  '{"engine":{"version":"4.2.2"}}' \
  '{"engine":{"version":"5.0.0","edition":"standard"}}' \
  "[{\"path\":[\"engine\"],${REASON}}]" "[{\"path\":[\"engine\"],${REASON}}]" \
  $'value ["engine","version"] "4.2.2" -> "5.0.0"\nunexpected ["engine","edition"]'

check_compare_rejects "volatile entry without a reason" \
  '{}' '{}' '[{"path":["engine","startedAt"]}]' "${NONE}" 'volatile entry needs a path array and a reason'

check_compare_rejects "allowed entry without a reason" \
  '{}' '{}' "${NONE}" '[{"path":["cloneUpgrade"]}]' 'allowed entry needs a path array and a reason'

check_compare_rejects "empty recording" \
  '' '{}' "${NONE}" "${NONE}" 'old must hold exactly one json document, got 0'

check_compare_rejects "two documents in one recording" \
  '{}' '{}{}' "${NONE}" "${NONE}" 'new must hold exactly one json document, got 2'

# the helper checks every entry before it compares, so a malformed list of the phases fails here.
check_compare_case "phase 2 lists are well formed" '{}' '{}' "${V5_VOLATILE}" "${V5_ALLOWED}" ''

check_compare_case "the restart list keeps engine.version strict" \
  '{"engine":{"version":"5.0.0"}}' '{"engine":{"version":"5.0.1"}}' "${V5_RESTART_VOLATILE}" "${V5_ALLOWED}" \
  'value ["engine","version"] "5.0.0" -> "5.0.1"'

check_recording_case "identical recordings" "" "" false
check_recording_case "an api response differs" clone_upg-prot.json '{"id":"upg-prot","db":{"port":"6001"}}' true
check_recording_case "the zfs listing differs" zfs.txt $'test_dblab_pool/branch\t-' true
check_recording_case "a clone container differs" containers.txt 'upg-prot id-2 2026-12-01T10:00:00Z' true
DIFF_FOUND=false

echo "comparison self-test passed"

echo "### step 1. decide whether this postgresql version is covered"
if [[ " ${V42_UPGRADE_MAJORS} " != *" ${POSTGRES_VERSION} "* ]]; then
  report_v42_upgrade_test "skipped-version-not-supported"
  echo "skip: the 4.2 upgrade test runs on postgresql ${V42_UPGRADE_MAJORS} only"

  if [[ "${V42_UPGRADE_REQUIRED}" == "true" ]]; then
    echo "error: this job is expected to run the 4.2 upgrade test on postgresql ${POSTGRES_VERSION}" >&2
    exit 1
  fi

  exit 0
fi

echo "### step 2. define the helpers of the phases: the engine container, api calls, clone data and recordings"

stop_log_follower() {
  if [[ -n "${LOG_FOLLOWER_PID}" ]]; then
    kill "${LOG_FOLLOWER_PID}" 2>/dev/null || true
    LOG_FOLLOWER_PID=""
  fi
}

# the follower inherits the job's output, which tee waits on, so it has to die with the script. sed
# runs unbuffered, so a line the engine logged is in the job log before the follower is stopped.
start_log_follower() {
  stop_log_follower
  sudo docker logs --follow "${DLE_SERVER_NAME}" 2>&1 | sed -u 's/^/[CONTAINER] /' &
  LOG_FOLLOWER_PID=$!
}

# lets the follower print the last lines of an engine that has stopped: it ends by itself once the
# container stops, and is stopped after 10 s if it does not.
drain_log_follower() {
  for _ in {1..10}; do
    if [[ -z "${LOG_FOLLOWER_PID}" ]] || ! kill -0 "${LOG_FOLLOWER_PID}" 2>/dev/null; then
      break
    fi
    sleep 1
  done
  stop_log_follower
}

# leaves the host clean for the scripts that run after this one: _cleanup.sh removes the engine and
# clone containers, the pool and the meta directory. a failing cleanup fails the script.
cleanup() {
  local rc=$?
  stop_log_follower
  if [[ "${rc}" -ne 0 ]]; then
    echo "=== engine log tail on failure (exit ${rc}) ===" >&2
    sudo docker logs --tail 80 "${DLE_SERVER_NAME}" 2>&1 || true
  fi
  bash "${DIR}/_cleanup.sh"
  exit "${rc}"
}

# pull_image IMAGE retries the pull: docker hub can fail transiently or rate limit.
pull_image() {
  local attempt
  for attempt in 1 2 3; do
    if sudo docker pull "$1"; then
      return 0
    fi
    echo "pull of $1 failed, attempt ${attempt} of 3"
    sleep 10
  done
  return 1
}

# start_engine IMAGE runs an engine container on the shared mounts. every engine of this test, 4.2.2
# and v5 alike, starts through it, so they all run with the same flags, config, meta and pool.
start_engine() {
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
    "$1"
  start_log_follower
}

# stops and removes the engine container only; the clone containers keep running, as in a real
# upgrade. the grace period is above the engine's built-in 30 s shutdown timeout (the shutdownTimeout
# constant of cmd/database-lab/main.go), so the engine saves its clone sessions before it exits. an
# exit code other than 0 is not a clean shutdown and fails the test.
stop_engine() {
  local exit_code
  sudo docker stop --time 60 "${DLE_SERVER_NAME}"
  drain_log_follower
  exit_code=$(sudo docker inspect --format '{{.State.ExitCode}}' "${DLE_SERVER_NAME}")
  if [[ "${exit_code}" != "0" ]]; then
    echo "error: the engine exited with code ${exit_code} instead of shutting down cleanly" >&2
    return 1
  fi
  sudo docker rm "${DLE_SERVER_NAME}"
}

# wait_engine_ready RETRIEVAL_STATUS waits until /status reports that retrieval status and a next
# refresh. the refresh schedule is the last step of Retrieval.Run, so nextRefresh shows up only
# once the engine has started completely. a full start ends at "finished"; a start with
# skipStartRefresh never touches the status, which stays "inactive".
wait_engine_ready() {
  local expected="$1" body=""
  for _ in {1..300}; do
    body=$(curl -fsS --max-time 10 -H "Verification-Token: ${VERIFICATION_TOKEN}" "${BASE_URL}/status" 2>/dev/null || true)
    if jq -e --arg status "${expected}" '.retrieving.status == $status and (.retrieving.nextRefresh // "") != ""' \
      <<< "${body}" > /dev/null 2>&1; then
      return 0
    fi
    echo "database lab engine is not ready yet"
    sleep 1
  done
  echo "error: the engine did not reach retrieval status ${expected} with a refresh schedule; last /status: ${body}" >&2
  return 1
}

# api_call METHOD PATH [JSON_BODY] prints the response body, then the http status on a line of its
# own; a transport error or no answer within a minute fails.
api_call() {
  local method="$1" path="$2" body="${3:-}"
  local args=(-sS --max-time 60 -X "${method}" -H "Verification-Token: ${VERIFICATION_TOKEN}" -w '\n%{http_code}')
  if [[ -n "${body}" ]]; then
    args+=(-H "Content-Type: application/json" -d "${body}")
  fi

  if ! curl "${args[@]}" "${BASE_URL}${path}"; then
    echo "error: ${method} ${path} failed" >&2
    return 1
  fi
}

# api_expect STATUS METHOD PATH [JSON_BODY] prints the response body; a transport error or an http
# status that does not match the glob STATUS fails.
api_expect() {
  local expected="$1" response code
  shift
  if ! response=$(api_call "$@"); then
    return 1
  fi

  code="${response##*$'\n'}"
  response="${response%$'\n'*}"
  # shellcheck disable=SC2053 # STATUS is a glob: 2?? accepts any success
  if [[ "${code}" != ${expected} ]]; then
    echo "error: $1 $2 returned http ${code}, expected ${expected}: ${response}" >&2
    return 1
  fi

  printf '%s\n' "${response}"
}

# api METHOD PATH [JSON_BODY] prints the response body; a transport error or a non-2xx status fails.
api() {
  api_expect '2??' "$@"
}

# check_json BODY MESSAGE JQ_ARGS... fails, printing MESSAGE and BODY, unless jq -e with JQ_ARGS (the
# filter last) holds for BODY. a filter that names a jq variable holds a single-quoted $name, which
# looks like a shell expansion to shellcheck, so each such call carries its own SC2016 directive.
check_json() {
  local body="$1" message="$2"
  shift 2
  if ! jq -e "$@" <<< "${body}" > /dev/null; then
    echo "error: ${message}: ${body}" >&2
    return 1
  fi
}

# wait_clone_ok ID polls the clone until its creation settles: OK passes, FATAL or a timeout fails.
wait_clone_ok() {
  local id="$1" body="" code=""
  for _ in {1..180}; do
    body=$(api GET "/clone/${id}" 2>/dev/null || true)
    code=$(jq -r '.status.code // empty' <<< "${body}" 2>/dev/null || true)
    if [[ "${code}" == "OK" ]]; then
      return 0
    fi
    if [[ "${code}" == "FATAL" ]]; then
      break
    fi
    sleep 1
  done
  echo "error: clone ${id} did not become ready; last response: ${body}" >&2
  return 1
}

# wait_clone_gone ID DATASET polls until the destruction of the clone settles: the api answers 404 for
# it and zfs no longer lists its dataset DATASET, which the engine destroys after it forgets the clone.
wait_clone_gone() {
  local id="$1" dataset="$2" code=""
  for _ in {1..180}; do
    code=$(api_call GET "/clone/${id}" 2>/dev/null | tail -n 1 || true)
    if [[ "${code}" == "404" ]] && ! sudo zfs list -H -o name "${dataset}" > /dev/null 2>&1; then
      return 0
    fi
    sleep 1
  done
  echo "error: clone ${id} was not destroyed: GET /clone/${id} answers http ${code} or zfs still lists ${dataset}" >&2
  return 1
}

# create_clone ID EXTRA_JSON creates a clone of the test user, with the fields of EXTRA_JSON added
# to the request, and waits until it is ready.
create_clone() {
  local id="$1" request body
  request=$(jq -cn --arg id "${id}" --arg user "${CLONE_USER}" --arg pass "${CLONE_PASS}" --argjson extra "$2" \
    '{id: $id, db: {username: $user, password: $pass}} + $extra')
  body=$(api POST /clone "${request}")
  # shellcheck disable=SC2016
  check_json "${body}" "POST /clone did not accept clone ${id}" --arg id "${id}" '.id == $id'
  wait_clone_ok "${id}"
}

clone_port() {
  api GET "/clone/$1" | jq -er '.db.port'
}

# clone_psql PORT ARGS... runs psql as the test user on the test database of a clone, over tcp.
clone_psql() {
  local port="$1"
  shift
  PGPASSWORD="${CLONE_PASS}" psql -X -v ON_ERROR_STOP=1 -h 127.0.0.1 -p "${port}" -U "${CLONE_USER}" -d test "$@"
}

# insert_marker ID MARKER adds one row to the clone's upgrade_marker table.
insert_marker() {
  local port
  port=$(clone_port "$1")
  clone_psql "${port}" \
    -c "create table if not exists upgrade_marker (marker text not null)" \
    -c "insert into upgrade_marker (marker) values ('$2')"
}

# check_clone_markers ID DSN [EXPECTED] fails unless the clone, reached as the test user with the
# libpq connection string DSN, holds exactly the marker rows EXPECTED, by default its own from
# EXPECTED_MARKERS.
check_clone_markers() {
  local id="$1" dsn="$2" expected="${3:-${EXPECTED_MARKERS[$1]}}" actual
  if ! actual=$(PGPASSWORD="${CLONE_PASS}" psql -X -v ON_ERROR_STOP=1 -d "${dsn}" -tAc \
    "select string_agg(marker, ',' order by marker collate \"C\") from upgrade_marker"); then
    echo "error: cannot read the marker rows of clone ${id} with '${dsn}'" >&2
    return 1
  fi

  if [[ "${actual}" != "${expected}" ]]; then
    echo "error: clone ${id} holds the marker rows '${actual}', expected '${expected}'" >&2
    return 1
  fi
}

# check_markers_gone ID DSN fails unless the clone, reached with DSN, holds the seed tables of the pool
# and no upgrade_marker table: the state of the seed snapshot, taken before any marker was written.
check_markers_gone() {
  local id="$1" dsn="$2" actual
  if ! actual=$(PGPASSWORD="${CLONE_PASS}" psql -X -v ON_ERROR_STOP=1 -d "${dsn}" -tAc \
    "select to_regclass('upgrade_marker') is null and to_regclass('pgbench_accounts') is not null"); then
    echo "error: cannot query clone ${id} with '${dsn}'" >&2
    return 1
  fi

  if [[ "${actual}" != "t" ]]; then
    echo "error: clone ${id} still has its upgrade_marker table or lacks the seed tables" >&2
    return 1
  fi
}

# check_live_markers ID [EXPECTED] fails unless the clone answers on the port the api reports and
# holds exactly the marker rows EXPECTED, by default its own.
check_live_markers() {
  local port
  port=$(clone_port "$1")
  check_clone_markers "$1" "host=127.0.0.1 port=${port} user=${CLONE_USER} dbname=test" "${@:2}"
}

# check_markers ID... fails unless each clone answers on the port the api reports and holds exactly
# its marker rows.
check_markers() {
  local id
  for id in "$@"; do
    check_live_markers "${id}"
  done
}

# recorded_dsn DIR ID prints the dsn of the clone recorded in DIR, for the test database, once the
# recorded connStr names the recorded port and the api still reports both. the dsn comes from the
# recording, not from the api, so a clone that moved to another port fails instead of being followed
# there. the connStr names the database of global.database.dbname, postgres, and the marker rows live
# in the test database: the dsn keeps the connStr as it is and names the database once more, after
# it, since libpq takes the last value of a repeated keyword. it runs in a command substitution, where
# errexit does not apply, so every step checks its own result.
recorded_dsn() {
  local dir="$1" id="$2" port conn_str live
  if ! port=$(jq -er '.db.port' "${dir}/clone_${id}.json") || ! conn_str=$(jq -er '.db.connStr' "${dir}/clone_${id}.json"); then
    echo "error: clone ${id}: ${dir##*/} recorded no db.port and db.connStr" >&2
    return 1
  fi

  if [[ " ${conn_str} " != *" port=${port} "* ]]; then
    echo "error: clone ${id}: the recorded connStr '${conn_str}' does not name the recorded port ${port}" >&2
    return 1
  fi

  if ! live=$(api GET "/clone/${id}" | jq -c '{port: .db.port, connStr: .db.connStr}'); then
    return 1
  fi

  if ! jq -e --arg port "${port}" --arg connStr "${conn_str}" '.port == $port and .connStr == $connStr' \
    <<< "${live}" > /dev/null; then
    echo "error: clone ${id}: the api reports ${live}, ${dir##*/} recorded port ${port} and connStr '${conn_str}'" >&2
    return 1
  fi

  printf '%s dbname=test\n' "${conn_str}"
}

# check_recorded_dsns DIR ID... fails unless each clone keeps the dsn recorded in DIR and a
# connection with it finds exactly the clone's marker rows.
check_recorded_dsns() {
  local dir="$1" id dsn
  shift
  for id in "$@"; do
    if ! dsn=$(recorded_dsn "${dir}" "${id}"); then
      return 1
    fi
    check_clone_markers "${id}" "${dsn}"
  done
}

# check_zfs_value PROPERTY NAME EXPECTED fails unless the zfs PROPERTY of the dataset or snapshot NAME
# is EXPECTED.
check_zfs_value() {
  local actual
  if ! actual=$(sudo zfs get -H -o value "$1" "$2"); then
    echo "error: cannot read $1 of $2" >&2
    return 1
  fi

  if [[ "${actual}" != "$3" ]]; then
    echo "error: $1 of $2 is '${actual}', expected '$3'" >&2
    return 1
  fi
}

# container_running NAME fails unless the container NAME exists and runs.
container_running() {
  local running
  if ! running=$(sudo docker inspect --format '{{.State.Running}}' "$1"); then
    echo "error: container $1 does not exist" >&2
    return 1
  fi

  if [[ "${running}" != "true" ]]; then
    echo "error: container $1 does not run" >&2
    return 1
  fi
}

# check_v5_clones ID... fails unless GET /api/v5/clones answers in the v5 envelope and lists exactly
# the given clones.
check_v5_clones() {
  local expected body
  expected=$(jq -cn '$ARGS.positional | sort' --args "$@")
  body=$(api GET /api/v5/clones)
  # shellcheck disable=SC2016
  check_json "${body}" "GET /api/v5/clones does not list exactly the clones ${expected}" \
    --argjson ids "${expected}" '.ok == true and ([.data[].id] | sort) == $ids'
}

# record_state DIR ID... writes one recording of the clones ID...: the api responses, each list under
# its key as _compare_42.jq expects, the zfs dataset and property listing, and the identity of each
# clone container (name, id, start time), both as sorted text.
#
# it reads the snapshots first. a clone reports the snapshot it came from as last read into the
# engine's snapshot cache, whose clones list is filled only when the snapshots are read: by
# GET /snapshots, a snapshot change, a clone creation (before it adds the new clone), engine start
# (before it loads the clones) and the metrics collector every 15 s. 4.2.2 and v5 both work this way,
# so no recording depends on that timer.
record_state() {
  local dir="$1" id
  shift
  mkdir -p "${dir}"
  api GET /snapshots > /dev/null
  api GET /status | jq '.' > "${dir}/status.json"
  api GET /clones | jq '{clones: .}' > "${dir}/clones.json"
  api GET /snapshots | jq '{snapshots: .}' > "${dir}/snapshots.json"
  api GET /branches | jq '{branches: .}' > "${dir}/branches.json"
  api GET /branch/upg-br/log | jq '{branchLog: .}' > "${dir}/branch_log.json"
  for id in "$@"; do
    api GET "/clone/${id}" | jq '.' > "${dir}/clone_${id}.json"
  done

  sudo zfs list -t all -H -o "${ZFS_COLUMNS}" -r "${DLE_TEST_POOL_NAME}" | LC_ALL=C sort > "${dir}/zfs.txt"
  sudo docker inspect --format '{{.Name}} {{.Id}} {{.State.StartedAt}}' "$@" \
    | sed 's|^/||' | LC_ALL=C sort > "${dir}/containers.txt"
}

echo "### step 3. phase 1: prepare the host, the engine images and the pool"
trap cleanup EXIT

rm -rf "${OUT}"
mkdir -p "${OUT}"

bash "${DIR}/_prerequisites.ubuntu.sh"

# both images are pulled up front, so a missing image fails before phase 1 and the switch to v5
# does not wait for a pull while no engine runs.
for image in "${V42_IMAGE}" "${V5_IMAGE}"; do
  if ! pull_image "${image}"; then
    echo "error: cannot pull ${image}" >&2
    exit 1
  fi
done

bash "${DIR}/_zfs.file.sh"

echo "### step 4. phase 1: seed the pool with a postgresql data directory, as 1.synthetic.sh does"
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

# wait_seed_database WHEN waits until the seed database answers, and fails naming WHEN if it never does.
wait_seed_database() {
  for _ in {1..300}; do
    check_database_readiness && return 0
    echo "test database is not ready yet"
    sleep 1
  done
  echo "error: the seed database never became ready $1" >&2
  return 1
}

wait_seed_database "after initdb"
sudo docker restart dblab_pg_initdb
wait_seed_database "after its restart"

sudo docker exec dblab_pg_initdb psql -U postgres -c 'create database test'
sudo docker exec dblab_pg_initdb pgbench -U postgres -i -s 1 test

sudo docker stop dblab_pg_initdb
sudo docker rm dblab_pg_initdb

echo "### step 5. phase 1: write the 4.2.2 config, edited as 1.synthetic.sh edits its own"
mkdir -p "${configDir}" "${metaDir}" "${logsDir}"

curl -fsSL --retry 5 --retry-delay 3 --retry-connrefused --output "${configDir}/server.yml" "${V42_CONFIG_URL}"

yq eval -i '
  .global.debug = true |
  .platform.enableTelemetry = false |
  .embeddedUI.enabled = false |
  .server.port = env(DLE_SERVER_PORT) |
  .provision.portPool.from = env(DLE_PORT_POOL_FROM) |
  .provision.portPool.to = env(DLE_PORT_POOL_TO) |
  .poolManager.mountDir = env(DLE_TEST_MOUNT_DIR) |
  del(.retrieval.jobs[] | select(. == "logicalDump")) |
  del(.retrieval.jobs[] | select(. == "logicalRestore")) |
  .databaseContainer.dockerImage = "registry.gitlab.com/postgres-ai/custom-images/extended-postgres:" + strenv(POSTGRES_VERSION)
' "${configDir}/server.yml"

# a refresh during the test would take a new snapshot, and once phase 3 moves the head of upg-br, it
# would destroy upg-src's origin together with everything built on it. the example's "0 0 * * 1"
# fires whenever a run crosses a monday midnight, so the timetable fires once a year instead, at the
# day and time 24 hours before this run, which stays in the past whatever the engine's time zone.
# it is a real schedule rather than none, so /status keeps a nextRefresh: the readiness wait
# relies on it and the comparison checks it. cloning.maxIdleMinutes keeps the example's 120: the
# script ends far below it, so the idle check runs over the 4.2 clones without removing any.
V42_REFRESH_TIMETABLE=$(date -u -d '1 day ago' '+%-M %-H %-d %-m *')
export V42_REFRESH_TIMETABLE
yq eval -i '.retrieval.refresh.timetable = strenv(V42_REFRESH_TIMETABLE)' "${configDir}/server.yml"

# prints the settings this test depends on and fails when the download is not the expected config.
yq eval -e '.retrieval, .cloning' "${configDir}/server.yml"

echo "### step 6. phase 1: start 4.2.2 and build the state through its api"
sudo docker rm -f "${DLE_SERVER_NAME}" || true
start_engine "${V42_IMAGE}"
wait_engine_ready finished

# a protected clone takes cloning.protectionLeaseDurationMinutes (1440) unless the request names a
# duration, capped at cloning.protectionMaxDurationMinutes (10080). the request asks for the cap,
# seven days: longer than the job, and outside the 24-hour protectionExpiryWarningMinutes window,
# so no expiry warning fires during the test.
create_clone upg-prot '{"protected":true,"protectionDurationMinutes":10080}'
BODY=$(api GET /clone/upg-prot)
check_json "${BODY}" "upg-prot is not protected with an expiry" '.protected == true and (.protectedTill // "") != ""'
insert_marker upg-prot upg-prot

create_clone upg-plain '{}'
BODY=$(api GET /clone/upg-plain)
check_json "${BODY}" "upg-plain is protected" '.protected == false'
insert_marker upg-plain upg-plain

BODY=$(api POST /branch '{"branchName":"upg-br","baseBranch":"main"}')
check_json "${BODY}" "POST /branch did not create upg-br" '.name == "upg-br"'
create_clone upg-src '{"branch":"upg-br"}'
insert_marker upg-src upg-src-1

S1=$(api POST /branch/snapshot '{"cloneID":"upg-src","message":"upg-s1"}' | jq -er '.snapshotID')
# a branch snapshot is named after the current second, and s2 is taken of the same dataset as s1.
sleep 1
insert_marker upg-src upg-src-2
S2=$(api POST /branch/snapshot '{"cloneID":"upg-src","message":"upg-s2"}' | jq -er '.snapshotID')

# both are snapshots of upg-src's dataset in the 4.2 layout <pool>/branch/<branch>/<clone>/r<revision>.
SRC_DATASET="${DLE_TEST_POOL_NAME}/branch/upg-br/upg-src/r0"
if [[ "${S1}" != "${SRC_DATASET}@"* || "${S2}" != "${SRC_DATASET}@"* ]]; then
  echo "error: unexpected branch snapshots ${S1} and ${S2}, expected snapshots of ${SRC_DATASET}" >&2
  exit 1
fi

# s2 is the head of upg-br, and s1 is neither a branch head nor a clone origin: only its protection
# keeps it through a snapshot cleanup. without a duration, and with retention.protectionMaxDurationMinutes
# at 0, 4.2.2 stores dle:protected_till=forever.
BODY=$(api GET /branches)
# shellcheck disable=SC2016
check_json "${BODY}" "upg-br does not have ${S2} as its head" --arg s2 "${S2}" \
  'any(.[]; .name == "upg-br" and .snapshotID == $s2)'
BODY=$(api PATCH "/snapshot/${S1}" '{"protected":true}')
check_json "${BODY}" "PATCH /snapshot/${S1} did not protect it" '.protected == true'

# a snapshot id in the request decides the branch, so the clone lands on upg-br without naming it.
ONBR_FIELDS=$(jq -cn --arg s2 "${S2}" '{snapshot: {id: $s2}}')
create_clone upg-onbr "${ONBR_FIELDS}"
BODY=$(api GET /clone/upg-onbr)
# shellcheck disable=SC2016
check_json "${BODY}" "upg-onbr is not on upg-br from ${S2}" --arg s2 "${S2}" '.branch == "upg-br" and .snapshot.id == $s2'
insert_marker upg-onbr upg-onbr

BODY=$(api POST /branch '{"branchName":"upg-expiring","baseBranch":"main"}')
check_json "${BODY}" "POST /branch did not create upg-expiring" '.name == "upg-expiring"'
BODY=$(api PATCH /branch/upg-expiring "{\"deleteAt\":\"${V42_DELETE_AT}\"}")
check_json "${BODY}" "PATCH /branch/upg-expiring did not set its deleteAt" \
  '.name == "upg-expiring" and (.deleteAt // "") != ""'

check_markers "${PHASE1_CLONE_IDS[@]}"

echo "### step 7. phase 1: record v42-a, restart 4.2.2 as the control, record v42-b"
record_state "${OUT}/v42-a" "${PHASE1_CLONE_IDS[@]}"

# skipStartRefresh keeps every later start, of 4.2.2 and of v5, from running retrieval again and
# taking a new snapshot. the config is edited while no engine runs, so nothing reloads it halfway.
stop_engine
yq eval -i '.retrieval.refresh.skipStartRefresh = true' "${configDir}/server.yml"
start_engine "${V42_IMAGE}"
wait_engine_ready inactive

record_state "${OUT}/v42-b" "${PHASE1_CLONE_IDS[@]}"
check_markers "${PHASE1_CLONE_IDS[@]}"

# a difference here is not a failure: it is what changes across a 4.2.2 restart on its own, the
# input for the volatile list on v5.
echo "=== control diff v42-a -> v42-b: changes across a 4.2.2 restart, not a failure ==="
print_recording_diff control-diff "${OUT}/v42-a" "${OUT}/v42-b" "${NONE}" "${NONE}"
echo "=== end of control diff ==="

echo "### step 8. phase 2: replace the 4.2.2 engine with v5"
# only the engine container changes: v5 starts with the same flags and mounts, on the server.yml
# 4.2.2 last ran with, while the clone containers keep running. skipStartRefresh is still on, so v5
# starts without a refresh and its retrieval status stays "inactive".
stop_engine
start_engine "${V5_IMAGE}"
wait_engine_ready inactive

echo "### step 9. phase 2: record v5-a and compare it with the 4.2.2 baseline v42-b"
record_state "${OUT}/v5-a" "${PHASE1_CLONE_IDS[@]}"

DIFF_FOUND=false
echo "=== upgrade diff v42-b -> v5-a: every difference fails the test ==="
print_recording_diff upgrade-diff "${OUT}/v42-b" "${OUT}/v5-a" "${V5_VOLATILE}" "${V5_ALLOWED}"
echo "=== end of upgrade diff ==="

# the dsn checks run before the verdict on the diff, so one run reports both.
check_recorded_dsns "${OUT}/v42-b" "${PHASE1_CLONE_IDS[@]}"
check_v5_clones "${PHASE1_CLONE_IDS[@]}"

if [[ "${DIFF_FOUND}" == "true" ]]; then
  echo "error: the v5 recording differs from the 4.2.2 baseline, see the upgrade-diff lines above" >&2
  exit 1
fi

echo "### step 10. phase 3: run everyday operations on v5 over the upgraded state"
# every call goes to the root api 4.2.2 served. each response is checked, and so are the clone, its
# dataset and its container afterwards. async calls are polled until they settle.

# reset upg-plain to the head of main, named explicitly. that head is the seed snapshot: retrieval took
# it before any clone existed, and nothing was snapshotted onto main since. so after the reset
# upg-plain holds the seed tables and no upgrade_marker table, which its own marker row created. the
# reset recreates the clone's container on the same port, so the dsn 4.2.2 returned still reaches it.
MAIN_HEAD=$(api GET /branches | jq -er '.[] | select(.name == "main") | .snapshotID')
RESET_REQUEST=$(jq -cn --arg id "${MAIN_HEAD}" '{snapshotID: $id}')
api POST /clone/upg-plain/reset "${RESET_REQUEST}" > /dev/null
wait_clone_ok upg-plain

BODY=$(api GET /clone/upg-plain)
# shellcheck disable=SC2016
check_json "${BODY}" "upg-plain is not on the head ${MAIN_HEAD} of main after its reset" \
  --arg head "${MAIN_HEAD}" '.branch == "main" and .snapshot.id == $head'
check_zfs_value origin "${DLE_TEST_POOL_NAME}/branch/main/upg-plain/r0" "${MAIN_HEAD}"
container_running upg-plain

PLAIN_DSN=$(recorded_dsn "${OUT}/v42-b" upg-plain)
check_markers_gone upg-plain "${PLAIN_DSN}"

# a snapshot of upg-onbr becomes the head of upg-br in place of s2, its parent. it is taken of
# upg-onbr's dataset, in the 4.2 layout phase 1 created it with.
S3=$(api POST /branch/snapshot '{"cloneID":"upg-onbr","message":"upg-s3"}' | jq -er '.snapshotID')
if [[ "${S3}" != "${DLE_TEST_POOL_NAME}/branch/upg-br/upg-onbr/r0@"* ]]; then
  echo "error: unexpected branch snapshot ${S3}, expected a snapshot of upg-onbr's dataset" >&2
  exit 1
fi
check_zfs_value dle:branch "${S3}" upg-br
check_zfs_value dle:parent "${S3}" "${S2}"

# a branch created from a snapshot is a dataset cloned from it, with a first snapshot of its own as
# its head, whose parent is that snapshot. upg-br2 therefore reports upg-br as its parent branch.
BR2_REQUEST=$(jq -cn --arg s3 "${S3}" '{branchName: "upg-br2", snapshotID: $s3}')
BODY=$(api POST /branch "${BR2_REQUEST}")
check_json "${BODY}" "POST /branch did not create upg-br2" '.name == "upg-br2"'

BR2_DATASET="${DLE_TEST_POOL_NAME}/branch/upg-br2"
BRANCHES=$(api GET /branches)
# shellcheck disable=SC2016
check_json "${BRANCHES}" "GET /branches does not show main, upg-br on ${S3} and upg-br2 from it" \
  --arg main "${MAIN_HEAD}" --arg s3 "${S3}" --arg br2 "${BR2_DATASET}" '
  ([.[].name] | sort) == ["main", "upg-br", "upg-br2", "upg-expiring"]
  and any(.[]; .name == "main" and .snapshotID == $main)
  and any(.[]; .name == "upg-br" and .snapshotID == $s3)
  and any(.[]; .name == "upg-br2" and .parent == "upg-br" and (.snapshotID | startswith($br2 + "@")))'
BR2_HEAD=$(jq -er '.[] | select(.name == "upg-br2") | .snapshotID' <<< "${BRANCHES}")
check_zfs_value origin "${BR2_DATASET}" "${S3}"
check_zfs_value dle:parent "${BR2_HEAD}" "${S3}"

# a clone on upg-br starts from its new head, so upg-new first holds upg-onbr's rows as s3 caught
# them, then a row of its own.
create_clone upg-new '{"branch":"upg-br"}'
BODY=$(api GET /clone/upg-new)
# shellcheck disable=SC2016
check_json "${BODY}" "upg-new is not on the head ${S3} of upg-br" --arg s3 "${S3}" '.branch == "upg-br" and .snapshot.id == $s3'
check_zfs_value origin "${DLE_TEST_POOL_NAME}/branch/upg-br/upg-new/r0" "${S3}"
container_running upg-new

check_live_markers upg-new "upg-onbr,upg-src-1,upg-src-2"
insert_marker upg-new upg-new
check_live_markers upg-new

# destroying upg-plain removes it from the api, its container and its whole dataset
# <pool>/branch/main/upg-plain, of which r0 was the only revision. that nothing else went with it is
# checked against the recordings once v5-b is recorded.
api DELETE /clone/upg-plain > /dev/null
wait_clone_gone upg-plain "${DLE_TEST_POOL_NAME}/branch/main/upg-plain"

EXPECTED_IDS=$(jq -cn '$ARGS.positional | sort' --args "${PHASE3_CLONE_IDS[@]}")
BODY=$(api GET /clones)
# shellcheck disable=SC2016
check_json "${BODY}" "GET /clones does not list exactly ${EXPECTED_IDS} after upg-plain was destroyed" \
  --argjson ids "${EXPECTED_IDS}" '([.[].id] | sort) == $ids'
CONTAINER_NAMES=$(sudo docker ps --all --format '{{.Names}}')
if grep -Fxq upg-plain <<< "${CONTAINER_NAMES}"; then
  echo "error: the container of the destroyed clone upg-plain still exists" >&2
  exit 1
fi

# a protected clone refuses destruction as in 4.2.2, where destroyPreChecks answers 400 "clone is
# protected"; upg-prot keeps running with its data.
BODY=$(api_expect 400 DELETE /clone/upg-prot)
check_json "${BODY}" "DELETE /clone/upg-prot did not answer the protected clone error" \
  '.code == "BAD_REQUEST" and .message == "clone is protected"'
BODY=$(api GET /clone/upg-prot)
check_json "${BODY}" "upg-prot is not ready and protected after the refused destroy" '.status.code == "OK" and .protected == true'
check_recorded_dsns "${OUT}/v42-b" upg-prot

# s1 keeps the protection 4.2.2 wrote as dle:protected_till=forever, and it refuses deletion as in
# 4.2.2, where destroySnapshotByID answers 400 "snapshot <id> is protected".
BODY=$(api_expect 400 DELETE "/snapshot/${S1}")
# shellcheck disable=SC2016
check_json "${BODY}" "DELETE /snapshot/${S1} did not answer the protected snapshot error" \
  --arg message "snapshot ${S1} is protected" '.code == "BAD_REQUEST" and .message == $message'

echo "### step 11. phase 3: record v5-b, restart v5, record v5-c and compare them"
record_state "${OUT}/v5-b" "${PHASE3_CLONE_IDS[@]}"

# phase 3 destroyed upg-plain's datasets and nothing else: every other dataset and snapshot of v5-a
# is still listed in v5-b.
LOST=$(LC_ALL=C comm -23 \
  <(cut -f1 "${OUT}/v5-a/zfs.txt" | grep -Ev "^${DLE_TEST_POOL_NAME}/branch/main/upg-plain(/|\$)" | LC_ALL=C sort) \
  <(cut -f1 "${OUT}/v5-b/zfs.txt" | LC_ALL=C sort))
if [[ -n "${LOST}" ]]; then
  echo "error: phase 3 removed datasets or snapshots other than upg-plain's:" >&2
  printf '%s\n' "${LOST}" >&2
  exit 1
fi

# phase 3 recreated upg-plain's container and then removed it, and started upg-new's. the containers
# of the other clones are still the ones 4.2.2 started.
if ! UNTOUCHED_DIFF=$(diff -u <(grep -v '^upg-plain ' "${OUT}/v5-a/containers.txt") \
  <(grep -v '^upg-new ' "${OUT}/v5-b/containers.txt")); then
  echo "error: phase 3 changed the containers of clones it did not reset, create or destroy:" >&2
  printf '%s\n' "${UNTOUCHED_DIFF}" >&2
  exit 1
fi

# the restart stops and starts the engine as the switch of phase 2 did, now with the v5 image on both
# sides. skipStartRefresh stays on and the refresh timetable cannot fire: since s3 moved the head of
# upg-br, no branch head or head origin keeps upg-src's origin, and a refresh would destroy it.
stop_engine
start_engine "${V5_IMAGE}"
wait_engine_ready inactive
record_state "${OUT}/v5-c" "${PHASE3_CLONE_IDS[@]}"

DIFF_FOUND=false
echo "=== restart diff v5-b -> v5-c: every difference fails the test ==="
print_recording_diff restart-diff "${OUT}/v5-b" "${OUT}/v5-c" "${V5_RESTART_VOLATILE}" "${V5_ALLOWED}"
echo "=== end of restart diff ==="

# s1 is neither a branch head nor a clone origin: only its protection keeps it.
BODY=$(api GET /snapshots)
# shellcheck disable=SC2016
check_json "${BODY}" "snapshot ${S1} is missing or not protected after the v5 restart" \
  --arg s1 "${S1}" 'any(.[]; .id == $s1 and .protected == true)'
check_zfs_value dle:protected_till "${S1}" forever

# upg-expiring keeps the deletion time 4.2.2 reported for it.
DELETE_AT=$(jq -er '.branches[] | select(.name == "upg-expiring") | .deleteAt' "${OUT}/v42-b/branches.json")
BODY=$(api GET /branches)
# shellcheck disable=SC2016
check_json "${BODY}" "branch upg-expiring is missing or lost its deleteAt ${DELETE_AT} after the v5 restart" \
  --arg deleteAt "${DELETE_AT}" 'any(.[]; .name == "upg-expiring" and .deleteAt == $deleteAt)'

# every clone answers on the dsn it was given, the 4.2 clones on the one 4.2.2 returned, and holds
# exactly its marker rows.
check_recorded_dsns "${OUT}/v42-b" upg-prot upg-src upg-onbr
check_recorded_dsns "${OUT}/v5-b" upg-new
check_v5_clones "${PHASE3_CLONE_IDS[@]}"

if [[ "${DIFF_FOUND}" == "true" ]]; then
  echo "error: the v5 recording after the restart differs from the one before it, see the restart-diff lines above" >&2
  exit 1
fi

echo "### step 12. report the run; the exit trap cleans up"
report_v42_upgrade_test "executed"
