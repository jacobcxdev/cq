//go:build windows

package dots

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"errors"
	"os"
	"time"

	"golang.org/x/sys/windows"
)

//go:embed desktop_cq_upgrade.js
var desktopCQUpgradeScript string

// ReconcileWindowsDesktopUpgrade adopts the installed CQ executable in an
// already-open, idle Desktop owned by this Dots installation.
func (c Controller) ReconcileWindowsDesktopUpgrade(ctx context.Context, installedDigest string) (bool, error) {
	settings, err := c.settings()
	if err != nil {
		return false, err
	}
	if settings.IntegrationMode != "native" {
		return true, nil
	}
	path := helperExecutable(settings)
	fsys, err := dotsFileSystem(path)
	if err != nil {
		return false, err
	}
	staged, err := fsys.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if err := windowsValidatePrivateFile(path); err != nil {
		return false, err
	}
	if staged.Size() < 1 || staged.Size() > 512<<20 {
		return false, errors.New("invalid staged Dots executable size")
	}
	digest, err := hex.DecodeString(installedDigest)
	if err != nil || len(digest) != sha256.Size {
		return false, errors.New("invalid installed CQ executable digest")
	}
	directory, err := fsys.OpenSecureDirectory(settings.RuntimeRoot)
	if err != nil {
		return false, err
	}
	defer directory.Close()
	current, err := stagedExecutableMatches(fsys, directory, path, staged, digest)
	if err != nil {
		return false, err
	}
	return adoptDesktopRuntimeAfterUpgrade(ctx, current, func(ctx context.Context) (bool, error) {
		lock, err := OperationLock(ctx, c.Root, time.Second)
		if err != nil {
			return false, err
		}
		defer lock.Close()
		pin, err := c.registeredAppPin()
		if err != nil || !dotsSamePath(pin.AppPath, settings.AppPath) {
			// Store updates have their own handoff.
			return false, nil
		}
		return closeIdleWindowsDesktopForCQUpgrade(ctx, settings, func() bool {
			current, err := stagedExecutableMatches(fsys, directory, path, staged, digest)
			return err == nil && !current
		})
	}, func(ctx context.Context) error {
		return RunDesktopLaunch(ctx, settings, c)
	})
}

func closeIdleWindowsDesktopForCQUpgrade(ctx context.Context, settings *Settings, stillStale func() bool) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	pid, err := nativeProcessPID(ctx, settings, 0)
	if err != nil {
		// A closed or ordinary ChatGPT session has no CQ broker.
		return false, nil
	}
	process, err := windowsOwnedProcess(pid, windows.SYNCHRONIZE)
	if err != nil {
		return false, nil
	}
	defer windows.CloseHandle(process)
	var started, exited, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(process, &started, &exited, &kernel, &user); err != nil {
		return false, err
	}

	return closeDesktopForUpdate(desktopRestartProcess{PID: uint32(pid), Start: started}, func() bool {
		currentPID, err := nativeProcessPID(ctx, settings, 0)
		if err != nil || currentPID != pid || !stillStale() {
			return false
		}
		values, err := NewNativeEvaluator(settings).EvaluateAll(ctx, desktopCQUpgradeScript)
		return err == nil && len(values) == 1 && values[0] == true && ctx.Err() == nil
	})
}
