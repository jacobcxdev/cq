"""Choose PR checks from the tested merge diff. Full platform suites run on main."""
import os
from pathlib import Path
import re
import subprocess
import sys


def scope(paths):
    shared = any(p in ("go.mod", "go.sum", ".github/workflows/pr.yml", ".github/scripts/pr-checks.py")
                 or p.startswith(".github/actions/") for p in paths)
    release = shared or any(p.startswith((".github/scripts/", ".github/workflows/", ".goreleaser",
                                          "packaging/", "native/", "internal/tools/")) for p in paths)
    return {
        "build": release or "README.md" in paths or any(p.startswith(("cmd/", "internal/")) for p in paths),
        "release": release,
        "coordinator": any(p.startswith(("coordinator/", ".github/workflows/deploy-coordinator.")) for p in paths),
        "browser": shared or any(p.startswith("internal/provider/zai/zcode/") for p in paths),
    }


def focused_tests(paths):
    # Keep a command smoke test even when no changed file has a matching test.
    names = {"TestCommandDispatcherRosterCoversSource"}
    packages = {"./cmd/cq"}
    files = {
        Path(p).with_name(Path(p).stem.removesuffix("_test") + "_test.go")
        for p in paths if p.startswith(("cmd/", "internal/")) and p.endswith((".go", ".js"))
    }
    if "README.md" in paths or any(p.startswith("cmd/cq/") for p in paths):
        files.add(Path("cmd/cq/readme_test.go"))
    if scope(paths)["release"]:
        files.add(Path("cmd/cq/release_provenance_test.go"))
    # Use the active build's packages. A deleted or platform-only package
    # must not be passed to go test on this Linux runner.
    active = subprocess.check_output(["go", "list", "-f", "{{.Dir}}", "./..."], text=True).splitlines()
    for path in files:
        if not path.is_file() or str(path.parent.absolute()) not in active:
            continue
        packages.add("./" + path.parent.as_posix())
        names.update(re.findall(r"^func\s+(Test\w+)\s*\(", path.read_text(), re.MULTILINE))
    return ["go", "test", "-race", "-vet=all", "-count=1", "-run", "^(" + "|".join(sorted(names)) + ")$",
            *sorted(packages)]


if __name__ == "__main__":
    # HEAD is GitHub's merge commit. Count both sides of renames and avoid
    # passing any file names through workflow expressions or shell commands.
    diff = subprocess.check_output(["git", "diff", "--no-renames", "--name-only", "-z", "HEAD^1", "HEAD"])
    paths = set(os.fsdecode(diff).split("\0")) - {""}
    if sys.argv[1:] == ["scope"]:
        for name, required in scope(paths).items():
            print(f"{name}={str(required).lower()}")
    elif sys.argv[1:] == ["test"]:
        subprocess.run(focused_tests(paths), check=True)
    else:
        sys.exit("expected scope or test")
