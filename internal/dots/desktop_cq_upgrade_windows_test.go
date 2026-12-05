//go:build windows

package dots

import (
	"testing"

	"golang.org/x/sys/windows"
)

func TestWindowsDesktopHandoffUsesExactProcessCreationTime(t *testing.T) {
	var start, exit, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(windows.CurrentProcess(), &start, &exit, &kernel, &user); err != nil {
		t.Fatal(err)
	}
	pending := WindowsDesktopHandoff{PID: windows.GetCurrentProcessId(), Started: start}
	if exited, err := pending.exited(); err != nil || exited {
		t.Fatalf("live original process: exited=%t err=%v", exited, err)
	}
	pending.Started.LowDateTime++
	if exited, err := pending.exited(); err != nil || !exited {
		t.Fatalf("reused process ID: exited=%t err=%v", exited, err)
	}
	pending.Started = windows.Filetime{}
	if exited, err := pending.exited(); err == nil || exited {
		t.Fatalf("missing process identity: exited=%t err=%v", exited, err)
	}
}
