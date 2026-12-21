//go:build windows

package codexdesktop

import (
	"context"
	"errors"
	"runtime"
	"syscall"

	"golang.org/x/sys/windows"
)

func openDesktopApp(ctx context.Context, app string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	registered, executable, err := ResolveRegisteredWindowsApp()
	if err != nil {
		return err
	}
	if !dotsSamePath(registered.AppPath, app) {
		return errors.New("Windows Dots application differs from the registered package")
	}
	path, err := windows.UTF16PtrFromString(executable)
	if err != nil {
		return err
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	err = windows.CoInitializeEx(0, windows.COINIT_APARTMENTTHREADED|windows.COINIT_DISABLE_OLE1DDE)
	if err != nil && !errors.Is(err, syscall.Errno(1)) {
		return err
	}
	defer windows.CoUninitialize()
	if err := ctx.Err(); err != nil {
		return err
	}
	return windows.ShellExecute(0, nil, path, nil, nil, windows.SW_SHOWNORMAL)
}

func notifyPackageBusy() { showDesktopWarning(ErrDesktopPackageBusy.Error()) }

func notifyDesktopFallback() { showDesktopWarning(desktopFallbackMessage) }

func showDesktopWarning(message string) {
	withDesktopWarning(`Local\CQ.ChatGPT.DesktopStartupWarning`, func() {
		text, _ := windows.UTF16PtrFromString(message)
		title, _ := windows.UTF16PtrFromString("ChatGPT via CQ")
		_, _ = windows.MessageBox(0, text, title, windows.MB_OK|windows.MB_ICONWARNING|windows.MB_SETFOREGROUND)
	})
}

// The launcher and detached watchdog can fail together. Keep one dialog per
// interactive session until dismissal or process exit. Never wait in a queue.
func withDesktopWarning(name string, show func()) {
	key, err := windows.UTF16PtrFromString(name)
	if err == nil {
		handle, err := windows.CreateMutex(nil, false, key)
		if handle != 0 {
			defer windows.CloseHandle(handle)
		}
		if errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
			return
		}
	}
	show()
}
