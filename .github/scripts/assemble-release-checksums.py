"""Verify release build inputs and write the sole public checksum manifest."""

import hashlib
import re
import sys
from pathlib import Path


def checksums(path, expected_names):
    entries = {}
    for line in path.read_text().splitlines():
        match = re.fullmatch(r"([a-f0-9]{64})  ([a-zA-Z0-9_.-]+)", line)
        if not match or match[2] in entries:
            raise SystemExit(f"invalid or duplicate checksum in {path}")
        entries[match[2]] = match[1]
    if entries.keys() != expected_names:
        raise SystemExit(f"unexpected checksum inventory in {path}")
    return entries


def digest(path):
    sha = hashlib.sha256()
    with path.open("rb") as asset:
        for chunk in iter(lambda: asset.read(1024 * 1024), b""):
            sha.update(chunk)
    return sha.hexdigest()


def main(version, cli, macos, windows, output):
    if not re.fullmatch(r"[0-9]+\.[0-9]+\.[0-9]+", version):
        raise SystemExit("expected a stable release version")
    architectures = ("amd64", "arm64")
    cli_names = {
        f"cq_{version}_{system}_{arch}.{extension}"
        for arch in architectures
        for system, extension in (("darwin", "tar.gz"), ("linux", "tar.gz"), ("windows", "zip"))
    } | {"ZCode-LICENSE.txt"}
    macos_names = {
        f"cq_{version}_darwin_{arch}_bundle.tar.gz" for arch in architectures
    } | {f"CQNetwork_{version}_universal.zip", "macos-bundles.json"}
    windows_names = {f"cq_{version}_windows_{arch}.msi" for arch in architectures}
    if tuple(map(int, version.split("."))) > (0, 53, 5):
        windows_names.update(f"cq_0.53.5_windows_{arch}_quiet-upgrade.msp" for arch in architectures)

    base = checksums(cli / "checksums.txt", cli_names)
    combined = checksums(macos / "checksums.txt", cli_names | macos_names)
    if any(combined[name] != sha for name, sha in base.items()):
        raise SystemExit("macOS packaging changed an archive from the CLI build")

    files = {name: cli / name for name in cli_names}
    files.update({name: macos / name for name in macos_names})
    files.update({name: windows / name for name in windows_names})
    seen = {name: digest(path) for name, path in sorted(files.items())}
    for name, sha in combined.items():
        if seen[name] != sha:
            raise SystemExit(f"packaged release digest differs for {name}")

    with output.open("w", encoding="ascii", newline="\n") as manifest:
        for name, sha in seen.items():
            manifest.write(f"{sha}  {name}\n")


if __name__ == "__main__":
    main(sys.argv[1], *map(Path, sys.argv[2:]))
