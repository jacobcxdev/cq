package gemini

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/testutil"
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

func TestMain(m *testing.M) {
	if strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe") == "agy" {
		if os.Getenv("GEMINI_API_KEY") != "" || os.Getenv("CQ_TEST_PRIVATE") != "" {
			os.Exit(3)
		}
		if !slices.Equal(os.Args[1:], []string{"usage", "--json"}) {
			os.Exit(2)
		}
		if _, err := os.Stat(filepath.Join(filepath.Dir(os.Args[0]), "fail")); err == nil {
			_, _ = os.Stdout.WriteString("{}\n")
			os.Exit(1)
		}
		_, _ = os.Stderr.WriteString("diagnostic\n")
		_, _ = os.Stdout.Write(quotaFixture(validGeminiBuckets))
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestUsageCommand(t *testing.T) {
	dir := filepath.Dir(testutil.CopyTestExecutable(t, "agy"))
	t.Setenv("PATH", dir)
	t.Setenv("GEMINI_API_KEY", "test")
	t.Setenv("CQ_TEST_PRIVATE", "test")
	result, err := New().Fetch(t.Context(), time.Time{})
	if err != nil || len(result) != 1 || !result[0].IsUsable() {
		t.Fatalf("quota = %#v, err = %v", result, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if body, err := runUsage(ctx); len(body) > 0 || !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled: %d bytes, %v", len(body), err)
	}
	if err := os.WriteFile(filepath.Join(dir, "fail"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var exitErr *exec.ExitError
	if body, err := runUsage(t.Context()); len(body) > 0 || !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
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
