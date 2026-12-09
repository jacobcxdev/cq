#!/usr/bin/env bash
set -euo pipefail

if (( $# != 1 )) || [[ ! "$1" =~ ^[0-9a-f]{40}$ ]]; then
  echo 'usage: validate-release-qualification.sh COMMIT' >&2
  exit 64
fi

source_commit=$1
repository=${GITHUB_REPOSITORY:?}

runs=$(gh api "repos/$repository/actions/workflows/ci.yml/runs?head_sha=$source_commit&event=push&per_page=100")
if ! jq -e --arg commit "$source_commit" --arg repository "$repository" '
  any(.workflow_runs[];
    .head_sha == $commit and
    .head_branch == "main" and
    .head_repository.full_name == $repository and
    .event == "push" and
    .status == "completed" and
    .conclusion == "success")
' <<<"$runs" >/dev/null; then
  echo 'release commit lacks a successful main CI run' >&2
  exit 1
fi

echo "Verified release qualification: main CI passed for $source_commit"
