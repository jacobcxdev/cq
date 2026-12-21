//go:build windows

package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/jacobcxdev/cq/internal/codexdesktop"
)

func TestWindowsDotsCloudEntryRecognisesOnlyStagedHelper(t *testing.T) {
	root := filepath.Join(t.TempDir(), "dots")
	helper := codexdesktop.WindowsCloudWrapperPath(root)
	if windowsDotsCloudRoot(strings.ToUpper(helper), root, []string{"--version"}) != root ||
		windowsDotsCloudRoot(helper, root, []string{"app-server"}) != root {
		t.Fatal("staged executable did not select the Dots cloud entry")
	}
	if windowsDotsCloudRoot(filepath.Join(root, "cq.exe"), root, []string{"--version"}) != "" ||
		windowsDotsCloudRoot(helper, filepath.Dir(root), []string{"app-server"}) != "" ||
		windowsDotsCloudRoot(helper, root, []string{"__dots", "native-broker", root}) != "" ||
		windowsDotsCloudRoot(helper, "relative", []string{"app-server"}) != "" {
		t.Fatal("non-wrapper or private helper invocation selected the Dots cloud entry")
	}
}

func TestWindowsDotsCloudEntryRecognisesBrowserWorkerWithoutMarker(t *testing.T) {
	root := filepath.Join(t.TempDir(), "dots")
	helper := codexdesktop.WindowsCloudWrapperPath(root)
	args := []string{"-c", "features.code_mode_host=true", "--version"}
	if got := windowsDotsCloudRoot(helper, "", args); got != root {
		t.Fatalf("resolved root without the launcher marker = %q, want %q", got, root)
	}
	if windowsDotsCloudRoot(filepath.Join(root, "cq.exe"), "", args) != "" ||
		windowsDotsCloudRoot(filepath.Join(root, filepath.Base(helper)), "", args) != "" ||
		windowsDotsCloudRoot(filepath.Base(helper), "", args) != "" ||
		windowsDotsCloudRoot(helper, "", []string{"__dots", "native-broker", root}) != "" {
		t.Fatal("non-wrapper or private helper invocation without a marker selected the Dots cloud entry")
	}
}
