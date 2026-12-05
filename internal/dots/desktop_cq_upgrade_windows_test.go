//go:build windows

package dots

import (
	"testing"
	"time"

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

func TestWindowsDesktopHandoffRecoveryExpires(t *testing.T) {
	now := time.Date(2026, 12, 5, 6, 0, 0, 0, time.UTC)
	for _, tt := range []struct {
		requested time.Time
		valid     bool
	}{
		{requested: now.Add(-30 * time.Minute), valid: true},
		{requested: now.Add(-40 * time.Minute)},
		{requested: now.Add(time.Second)},
		{},
	} {
		handoff := WindowsDesktopHandoff{RequestedAt: tt.requested}
		if got := handoff.validAt(now); got != tt.valid {
			t.Errorf("request at %s: valid=%t, want %t", tt.requested, got, tt.valid)
		}
	}
}
