//go:build windows

package codexdesktop

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/jacobcxdev/cq/internal/installstate"
	"golang.org/x/sys/windows"
)

// WindowsDesktopHandoff records the exact process CQ is asking to exit.
type WindowsDesktopHandoff struct {
	PID         uint32
	Started     windows.Filetime
	RequestedAt time.Time
}

// Allow the next half-hour Refresh to resume the handoff. A later ordinary quit
// has no authority to reopen Desktop.
const desktopHandoffExpiry = 40 * time.Minute

// ReconcileWindowsDesktopUpgrade adopts the installed CQ executable in an
// already-open, idle Desktop owned by this Dots installation.
func (c Controller) ReconcileWindowsDesktopUpgrade(ctx context.Context, installedDigest string, pending *WindowsDesktopHandoff, releaseInstaller func(), save func(*WindowsDesktopHandoff) error) (bool, error) {
	settings, err := c.settings()
	if err != nil {
		return false, err
	}
	if settings.IntegrationMode != "native" {
		return true, nil
	}
	if pending != nil && !pending.validAt(time.Now()) {
		if err := save(nil); err != nil {
			return false, err
		}
		pending = nil
	}
	if pending != nil {
		exited, err := pending.exited()
		if err != nil {
			return false, err
		}
		if exited {
			releaseInstaller()
			err := c.startDesktopAfterWindowsUpgrade(ctx, settings, installedDigest)
			return err == nil, err
		}
	}
	currentPath := helperExecutable(settings)
	path := currentPath
	legacyPath := legacyHelperExecutable(settings)
	if _, err := os.Lstat(legacyPath); err == nil {
		// The new file can already be staged while the old broker is still
		// serving the live app. Read the broker's image before comparing bytes.
		if running, err := windowsRunningBrokerPath(ctx, settings); err == nil && dotsSamePath(running, legacyPath) {
			path = legacyPath
		}
	}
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
	stale, err := c.DesktopCatalogueStale()
	if err != nil {
		return false, err
	}
	return adoptDesktopRuntimeAfterUpgrade(ctx, current && dotsSamePath(path, currentPath) && !stale, func(ctx context.Context) (bool, error) {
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
			if err != nil {
				return false
			}
			stale, err := c.DesktopCatalogueStale()
			return err == nil && (stale || !current || !dotsSamePath(path, currentPath))
		})
	}, func(ctx context.Context) error {
		releaseInstaller()
		return c.startDesktopAfterWindowsUpgrade(ctx, settings, installedDigest)
	})
}

func (p WindowsDesktopHandoff) validAt(now time.Time) bool {
	age := now.Sub(p.RequestedAt)
	return !p.RequestedAt.IsZero() && age >= 0 && age < desktopHandoffExpiry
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
	// The old account watcher can start a sync while the installer finishes.
	// Once Desktop has quit, wait for that operation and recheck the app under
	// the same lock. A non-blocking start would leave the window closed.
	lock, err := OperationLock(ctx, c.Root, nativeStartupTimeout)
	if err != nil {
		return err
	}
	defer lock.Close()
	status, err := c.Status(ctx)
	if err == nil && status["native_catalog_ready"] == true && status["workers_ready"] == true {
		return verifyUpdatedDesktopRuntime(ctx, settings, installedDigest)
	}
	if err := prepareDesktopComputerUseGuidance(settings); err != nil && c.Stderr != nil {
		fmt.Fprintln(c.Stderr, "cq: could not update Windows Computer Use guidance:", err)
	}
	if _, probeErr := nativeProcessPID(ctx, settings, 0); probeErr == nil {
		status, err = c.repair(ctx)
	} else {
		status, err = c.Start(ctx, false)
	}
	if err != nil {
		return err
	}
	if status["native_catalog_ready"] != true || status["workers_ready"] != true {
		return errors.New("updated CQ Desktop is not ready")
	}
	return verifyUpdatedDesktopRuntime(ctx, settings, installedDigest)
}

func windowsRunningBrokerPath(ctx context.Context, settings *Settings) (string, error) {
	identity, err := NativeIdentity(ctx, settings)
	if err != nil {
		return "", err
	}
	uid, args, err := dotsProcessArguments(ctx, identity["broker_pid"])
	if err != nil || !nativeBrokerMatches(settings, uid, args, "") {
		return "", errors.New("CQ Desktop broker identity changed")
	}
	return args[0], nil
}

func verifyUpdatedDesktopRuntime(ctx context.Context, settings *Settings, installedDigest string) error {
	path, err := windowsRunningBrokerPath(ctx, settings)
	if err != nil {
		return err
	}
	if !dotsSamePath(path, helperExecutable(settings)) {
		return errors.New("CQ Desktop is still using the previous runtime")
	}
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

func closeIdleWindowsDesktopForCQUpgrade(ctx context.Context, settings *Settings, save func(*WindowsDesktopHandoff) error, stillStale func() bool) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, nativeTimeout)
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
	var pending *WindowsDesktopHandoff
	closed, err := closeDesktopForUpdate(desktopRestartProcess{PID: uint32(pid), Start: started}, func() bool {
		currentPID, err := nativeProcessPID(ctx, settings, 0)
		if err != nil || currentPID != pid || !stillStale() {
			return false
		}
		if !desktopIdle(ctx, settings) {
			saveErr = ErrDesktopUpgradePending
			return false
		}
		pending = &WindowsDesktopHandoff{PID: uint32(pid), Started: started, RequestedAt: time.Now()}
		if saveErr = save(pending); saveErr != nil {
			return false
		}
		if !desktopIdle(ctx, settings) {
			saveErr = save(nil)
			if saveErr == nil {
				saveErr = ErrDesktopUpgradePending
			}
			pending = nil
			return false
		}
		return true
	})
	if pending != nil && saveErr == nil && (errors.Is(err, windows.ERROR_CANCELLED) ||
		errors.Is(err, windows.ERROR_ACCESS_DENIED) || errors.Is(err, windows.ERROR_FAIL_NOACTION_REBOOT)) {
		saveErr = save(nil)
	}
	return closed, errors.Join(err, saveErr)
}
