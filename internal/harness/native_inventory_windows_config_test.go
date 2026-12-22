//go:build windows

package harness

import (
	"errors"
	"os"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestNativeInventoryWindowsHomeRelease(t *testing.T) {
	home := privateNativeTestHome(t)
	path, err := windows.UTF16PtrFromString(home)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := windows.CreateFile(path, windows.FILE_LIST_DIRECTORY, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(home); !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
		windows.CloseHandle(handle)
		t.Fatalf("open directory removal returned %v", err)
	}
	timer := time.AfterFunc(100*time.Millisecond, func() { windows.CloseHandle(handle) })
	defer func() {
		if timer.Stop() {
			windows.CloseHandle(handle)
		}
	}()
	if err := removeNativeTestHome(home); err != nil {
		t.Fatal(err)
	}
}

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
