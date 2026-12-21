//go:build !windows

package codexdesktop

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func setAppcastFixtureOwner(*testing.T, string) {}

func fixtureInstallLauncher(t *testing.T, options *InstallOptions) func(string) {
	t.Helper()
	if err := os.WriteFile(options.Executable, []byte("#!/bin/sh\nprintf '%s\\000' \"$@\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	return func(root string) {
		t.Helper()
		launcher := filepath.Join(filepath.Dir(options.Root), "Applications", "ChatGPT via CQ.app", "Contents", "MacOS", "launch")
		output, err := exec.CommandContext(t.Context(), launcher).Output()
		if err != nil || !bytes.Equal(output, []byte(strings.Join([]string{"__dots", "desktop-launch", root}, "\x00")+"\x00")) {
			t.Fatalf("installed launcher argv %q, %v", output, err)
		}
	}
}

func fixturePermissions(t *testing.T, path string) string {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Mode().String()
}
func installationFixture(t *testing.T) (InstallOptions, Settings) {
	t.Helper()
	return bundleFixture(t)
}
func configureFixtureController(*Controller, string) {}
func fixtureRenderer(app string) string {
	return filepath.Join(app, "Contents", "Resources", "app.asar")
}
