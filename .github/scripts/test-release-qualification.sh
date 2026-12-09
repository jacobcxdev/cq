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
if [[ "$path" == repos/*/actions/workflows/ci.yml/runs* ]]; then
  jq -n \
    --arg sha "${CI_SHA:?}" \
    --arg repository "${CI_REPOSITORY:-${GITHUB_REPOSITORY:?}}" \
    --arg conclusion "${CI_CONCLUSION:-success}" \
    --arg branch "${CI_BRANCH:-main}" \
    --arg event "${CI_EVENT:-push}" \
    '{workflow_runs:[{head_sha:$sha,head_branch:$branch,head_repository:{full_name:$repository},event:$event,status:"completed",conclusion:$conclusion}]}'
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
expect fail CI_CONCLUSION=failure
expect fail CI_BRANCH=feature
expect fail CI_REPOSITORY=another/repository
expect fail CI_EVENT=workflow_dispatch
CI_SHA=1111111111111111111111111111111111111111 expect fail

echo 'Release qualification checks passed: exact main CI provenance.'
