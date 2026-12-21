package main

import (
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestHomebrewInstallProtocolQualification(t *testing.T) {
	root := t.TempDir()
	scripts := filepath.Join(root, ".github", "scripts")
	if err := os.MkdirAll(scripts, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"test-homebrew-install-protocol.sh", "validate-homebrew-install.sh"} {
		source, err := readReleaseSource(filepath.Join("../../.github/scripts", name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(scripts, name), source, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	command := exec.Command("bash", ".github/scripts/test-homebrew-install-protocol.sh")
	command.Dir = root
	if runtime.GOOS == "windows" {
		// Git Bash ships coreutils instead of the macOS shasum frontend.
		const shasum = `#!/usr/bin/env bash
[[ $# == 3 && $1 == -a && $2 == 256 ]] || exit 64
exec sha256sum -- "$3"
`
		if err := os.WriteFile(filepath.Join(root, "shasum"), []byte(shasum), 0o700); err != nil {
			t.Fatal(err)
		}
		command.Env = append(os.Environ(), "PATH="+root+string(os.PathListSeparator)+os.Getenv("PATH"))
	}
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("Homebrew protocol qualification fixtures failed: %v\n%s", err, output)
	}
}

func TestHomebrewInstallTrailingSlashTemporaryRootAcceptsDowngradeCandidate(t *testing.T) {
	source, err := readReleaseSource("../../.github/scripts/validate-homebrew-install.sh")
	if err != nil {
		t.Fatal(err)
	}
	var setup []string
	for line := range strings.SplitSeq(string(source), "\n") {
		if strings.HasPrefix(line, "temporary_root=") {
			setup = append(setup, line)
		}
	}
	if len(setup) == 0 {
		t.Fatal("Homebrew validator temporary-root setup is missing")
	}
	// Execute the validator's actual setup with macOS's trailing-slash TMPDIR,
	// then validate the resulting downgrade argument with the real CLI parser.
	command := exec.Command("bash", "-euo", "pipefail", "-c", strings.Join(setup, "\n")+"\nprintf '%s\\n' \"$temporary_root/previous/cq\"")
	command.Env = append(os.Environ(), "TMPDIR="+filepath.ToSlash(t.TempDir())+"/")
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("validator temporary-root setup failed: %v\n%s", err, output)
	}
	candidate := strings.TrimSuffix(string(output), "\n")
	if runtime.GOOS == "windows" {
		// Check the actual POSIX spelling before cygpath can normalise it.
		if !path.IsAbs(candidate) || path.Clean(candidate) != candidate {
			t.Fatalf("downgrade candidate is not a clean absolute shell path: %q", candidate)
		}
		native, err := exec.Command("bash", "-c", `cygpath -w "$1"`, "test", candidate).CombinedOutput()
		if err != nil {
			t.Fatalf("map shell candidate to Windows: %v\n%s", err, native)
		}
		candidate = strings.TrimSuffix(string(native), "\n")
	}
	parsed, err := parseServiceCommand([]string{"upgrade", "--owner=homebrew", "--candidate-executable=" + candidate, "--json"})
	if err != nil {
		t.Fatalf("validator produced a rejected downgrade candidate %q: %v", candidate, err)
	}
	if parsed.CandidateExecutable != candidate || !filepath.IsAbs(candidate) || candidate != filepath.Clean(candidate) {
		t.Fatalf("downgrade candidate is not a clean absolute path: %q", candidate)
	}
}
