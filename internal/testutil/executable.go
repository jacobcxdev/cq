package testutil

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// CopyTestExecutable gives a TestMain fixture its own native command name.
func CopyTestExecutable(t testing.TB, name string) string {
	t.Helper()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	path := filepath.Join(t.TempDir(), name)
	data, err := os.ReadFile(binary)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}
