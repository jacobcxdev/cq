//go:build windows

package codexdesktop

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/testutil"
	"golang.org/x/sys/windows"
)

func TestWindowsDesktopUpgradeWaitsForAccountSync(t *testing.T) {
	root := testutil.PrivateRoot(t)
	testutil.SetPrivateDir(t, root)
	c := Controller{Root: root}
	settings := &Settings{RuntimeRoot: filepath.Join(root, "runtime"), SystemAuth: filepath.Join(root, "auth.json")}
	sync, err := OperationLock(t.Context(), root, 0)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	err = c.startDesktopAfterWindowsUpgrade(ctx, settings, "")
	if closeErr := sync.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("relaunch abandoned while sync owned the lock: %v", err)
	}
	// Release the lock during a retry. With no real installation, reaching
	// the missing settings file proves startup resumed without launching.
	next, err := OperationLock(t.Context(), root, 0)
	if err != nil {
		t.Fatal(err)
	}
	released := make(chan error, 1)
	time.AfterFunc(50*time.Millisecond, func() { released <- next.Close() })
	retry, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	err = c.startDesktopAfterWindowsUpgrade(retry, settings, "")
	if closeErr := <-released; closeErr != nil {
		t.Fatal(closeErr)
	}
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("relaunch did not reach settings after sync: %v", err)
	}
}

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
