package gemini

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestUsageOutputLimit(t *testing.T) {
	var output usageOutput
	if n, err := output.Write(make([]byte, maxUsageBytes)); n != maxUsageBytes || err != nil {
		t.Fatalf("exact limit: %d, %v", n, err)
	}
	if n, err := output.Write([]byte("x")); n != 0 || err == nil || output.data.Len() != maxUsageBytes {
		t.Fatal("output exceeded limit")
	}
}

func TestUsageCommand(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture is a shell script")
	}
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	t.Setenv("GEMINI_API_KEY", "test")
	t.Setenv("CQ_TEST_PRIVATE", "test")
	path := filepath.Join(dir, "agy")
	script := `#!/bin/sh
[ -z "$GEMINI_API_KEY" ] && [ -z "$CQ_TEST_PRIVATE" ] || exit 3
[ "$#" = 2 ] && [ "$1" = usage ] && [ "$2" = --json ] || exit 2
echo 'diagnostic' >&2
echo '` + string(quotaFixture(validGeminiBuckets)) + `'
`
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	result, err := New().Fetch(t.Context(), time.Time{})
	if err != nil || len(result) != 1 || !result[0].IsUsable() {
		t.Fatalf("quota = %#v, err = %v", result, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if body, err := runUsage(ctx); len(body) > 0 || !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled: %d bytes, %v", len(body), err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\necho '{}'; exit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if body, err := runUsage(t.Context()); len(body) > 0 || err == nil {
		t.Fatalf("failed: %d bytes, %v", len(body), err)
	}
}

func TestExecutableRefusesRelativePATH(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("PATH", ".")
	// Even if the parent process opted out of Go’s default PATH check.
	t.Setenv("GODEBUG", "execerrdot=0")
	filename := "agy"
	if runtime.GOOS == "windows" {
		filename = "agy.exe"
	}
	if err := os.WriteFile(filename, nil, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := Executable(); !errors.Is(err, exec.ErrDot) {
		t.Fatalf("expected untrusted executable in working directory to fail, got %v", err)
	}
}

func TestExecutableDefaultInstallDirectory(t *testing.T) {
	home := t.TempDir()
	t.Setenv("PATH", t.TempDir())
	t.Setenv("HOME", home)
	t.Setenv("LOCALAPPDATA", home)
	path := filepath.Join(home, ".local", "bin", "agy")
	if runtime.GOOS == "windows" {
		path = filepath.Join(home, "agy", "bin", "agy.exe")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0o700); err != nil {
		t.Fatal(err)
	}
	if got, err := Executable(); got != path || err != nil {
		t.Fatalf("resolved %q, err = %v", got, err)
	}
}
