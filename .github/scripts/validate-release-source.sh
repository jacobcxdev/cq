#!/usr/bin/env bash
set -euo pipefail

if (( $# > 1 )) || [[ $# -eq 1 && "$1" != --coordinator ]]; then
  echo 'usage: validate-release-source.sh [--coordinator]' >&2
  exit 64
fi

if [[ ! "${GITHUB_REF:-}" =~ ^refs/tags/v[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
  echo 'release must run against a stable version tag' >&2
  exit 1
fi

git fetch --no-tags origin main
main_commit=$(git rev-parse --verify 'FETCH_HEAD^{commit}')
release_commit=$(git rev-parse --verify "$GITHUB_REF^{commit}")
if [[ "$release_commit" != "$(git rev-parse HEAD)" ]]; then
  echo 'release tag does not identify the checked-out commit' >&2
  exit 1
fi
if [[ "$release_commit" != "$main_commit" ]]; then
  echo 'release tag must identify current reviewed main; update main and tag its final commit' >&2
  exit 1
fi

if [[ $# -eq 1 ]]; then
  tag=${GITHUB_REF#refs/tags/}
  tag_object=$(gh api "repos/${GITHUB_REPOSITORY:?}/git/ref/tags/$tag" | jq -r 'select(.object.type == "tag") | .object.sha')
  if [[ ! "$tag_object" =~ ^[0-9a-f]{40}$ ]]; then
    echo 'coordinator deployment requires a signed annotated release tag' >&2
    exit 1
  fi
  tag_metadata=$(gh api "repos/$GITHUB_REPOSITORY/git/tags/$tag_object")
  if ! jq -e --arg tag "$tag" --arg commit "$release_commit" '.tag == $tag and .verification.verified == true and .object.type == "commit" and .object.sha == $commit' <<<"$tag_metadata" >/dev/null; then
    echo 'coordinator deployment requires a verified tag for the reviewed release commit' >&2
    exit 1
  fi
fi
latest=$(gh release list --repo "${GITHUB_REPOSITORY:?}" --exclude-drafts --exclude-pre-releases --limit 1000 --json tagName \
  --jq 'map(.tagName | select(test("^v[0-9]+\\.[0-9]+\\.[0-9]+$")) | ltrimstr("v") | split(".") | map(tonumber)) | max // empty | map(tostring) | join(".")')
if [[ ! "$latest" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
  echo 'cannot determine the highest published stable release' >&2
  exit 1
fi
IFS=. read -r major minor patch <<<"$latest"
version=${GITHUB_REF#refs/tags/v}
if [[ $# -eq 1 && "$version" == "$latest" ]]; then
  echo "Verified coordinator retry for published $GITHUB_REF at reviewed main $main_commit"
  exit 0
fi
if [[ "$version" != "$major.$minor.$((patch + 1))" && \
      "$version" != "$major.$((minor + 1)).0" && \
      "$version" != "$((major + 1)).0.0" ]]; then
  echo "release must follow published v$latest with the next patch, minor or major version" >&2
  exit 1
fi
echo "Verified release source: $GITHUB_REF at reviewed main $main_commit"
