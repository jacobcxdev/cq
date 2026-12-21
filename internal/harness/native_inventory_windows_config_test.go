//go:build windows

package harness

import (
	"os"
	"testing"

	"golang.org/x/sys/windows"
)

func TestNativeInventoryWindowsAppServerUsesNoConsole(t *testing.T) {
	executable := os.Getenv("CQ_TEST_NATIVE_INVENTORY_CLI")
	if executable == "" {
		t.Skip("set CQ_TEST_NATIVE_INVENTORY_CLI to an installed Codex CLI")
	}
	home := privateNativeTestHome(t)
	writePrivateNativeConfig(t, home, "")
	t.Setenv("CODEX_HOME", home)
	command := nativeAppServerCommand(t.Context(), executable, home)
	if command.SysProcAttr == nil || command.SysProcAttr.CreationFlags&(windows.DETACHED_PROCESS|windows.CREATE_NO_WINDOW) == 0 {
		t.Fatal("the pipe-only app-server can open a console")
	}
}
