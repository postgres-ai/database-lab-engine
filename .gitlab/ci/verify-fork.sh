#!/usr/bin/env bash
# run the trusted upstream suite against the reviewed fork commit on the zfs host.
set -euo pipefail

project=14976868
if [[ $CI_PROJECT_ID != "$project" || $CI_PIPELINE_SOURCE != web ||
      $CI_COMMIT_REF_PROTECTED != true || $CI_COMMIT_BRANCH != "$CI_DEFAULT_BRANCH" ]]; then
  echo "start a new pipeline on the protected upstream default branch" >&2
  exit 1
fi

if [[ ! ${2:-} =~ ^([1-9][0-9]*)@([0-9a-f]{40})$ ]]; then
  echo "enter the MR number and full reviewed SHA in the fork_verify input, e.g. 1311@<40 hex digits>" >&2
  exit 1
fi
iid=${BASH_REMATCH[1]}
sha=${BASH_REMATCH[2]}
major=${1:-}
[[ $major == 17 || $major == 18 ]] || { echo "expected PostgreSQL 17 or 18" >&2; exit 1; }

check_fork() {
  if ! curl -fsS --max-time 20 --header "JOB-TOKEN: $CI_JOB_TOKEN" \
    "https://gitlab.com/api/v4/projects/$project/merge_requests/$iid" |
    jq -e --argjson project "$project" --argjson iid "$iid" --arg sha "$sha" '
      .iid == $iid and .state == "opened" and .target_project_id == $project and
      .source_project_id != null and .source_project_id != $project and .sha == $sha and
      .head_pipeline.project_id == .source_project_id and .head_pipeline.sha == $sha and
      .head_pipeline.source == "merge_request_event" and .head_pipeline.status == "success"
    ' >/dev/null; then
    echo "check that !$iid is open and its fork MR pipeline passed on the reviewed commit $sha" >&2
    exit 1
  fi
}

check_fork
# keep job credentials out of ssh even if the runner has a broad sendenv rule.
# the host fetches and checks the candidate separately from the protected test scripts.
git archive HEAD engine/test .gitlab/ci/fork-host.sh |
  env -i HOME="$HOME" PATH="$PATH" ssh -T -o BatchMode=yes -o StrictHostKeyChecking=yes -o ForwardAgent=no \
    -o ClearAllForwardings=yes dle-fork-host "
      set -eu
      work=\$(mktemp -d \"\$HOME/dle-fork.XXXXXXXX\")
      trap 'rm -rf -- \"\$work\"' EXIT
      cd \"\$work\"
      tar xf -
      bash .gitlab/ci/fork-host.sh $iid $sha $major </dev/null
    "
check_fork
echo "ZFS passed for !$iid at $sha on PostgreSQL $major"
