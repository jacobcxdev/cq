package harness

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/testutil"
)

func TestNativeInventoryWindowsAppManagedConfig(t *testing.T) {
	executable := os.Getenv("CQ_TEST_NATIVE_INVENTORY_CLI")
	if executable == "" {
		t.Skip("set CQ_TEST_NATIVE_INVENTORY_CLI to an installed Codex CLI")
	}
	home := privateNativeTestHome(t)
	config := "[computer_use.windows]\nalways_allowed_app_ids = [\"com.example.fixture\"]\n"
	writePrivateNativeConfig(t, home, config)
	t.Setenv("CODEX_HOME", home)
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	var runErr error
	client := NativeInventory{Executable: executable, Run: func(ctx context.Context, executable, cwd string, output io.Writer) error {
		runErr = runNativeCurationInventory(ctx, executable, cwd, output)
		return runErr
	}}
	if _, err := client.Snapshot(context.Background(), cwd); err != nil {
		t.Fatalf("app-managed Windows setting blocked native inventory: %v (runner: %s)", err, nativeRunFailureCategory(runErr))
	}
	if after, err := os.ReadFile(filepath.Join(home, "config.toml")); err != nil || string(after) != config {
		t.Fatalf("native inventory changed Windows computer-use config: %v", err)
	}
}

func TestNativePluginInventoryWindowsAppManagedConfig(t *testing.T) {
	executable := os.Getenv("CQ_TEST_NATIVE_INVENTORY_CLI")
	if executable == "" {
		t.Skip("set CQ_TEST_NATIVE_INVENTORY_CLI to an installed Codex CLI")
	}
	home := privateNativeTestHome(t)
	writePrivateNativeConfig(t, home, "[computer_use.windows]\nalways_allowed_app_ids = []\n")
	t.Setenv("CODEX_HOME", home)
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	var runErr error
	client := PluginCLI{Executable: executable, Run: func(ctx context.Context, executable, cwd string, output io.Writer) error {
		runErr = runNativePluginInventory(ctx, executable, cwd, output)
		return runErr
	}}
	if _, err := client.Installed(context.Background(), cwd); err != nil {
		t.Fatalf("app-managed Windows setting blocked native plugin inventory: %v (runner: %s)", err, nativeRunFailureCategory(runErr))
	}
}

func TestNativeInventoryKeepsRecognisedSettingsWithUnknownFields(t *testing.T) {
	executable := os.Getenv("CQ_TEST_NATIVE_INVENTORY_CLI")
	if executable == "" {
		t.Skip("set CQ_TEST_NATIVE_INVENTORY_CLI to an installed Codex CLI")
	}
	home := privateNativeTestHome(t)
	config := "model = \"cq-inventory-marker\"\nunknown_fixture = true\n[computer_use.windows]\nalways_allowed_app_ids = []\n[unrecognized_test_field]\nvalue = 1\n"
	writePrivateNativeConfig(t, home, config)
	t.Setenv("CODEX_HOME", home)
	var output nativeCurationOutput
	if err := runNativeCurationInventory(t.Context(), executable, home, &output); err != nil {
		t.Fatal(err)
	}
	var envelope struct {
		Config struct{ Config struct{ Model string } }
	}
	if json.Unmarshal(output.Bytes(), &envelope) != nil || envelope.Config.Config.Model != "cq-inventory-marker" {
		t.Fatal("recognised setting missing from the effective configuration")
	}
	if after, err := os.ReadFile(filepath.Join(home, "config.toml")); err != nil || string(after) != config {
		t.Fatal("inventory changed the user's configuration")
	}
}

func TestNativeInventoryWindowsRejectsMalformedConfig(t *testing.T) {
	executable := os.Getenv("CQ_TEST_NATIVE_INVENTORY_CLI")
	if executable == "" {
		t.Skip("set CQ_TEST_NATIVE_INVENTORY_CLI to an installed Codex CLI")
	}
	home := privateNativeTestHome(t)
	writePrivateNativeConfig(t, home, "[computer_use.windows\n")
	t.Setenv("CODEX_HOME", home)
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := (NativeInventory{Executable: executable}).Snapshot(context.Background(), cwd); err == nil {
		t.Fatal("malformed configuration was accepted")
	}
	if _, err := (PluginCLI{Executable: executable}).Installed(t.Context(), cwd); err == nil {
		t.Fatal("plugin inventory accepted malformed configuration")
	}
}

func privateNativeTestHome(t *testing.T) string {
	t.Helper()
	t.Setenv("LOG_FORMAT", "")
	t.Setenv("RUST_LOG", "")
	// A fresh app-server can start a marketplace clone that outlives the fixture.
	t.Setenv("GIT_ALLOW_PROTOCOL", "file")
	home := testutil.PrivateRoot(t)
	if runtime.GOOS == "windows" {
		t.Cleanup(func() {
			if err := removeNativeTestHome(home); err != nil {
				t.Errorf("clean up installed client home: %v", err)
			}
		})
	}
	return home
}

// A native helper may outlive app-server and briefly retain a handle to
// CODEX_HOME beyond testing.TempDir's retry period. Only wait for that lock.
func removeNativeTestHome(home string) error {
	const sharingViolation = syscall.Errno(32) // Windows ERROR_SHARING_VIOLATION
	deadline := time.Now().Add(10 * time.Second)
	for {
		err := os.RemoveAll(home)
		if !errors.Is(err, sharingViolation) || !time.Now().Before(deadline) {
			return err
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func writePrivateNativeConfig(t *testing.T, home, config string) {
	t.Helper()
	path := filepath.Join(home, "config.toml")
	if err := os.WriteFile(path, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	testutil.SetMode(t, path, 0o600)
}

func nativeRunFailureCategory(err error) string {
	if err == nil {
		return "runner completed; response decoding failed"
	}
	for _, category := range []string{
		"native app-server fell back to default configuration",
		"native inventory request rejected",
		"invalid native inventory response",
		"invalid native inventory protocol JSON",
		"incomplete native inventory protocol",
	} {
		if strings.Contains(err.Error(), category) {
			return category
		}
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return fmt.Sprintf("native process exited with status %d", exit.ExitCode())
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "native process timed out"
	}
	return fmt.Sprintf("other runner error type %T", err)
}
