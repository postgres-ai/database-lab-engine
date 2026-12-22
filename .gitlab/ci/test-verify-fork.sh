#!/usr/bin/env bash
# exercise the controller locally without contacting gitlab or the zfs host.
set -euo pipefail

tmp=$(mktemp -d)
trap 'rm -rf -- "$tmp"' EXIT
export tmp PATH="$tmp:$PATH"
export CI_PROJECT_ID=14976868 CI_PIPELINE_SOURCE=web CI_COMMIT_REF_PROTECTED=true
export CI_COMMIT_BRANCH=master CI_DEFAULT_BRANCH=master CI_JOB_TOKEN=fixture
sha=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
reviewed="1314@$sha"

cat > "$tmp/mr" <<EOF
{"iid":1314,"state":"opened","source_project_id":42,"target_project_id":14976868,"sha":"$sha",
 "head_pipeline":{"source":"merge_request_event","status":"success","project_id":42,"sha":"$sha"}}
EOF
cat > "$tmp/curl" <<'EOF'
#!/usr/bin/env bash
[[ $* == *"JOB-TOKEN: fixture"* && $* == *"/projects/14976868/merge_requests/1314"* ]] || exit 1
if [[ -f $tmp/sent ]]; then
  jq "${after:-.}" "$tmp/mr"
else
  jq "${before:-.}" "$tmp/mr"
fi
EOF
cat > "$tmp/ssh" <<'EOF'
#!/usr/bin/env bash
set -eu
tmp=${0%/*}
[[ -z ${CI_JOB_TOKEN+x} ]] || { echo "job token reached the ssh client" >&2; exit 1; }
echo "$*" > "$tmp/sent"
tar -tf - > "$tmp/files"
test ! -e "$tmp/host-failed"
EOF
chmod +x "$tmp/curl" "$tmp/ssh"

verify=(bash .gitlab/ci/verify-fork.sh)
reject() {
  jq "${before:-.}" "$tmp/mr" >/dev/null
  jq "${after:-.}" "$tmp/mr" >/dev/null
  if "${verify[@]}" "$1" "${3-$reviewed}" > /dev/null 2>&1; then
    echo "unexpected verification success for $2" >&2
    exit 1
  fi
}

# neither spelling of the variable can substitute for the reviewed input.
export fork_verify="$reviewed" FORK_VERIFY="$reviewed"
reject 17 "empty input" ""
if "${verify[@]}" 17 >/dev/null 2>&1; then
  echo "accepted a missing input" >&2
  exit 1
fi
export fork_verify="999@$sha" FORK_VERIFY="999@$sha"
invalid_sha='(.sha, .head_pipeline.sha) = "master"'
before=$invalid_sha after=$invalid_sha reject 17 "invalid sha" "1314@master"
reject 17 "abbreviated sha" "1314@${sha:0:8}"
reject 17 "invalid mr number" "0@$sha"
CI_COMMIT_REF_PROTECTED=false reject 17 "unprotected branch"
CI_COMMIT_BRANCH=release reject 17 "protected non-default branch"
CI_PIPELINE_SOURCE=push reject 17 "non-manual pipeline"
CI_PROJECT_ID=42 reject 17 "fork pipeline"
reject 16 "unsupported major"
for change in '.state="closed"' '.iid=1' '.sha="stale"' \
  '(.source_project_id, .head_pipeline.project_id) = null' \
  '(.source_project_id, .head_pipeline.project_id) = 14976868' \
  '.target_project_id=42' '.head_pipeline=null' \
  '.head_pipeline.status="failed"' '.head_pipeline.source="push"' \
  '.head_pipeline.project_id=1' '.head_pipeline.sha="stale"'; do
  before=$change reject 17 "$change"
done
test ! -e "$tmp/sent"

# follow the value printed in the fork through the upstream include into both job commands.
hint=$(yq eval '.empty-job.script[0]' .gitlab/ci/fork.yml)
value=$(CI_MERGE_REQUEST_IID=1314 CI_COMMIT_SHA="$sha" bash -c "$hint" | tail -1)
test "$value" = "$reviewed"
input=$(yq eval 'select(documentIndex == 1) | .include[] |
  select(.local == ".gitlab/ci/verify-fork.yml") | .inputs.fork_verify' .gitlab-ci.yml)
test "$input" = '$[[ inputs.fork_verify ]]'
for major in 17 18; do
  script=$(yq eval "select(documentIndex == 1) | .verify-fork-zfs-$major.script" .gitlab/ci/verify-fork.yml)
  bash -c "${script//"$input"/$value}"
  grep -Fq "fork-host.sh 1314 $sha $major" "$tmp/sent"
  grep -Fxq '.gitlab/ci/fork-host.sh' "$tmp/files"
  grep -Fxq 'engine/test/1.synthetic.sh' "$tmp/files"
  rm "$tmp/sent"
done
after='.sha="changed"' reject 17 "push during tests"
test -s "$tmp/sent"
rm "$tmp/sent"
touch "$tmp/host-failed"
reject 18 "failed host suite"
test -s "$tmp/sent"

# exercise the host entry point in a temporary checkout with no real sudo, builds or remote access.
host_script=$PWD/.gitlab/ci/fork-host.sh
export HOME="$tmp" sha
cat > "$tmp/git" <<'EOF'
#!/usr/bin/env bash
case $1 in
  init) mkdir -p candidate/engine/{configs,bin}; touch candidate/engine/bin/dblab ;;
  rev-parse) echo "$sha" ;;
  fetch|checkout) ;;
  *) exit 1 ;;
esac
EOF
cat > "$tmp/sudo" <<'EOF'
#!/usr/bin/env bash
echo "$*" >> "$tmp/docker.log"
if [[ $* == 'docker ps -aq --filter name=^/dblab_upgrade_upgradeclone$' ]]; then
  echo upgrade-id
fi
EOF
chmod +x "$tmp/git" "$tmp/sudo"
ln -s /bin/true "$tmp/make"
cd "$tmp"
if flock .dle-fork-zfs.lock bash "$host_script" 1314 "$sha" 17 2>busy.log; then
  echo "accepted a busy host" >&2
  exit 1
fi
grep -Fxq "the ZFS host is busy" busy.log

for suite in complete missing pg18; do
  mkdir -p "$suite/engine/test"
  touch "$suite"/engine/test/{1.synthetic,2.logical_generic,4.physical_basebackup,6.clone_upgrade}.sh
  echo 'test ! -e upgrade.log' > "$suite/engine/test/_cleanup.sh"
done
echo 'echo "UPGRADE_TEST_RESULT: executed source=17 target=18"' > complete/engine/test/6.clone_upgrade.sh
(cd complete && bash "$host_script" 1314 "$sha" 17)
test "$(grep -Fxc 'docker rm -f upgrade-id' docker.log)" -eq 2
: > docker.log
if (cd missing && bash "$host_script" 1314 "$sha" 17); then
  echo "accepted a missing upgrade result" >&2
  exit 1
fi
grep -Fxq "docker image rm localhost/dblab/dblab-server:$sha" docker.log
grep -Fxq "docker image rm localhost/dblab/pg-upgrade:18-$sha" docker.log
: > docker.log
(cd pg18 && bash "$host_script" 1314 "$sha" 18)
grep -Fxq "docker image rm localhost/dblab/dblab-server:$sha" docker.log
if grep -Fq 'pg-upgrade:' docker.log; then
  echo "unexpected upgrade image for postgres 18" >&2
  exit 1
fi
