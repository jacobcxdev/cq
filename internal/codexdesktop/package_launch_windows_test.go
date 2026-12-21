package codexdesktop

import (
	"context"
	"errors"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestWindowsPackageLaunchRetry(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		first, errorAfter, want error
		attempts                int
	}{
		{"success", nil, nil, nil, 1},
		{"temporary conflict", windows.ERROR_SHARING_VIOLATION, nil, nil, 2},
		{"persistent conflict", windows.ERROR_SHARING_VIOLATION, windows.ERROR_SHARING_VIOLATION, ErrDesktopPackageBusy, 7},
		{"access denied", windows.ERROR_ACCESS_DENIED, nil, windows.ERROR_ACCESS_DENIED, 1},
		{"changed error", windows.ERROR_SHARING_VIOLATION, windows.ERROR_ACCESS_DENIED, windows.ERROR_ACCESS_DENIED, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			attempts := 0
			err := launchWindowsPackage(func() error {
				attempts++
				if attempts == 1 {
					return tc.first
				}
				return tc.errorAfter
			}, func(time.Duration) {})
			if !errors.Is(err, tc.want) || attempts != tc.attempts {
				t.Fatalf("got %v after %d attempts", err, attempts)
			}
		})
	}
}

func TestWindowsPackageUnlockAfterStoreRegistration(t *testing.T) {
	var elapsed time.Duration
	err := launchWindowsPackage(func() error {
		if elapsed < 30*time.Second {
			return windows.ERROR_SHARING_VIOLATION
		}
		return nil
	}, func(d time.Duration) { elapsed += d })
	if err != nil || elapsed > 35*time.Second {
		t.Fatalf("late unlock after %v: %v", elapsed, err)
	}
}

func TestWindowsPackageBusyCancelsStartup(t *testing.T) {
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	brokerExit(cancel, 1)
	if ctx.Err() != nil {
		t.Fatal("misclassified generic failure")
	}
	brokerExit(cancel, DesktopPackageBusyExitCode)
	if !errors.Is(context.Cause(ctx), ErrDesktopPackageBusy) {
		t.Fatalf("wrong cause %v", context.Cause(ctx))
	}
}
