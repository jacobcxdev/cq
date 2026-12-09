#!/usr/bin/env bash
set -euo pipefail

scripts="$(cd "$(dirname "$0")" && pwd)"
script="$scripts/assemble-release-checksums.py"
root=$(mktemp -d "${TMPDIR:-/tmp}/cq-release-checksums.XXXXXX")
trap 'rm -rf "$root"' EXIT
cd "$root"
mkdir cli macos windows

make_asset() {
  printf 'fixture %s\n' "$2" > "$1/$2"
  (cd "$1" && shasum -a 256 "$2") >> "$1/checksums.txt"
}

version=0.55.10
for arch in amd64 arm64; do
  make_asset cli "cq_${version}_darwin_${arch}.tar.gz"
  make_asset cli "cq_${version}_linux_${arch}.tar.gz"
  make_asset cli "cq_${version}_windows_${arch}.zip"
done
make_asset cli ZCode-LICENSE.txt
cp cli/checksums.txt macos/checksums.txt
for arch in amd64 arm64; do
  make_asset macos "cq_${version}_darwin_${arch}_bundle.tar.gz"
  printf 'validated MSI %s\n' "$arch" >"windows/cq_${version}_windows_${arch}.msi"
  printf 'verified patch %s\n' "$arch" >"windows/cq_0.53.5_windows_${arch}_quiet-upgrade.msp"
  printf 'legacy installer %s\n' "$arch" >"windows/cq_0.53.5_windows_${arch}.msi"
done
make_asset macos "CQNetwork_${version}_universal.zip"
make_asset macos macos-bundles.json

assemble() { python3 "$script" "$version" cli macos windows checksums.txt; }
assemble
test "$(wc -l < checksums.txt)" -eq 15
for directory in cli macos windows; do
  (cd "$directory" && shasum -a 256 --ignore-missing -c ../checksums.txt)
done
grep -q 'cq_0.53.5_windows_amd64_quiet-upgrade.msp$' checksums.txt
if grep -q 'cq_0.53.5_windows_amd64.msi$' checksums.txt; then
  echo 'predecessor MSI must stay a test fixture' >&2
  exit 1
fi

reject() {
  if assemble >failure.log 2>&1; then
    echo "accepted $1" >&2
    exit 1
  fi
  grep -q "$2" failure.log
}

cp macos/checksums.txt macos/baseline
awk 'NR == 1 {$1 = sprintf("%064d", 0)} {print}' macos/baseline > macos/checksums.txt
# Restore the two-space separator on the modified line.
sed '1s/ /  /' macos/checksums.txt > macos/changed
mv macos/changed macos/checksums.txt
reject 'a conflicting CLI digest from macOS packaging' 'macOS packaging changed an archive'
cp macos/baseline macos/checksums.txt
head -n 1 macos/baseline >> macos/checksums.txt
reject 'a duplicate checksum' 'invalid or duplicate checksum'
cp macos/baseline macos/checksums.txt
printf 'tampered companion\n' >"macos/CQNetwork_${version}_universal.zip"
reject 'a modified companion' 'packaged release digest differs'
printf 'fixture %s\n' "CQNetwork_${version}_universal.zip" >"macos/CQNetwork_${version}_universal.zip"
rm "windows/cq_${version}_windows_arm64.msi"
reject 'a missing tested ARM64 installer' "cq_${version}_windows_arm64.msi"

printf 'validated MSI %s\n' arm64 >"windows/cq_${version}_windows_arm64.msi"

# Run the staging step with an in-memory GitHub API fixture. Exercise both
# first publication and a retry after the parent is already public.
awk '
  /- name: Stage exact tested assets and one checksum manifest/ {found=1}
  found && /^        run: \|$/ {script=1; next}
  script && /^      - name:/ {exit}
  script {print substr($0, 11)}
' "$scripts/../workflows/release.yml" > stage.sh
test -s stage.sh
mkdir -p bin runner .github/scripts
ln -s "$script" .github/scripts/assemble-release-checksums.py
ln -s "$PWD/cli" runner/release-cli
ln -s "$PWD/windows" runner/release-windows
ln -s "$PWD/macos" dist
printf '## Changelog\n\n- Fixture change\n' > cli/CHANGELOG.md
export GITHUB_REF_NAME="v$version" GITHUB_SHA=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
export RUNNER_TEMP="$PWD/runner" RELEASE_FIXTURE_STATE="$PWD/release.json"
native_zip="CQNetwork_${version}_universal.zip"
native_hash=$(awk -v name="$native_zip" '$2 == name {print $1}' macos/checksums.txt)
jq -n --arg t "$GITHUB_REF_NAME" --arg sha "$GITHUB_SHA" --arg n "$native_zip" --arg d "sha256:$native_hash" \
  '{tagName:$t,name:$t,targetCommitish:$sha,isDraft:true,isPrerelease:false,assets:[{name:$n,digest:$d}]}' > "$RELEASE_FIXTURE_STATE"

cat >bin/gh <<'PYTHON'
#!/usr/bin/env python3
import hashlib
import json
import os
import sys
from pathlib import Path

path = Path(os.environ["RELEASE_FIXTURE_STATE"])
state = json.loads(path.read_text())
kind, verb, tag, *args = sys.argv[1:]
assert (kind, tag) == ("release", state["tagName"])
if verb == "view":
    print(json.dumps(state))
    sys.exit(0)
assert state["isDraft"], "attempted to change a published release"
if verb == "upload":
    assert args.pop() == "--clobber"
    for value in args:
        asset = Path(value)
        assert not asset.name.startswith("CQNetwork_"), "attempted to replace native ZIP"
        state["assets"] = [entry for entry in state["assets"] if entry["name"] != asset.name]
        state["assets"].append({"name": asset.name, "digest": "sha256:" + hashlib.sha256(asset.read_bytes()).hexdigest()})
elif verb == "edit":
    assert len(args) == 2 and args[0] == "--notes-file"
    state["body"] = Path(args[1]).read_text()
else:
    raise AssertionError(verb)
path.write_text(json.dumps(state))
PYTHON
chmod +x bin/gh
export PATH="$PWD/bin:$PATH"
bash stage.sh
jq -e '.assets | length == 16' "$RELEASE_FIXTURE_STATE" >/dev/null
jq '.isDraft = false' "$RELEASE_FIXTURE_STATE" > public.json
mv public.json "$RELEASE_FIXTURE_STATE"
bash stage.sh
jq '.assets[0].digest = "wrong"' "$RELEASE_FIXTURE_STATE" > bad.json
mv bad.json "$RELEASE_FIXTURE_STATE"
if bash stage.sh; then
  echo 'accepted a published release with a different native asset' >&2
  exit 1
fi

echo 'Release staging verified both architectures, rejected mismatches and left published assets untouched.'

