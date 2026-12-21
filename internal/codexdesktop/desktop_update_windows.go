//go:build windows

package codexdesktop

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unsafe"

	"github.com/jacobcxdev/cq/internal/executil"
	"github.com/jacobcxdev/cq/internal/winpackage"
	"golang.org/x/sys/windows"
)

type desktopRestartProcess struct {
	PID   uint32
	Start windows.Filetime
}

type desktopRestartProcessInfo struct {
	Process     desktopRestartProcess
	AppName     [256]uint16
	ServiceName [64]uint16
	AppType     uint32
	Status      uint32
	Session     uint32
	Restartable int32
}

var (
	desktopRestartManager = windows.NewLazySystemDLL("rstrtmgr.dll")
	desktopRestartStart   = desktopRestartManager.NewProc("RmStartSession")
	desktopRestartEnd     = desktopRestartManager.NewProc("RmEndSession")
	desktopRestartAdd     = desktopRestartManager.NewProc("RmRegisterResources")
	desktopRestartList    = desktopRestartManager.NewProc("RmGetList")
	desktopRestartClose   = desktopRestartManager.NewProc("RmShutdown")
)

func resumeDesktopAfterUpdate(ctx context.Context, settings *Settings, exitedAt time.Time) error {
	launcher := os.Getenv("CQ_DOTS_CQ_PATH")
	if settings.IntegrationMode != "native" || !winpackage.OfficialCodexPackage(filepath.Base(settings.AppPath)) ||
		!cleanAbsolute(launcher) || !strings.EqualFold(filepath.Base(launcher), "cq.exe") {
		return nil
	}
	ctx, cancel := context.WithDeadline(ctx, exitedAt.Add(desktopUpdateWindow))
	defer cancel()
	var checkAt time.Time
	for ctx.Err() == nil {
		root, err := winpackage.RegisteredCodexRoot()
		if err == nil && !dotsSamePath(root, settings.AppPath) {
			target, running, err := storeUpdateProcess(ctx, settings.AppVersion, root, exitedAt)
			if err != nil {
				return err
			}
			if running && target.PID == 0 {
				return nil
			}
			if checkAt.IsZero() {
				checkAt = time.Now().Add(5 * time.Second)
			}
			launch := false
			if target.PID != 0 && ctx.Err() == nil {
				launch, err = closeDesktopForUpdate(target, nil)
				if err != nil {
					return err
				}
			} else if time.Now().After(checkAt) {
				// A failed Windows activation leaves no replacement PID.
				// Require the exact package, user, error, and update interval.
				checkAt = time.Now().Add(15 * time.Second)
				full := filepath.Base(root)
				busy := failedStoreActivation(ctx, full, exitedAt)
				if busy {
					// Recheck after the event query in case the app opened meanwhile.
					_, running, err = storeUpdateProcess(ctx, settings.AppVersion, root, exitedAt)
					if err != nil {
						return err
					}
				}
				launch = retryStoreActivation(settings.AppVersion, strings.Split(full, "_")[1], time.Since(exitedAt), busy, running)
			}
			if launch && ctx.Err() == nil {
				command := exec.Command(launcher, "codex", "desktop", "launch", "--root", filepath.Dir(settings.RuntimeRoot))
				executil.SuppressConsoleWindow(command)
				if err := command.Start(); err != nil {
					return fmt.Errorf("relaunch updated ChatGPT through CQ: %w", err)
				}
				return command.Process.Release()
			}
		}
		interval := 250 * time.Millisecond
		if time.Since(exitedAt) > 10*time.Second {
			interval = time.Second
		}
		if waitContext(ctx, interval) != nil {
			break
		}
	}
	return nil
}

func storeUpdateProcess(ctx context.Context, oldVersion, root string, exitedAt time.Time) (desktopRestartProcess, bool, error) {
	pids, err := dotsProcessIDs(ctx)
	if err != nil {
		return desktopRestartProcess{}, false, err
	}
	fullName := filepath.Base(root)
	newVersion := strings.Split(fullName, "_")[1] // RegisteredCodexRoot validates the package name.
	expected := filepath.Join(root, "app", "ChatGPT.exe")
	var target desktopRestartProcess
	for _, pid := range pids {
		process, err := windowsOwnedProcess(pid, 0)
		if err != nil {
			continue
		}
		image, imageErr := windowsProcessImage(process)
		if imageErr != nil || !dotsSamePath(image, expected) {
			windows.CloseHandle(process)
			continue
		}
		args, argErr := windowsProcessCommandLine(process)
		if argErr != nil || len(args) == 0 {
			windows.CloseHandle(process)
			return desktopRestartProcess{}, true, nil
		}
		if desktopChildProcess(args[1:]) {
			windows.CloseHandle(process)
			continue
		}
		var start, exit, kernel, user windows.Filetime
		valid := desktopUpdateReplacement(oldVersion, newVersion, args[1:]) &&
			winpackage.CheckCodexProcessPackage(process, fullName) == nil &&
			windows.GetProcessTimes(process, &start, &exit, &kernel, &user) == nil
		windows.CloseHandle(process)
		if target.PID != 0 || !valid {
			return desktopRestartProcess{}, true, nil
		}
		created := time.Unix(0, start.Nanoseconds())
		if created.Before(exitedAt.Add(-2*time.Second)) || time.Since(created) > 5*time.Second || created.After(time.Now()) {
			return desktopRestartProcess{}, true, nil
		}
		target = desktopRestartProcess{PID: uint32(pid), Start: start}
	}
	return target, target.PID != 0, nil
}

func desktopChildProcess(arguments []string) bool {
	for _, arg := range arguments {
		if strings.HasPrefix(arg, "--type=") {
			return true
		}
	}
	return false
}

// Restart Manager identifies the registered process by PID and creation time.
// Zero shutdown flags request the application's normal shutdown.
func closeDesktopForUpdate(target desktopRestartProcess, ready func() bool) (bool, error) {
	handle, err := windowsOwnedProcess(int(target.PID), windows.SYNCHRONIZE)
	if err != nil {
		return false, fmt.Errorf("open ChatGPT update process: %w", err)
	}
	defer windows.CloseHandle(handle)
	var start, exit, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(handle, &start, &exit, &kernel, &user); err != nil || start != target.Start {
		return false, errors.New("ChatGPT update process identity changed")
	}
	var session uint32
	var key [33]uint16
	status, _, _ := desktopRestartStart.Call(uintptr(unsafe.Pointer(&session)), 0, uintptr(unsafe.Pointer(&key[0])))
	if status != 0 {
		return false, fmt.Errorf("start ChatGPT update handoff: %w", windows.Errno(status))
	}
	defer desktopRestartEnd.Call(uintptr(session))
	status, _, _ = desktopRestartAdd.Call(uintptr(session), 0, 0, 1, uintptr(unsafe.Pointer(&target)), 0, 0)
	if status != 0 {
		return false, fmt.Errorf("register ChatGPT update process: %w", windows.Errno(status))
	}
	var needed, reason uint32
	count := uint32(1)
	var process desktopRestartProcessInfo
	status, _, _ = desktopRestartList.Call(uintptr(session), uintptr(unsafe.Pointer(&needed)), uintptr(unsafe.Pointer(&count)), uintptr(unsafe.Pointer(&process)), uintptr(unsafe.Pointer(&reason)))
	if status != 0 || count != 1 || reason != 0 || process.Process != target {
		return false, errors.New("ChatGPT update handoff does not identify one closable process")
	}
	if ready != nil && !ready() {
		return false, nil
	}
	status, _, _ = desktopRestartClose.Call(uintptr(session), 0, 0)
	if status != 0 {
		return false, fmt.Errorf("request graceful ChatGPT update shutdown: %w", windows.Errno(status))
	}
	if status, err := windows.WaitForSingleObject(handle, 5000); err != nil || status != windows.WAIT_OBJECT_0 {
		return false, errors.New("ChatGPT update process has not exited")
	}
	return true, nil
}

// Event 215 reports a Desktop AppX job conversion failure. Read structured
// fields so recovery works across Windows display languages.
func failedStoreActivation(ctx context.Context, full string, exitedAt time.Time) bool {
	system, err := windows.GetSystemDirectory()
	if err != nil || !winpackage.OfficialCodexPackage(full) {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	const query = `$ErrorActionPreference='Stop'
 $since=[DateTimeOffset]::FromUnixTimeMilliseconds([long]$env:CQ_EXIT_MS).LocalDateTime
 $container=$env:CQ_PACKAGE+'-'+[Security.Principal.WindowsIdentity]::GetCurrent().User.Value
 $events=Get-WinEvent -FilterHashtable @{LogName='Microsoft-Windows-AppModel-Runtime/Admin';Id=215;StartTime=$since} -MaxEvents 32
 foreach($event in $events){
   $fields=@{}
   foreach($item in ([xml]$event.ToXml()).Event.EventData.Data){$fields[$item.Name]=$item.InnerText}
   if($fields.PackageName -eq $env:CQ_PACKAGE -and $fields.ContainerName -eq $container -and $fields.ErrorCode -eq '2147942432'){exit 0}
 }
 exit 1`
	command := exec.CommandContext(ctx, filepath.Join(system, "WindowsPowerShell", "v1.0", "powershell.exe"), "-NoLogo", "-NoProfile", "-NonInteractive", "-Command", query)
	executil.SuppressConsoleWindow(command)
	command.Env = append(os.Environ(), "CQ_EXIT_MS="+strconv.FormatInt(exitedAt.UnixMilli(), 10), "CQ_PACKAGE="+full)
	return command.Run() == nil
}

// A Store activation can fail before the broker reports its exit status.
// Only trust a conflict for this user and package during this launch.
func desktopPackageBusy(s *Settings, since time.Time) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	root, err := winpackage.RegisteredCodexRoot()
	if err != nil || !failedStoreActivation(ctx, filepath.Base(root), since) {
		return false
	}
	current := *s
	current.AppPath = root
	running, err := NormalAppRunning(ctx, &current)
	return err == nil && !running
}
