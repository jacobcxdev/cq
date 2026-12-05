//go:build windows

package dots

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/jacobcxdev/cq/internal/installstate"
	"golang.org/x/sys/windows"
)

//go:embed desktop_cq_upgrade.js
var desktopCQUpgradeScript string

// WindowsDesktopHandoff records the exact process CQ is asking to exit.
type WindowsDesktopHandoff struct {
	PID     uint32
	Started windows.Filetime
}

// ReconcileWindowsDesktopUpgrade adopts the installed CQ executable in an
// already-open, idle Desktop owned by this Dots installation.
func (c Controller) ReconcileWindowsDesktopUpgrade(ctx context.Context, installedDigest string, pending *WindowsDesktopHandoff, save func(WindowsDesktopHandoff) error) (bool, error) {
	settings, err := c.settings()
	if err != nil {
		return false, err
	}
	if settings.IntegrationMode != "native" {
		return true, nil
	}
	if pending != nil {
		exited, err := pending.exited()
		if err != nil {
			return false, err
		}
		if exited {
			err := c.startDesktopAfterWindowsUpgrade(ctx, settings, installedDigest)
			return err == nil, err
		}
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
		return closeIdleWindowsDesktopForCQUpgrade(ctx, settings, save, func() bool {
			current, err := stagedExecutableMatches(fsys, directory, path, staged, digest)
			return err == nil && !current
		})
	}, func(ctx context.Context) error {
		return c.startDesktopAfterWindowsUpgrade(ctx, settings, installedDigest)
	})
}

func (p WindowsDesktopHandoff) exited() (bool, error) {
	if p.PID < 2 || p.Started == (windows.Filetime{}) {
		return false, errors.New("invalid Desktop handoff process identity")
	}
	process, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE, false, p.PID)
	if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	defer windows.CloseHandle(process)
	var started, exited, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(process, &started, &exited, &kernel, &user); err != nil {
		return false, err
	}
	if started != p.Started {
		return true, nil
	}
	status, err := windows.WaitForSingleObject(process, 0)
	return status == windows.WAIT_OBJECT_0, err
}

func (c Controller) startDesktopAfterWindowsUpgrade(ctx context.Context, settings *Settings, installedDigest string) error {
	status, err := c.Status(ctx)
	if err == nil && status["native_catalog_ready"] == true && status["workers_ready"] == true {
		return verifyUpdatedDesktopRuntime(settings, installedDigest)
	}
	if err := prepareDesktopComputerUseGuidance(settings); err != nil && c.Stderr != nil {
		fmt.Fprintln(c.Stderr, "cq: could not update Windows Computer Use guidance:", err)
	}
	operation := "start"
	if _, err := nativeProcessPID(ctx, settings, 0); err == nil {
		operation = "repair"
	}
	status, err = c.Execute(ctx, Request{Operation: operation})
	if err != nil {
		return err
	}
	if status["native_catalog_ready"] != true || status["workers_ready"] != true {
		return errors.New("updated CQ Desktop is not ready")
	}
	return verifyUpdatedDesktopRuntime(settings, installedDigest)
}

func verifyUpdatedDesktopRuntime(settings *Settings, installedDigest string) error {
	path := helperExecutable(settings)
	if err := windowsValidatePrivateFile(path); err != nil {
		return err
	}
	digest, err := installstate.DigestFile(path)
	if err != nil {
		return err
	}
	if digest != installedDigest {
		return errors.New("CQ Desktop is still using the previous runtime")
	}
	return nil
}

func closeIdleWindowsDesktopForCQUpgrade(ctx context.Context, settings *Settings, save func(WindowsDesktopHandoff) error, stillStale func() bool) (bool, error) {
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

	var saveErr error
	closed, err := closeDesktopForUpdate(desktopRestartProcess{PID: uint32(pid), Start: started}, func() bool {
		currentPID, err := nativeProcessPID(ctx, settings, 0)
		if err != nil || currentPID != pid || !stillStale() {
			return false
		}
		values, err := NewNativeEvaluator(settings).EvaluateAll(ctx, desktopCQUpgradeScript)
		if err != nil || len(values) != 1 || values[0] != true || ctx.Err() != nil {
			return false
		}
		saveErr = save(WindowsDesktopHandoff{PID: uint32(pid), Started: started})
		return saveErr == nil
	})
	return closed, errors.Join(err, saveErr)
}
