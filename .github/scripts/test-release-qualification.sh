#!/usr/bin/env bash
set -euo pipefail

validator="$(cd "$(dirname "$0")" && pwd)/validate-release-qualification.sh"
root=$(mktemp -d "${TMPDIR:-/tmp}/cq-release-qualification.XXXXXX")
trap 'rm -rf "$root"' EXIT
mkdir "$root/bin"

cat >"$root/bin/gh" <<'SH'
#!/usr/bin/env bash
set -euo pipefail
path=${2:?}
if [[ "$path" == repos/*/commits/*/status ]]; then
  commit=${path%/status}
  commit=${commit##*/}
  jq -n --arg sha "${STATUS_SHA:-$commit}" --arg state "${STATUS_STATE:-success}" \
    '{sha:$sha,statuses:[{context:"cq/live-normal-routing",state:$state}]}'
  exit
fi
if [[ "$path" == repos/*/actions/workflows/ci.yml/runs* ]]; then
  jq -n \
    --arg sha "${CI_SHA:?}" \
    --arg repository "${GITHUB_REPOSITORY:?}" \
    --arg conclusion "${CI_CONCLUSION:-success}" \
    --arg branch "${CI_BRANCH:-main}" \
    '{workflow_runs:[{head_sha:$sha,head_branch:$branch,head_repository:{full_name:$repository},event:"push",status:"completed",conclusion:$conclusion}]}'
  exit
fi
exit 1
SH
chmod +x "$root/bin/gh"

export PATH="$root/bin:$PATH" GITHUB_REPOSITORY=release-test/repository
commit=0123456789abcdef0123456789abcdef01234567
export CI_SHA=$commit

expect() {
  local expected=$1
  shift
  if env "$@" bash "$validator" "$commit" >"$root/result" 2>&1; then
    actual=pass
  else
    actual=fail
  fi
  if [[ "$actual" != "$expected" ]]; then
    cat "$root/result" >&2
    echo "release qualification: expected $expected, got $actual" >&2
    exit 1
  fi
}

expect pass
expect fail STATUS_STATE=failure
expect fail STATUS_SHA=1111111111111111111111111111111111111111
expect fail CI_CONCLUSION=failure
expect fail CI_BRANCH=feature
CI_SHA=1111111111111111111111111111111111111111 expect fail

echo 'Release qualification checks passed: live status and exact main CI provenance.'
