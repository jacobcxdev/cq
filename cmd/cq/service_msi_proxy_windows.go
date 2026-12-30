//go:build windows

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"time"
	"unsafe"

	"github.com/jacobcxdev/cq/internal/fsutil"
	"github.com/jacobcxdev/cq/internal/installstate"
	"github.com/jacobcxdev/cq/internal/userdirs"
	"golang.org/x/sys/windows"
)

type msiProxyRecovery struct {
	Digest     string `json:"digest"`
	Standalone bool   `json:"standalone"`
}

func init() {
	windowsMSIProxyHook = runWindowsMSIProxyHook
	windowsMSIPendingReplacement = pendingWindowsMSIReplacement
	watchWindowsMSIDrain = serveWindowsMSIDrain
}

// ProcessComponents drops the predecessor's reference before its uninstall
// action. On an upgrade the new product already owns the shared shortcut
// component, but RegisterProduct has not published it yet. Installed and
// advertised products can precede that client and survive a normal uninstall.
func pendingWindowsMSIReplacement() (bool, error) {
	component, err := windows.UTF16PtrFromString("{86E61A9C-92EE-4A4A-A89D-7BA1F2749C4D}")
	if err != nil {
		return false, err
	}
	msi := windows.NewLazySystemDLL("msi.dll")
	enum := msi.NewProc("MsiEnumClientsW")
	query := msi.NewProc("MsiQueryProductStateW")
	// MsiEnumClients requires successive calls on the same thread.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	return hasPendingMSIReplacement(func(index uint32) (int32, bool, error) {
		var product [39]uint16
		rc, _, _ := enum.Call(uintptr(unsafe.Pointer(component)), uintptr(index), uintptr(unsafe.Pointer(&product[0])))
		switch windows.Errno(rc) {
		case windows.ERROR_UNKNOWN_COMPONENT, windows.ERROR_NO_MORE_ITEMS:
			return 0, false, nil
		case windows.ERROR_SUCCESS:
			state, _, _ := query.Call(uintptr(unsafe.Pointer(&product[0])))
			return int32(state), true, nil
		default:
			return 0, false, fmt.Errorf("enumerate Windows Installer component clients: %w", windows.Errno(rc))
		}
	})
}

func runWindowsMSIProxyHook(args []string) error {
	if len(args) != 2 {
		return errors.New("invalid MSI proxy action")
	}
	product, err := windows.GUIDFromString(args[1])
	if err != nil {
		return fmt.Errorf("invalid MSI product code: %w", err)
	}
	roots, err := userdirs.Default()
	if err != nil {
		return err
	}
	fs := fsutil.OSFileSystem{}
	name := "msi-proxy-" + product.String() + ".json"
	recordPath := filepath.Join(roots.State, name)
	executable := filepath.Join(filepath.Dir(filepath.Dir(roots.State)), "Programs", "cq", "cq.exe")
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	if args[0] == "prepare" {
		if err := prepareWindowsMSIProxy(ctx, executable, recordPath); err != nil {
			return err
		}
		return waitWindowsMSIExecutable(ctx, executable)
	}
	if args[0] != "restore" && args[0] != "commit" {
		return errors.New("unknown MSI proxy action")
	}

	directory, err := fs.OpenSecureDirectory(roots.State)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer directory.Close()
	data, err := fsutil.ReadSecureFileInDirectory(fs, directory, name, 512)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if args[0] == "restore" {
		var record msiProxyRecovery
		if err := json.Unmarshal(data, &record); err != nil {
			return err
		}
		if err := restoreWindowsMSIProxy(ctx, executable, record); err != nil {
			return err
		}
	}
	return directory.Remove(name)
}

// Task Scheduler can report a stopped task before the image is unmapped.
// Open without truncating or writing. A busy image must fail in the rollback
// window, before InstallFiles can queue a replacement at the next boot.
func waitWindowsMSIExecutable(ctx context.Context, executable string) error {
	name, err := windows.UTF16PtrFromString(executable)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	for {
		handle, err := windows.CreateFile(name, windows.FILE_WRITE_DATA, 0, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
		switch err {
		case nil:
			return windows.CloseHandle(handle)
		case windows.ERROR_FILE_NOT_FOUND, windows.ERROR_PATH_NOT_FOUND:
			return nil
		case windows.ERROR_SHARING_VIOLATION, windows.ERROR_ACCESS_DENIED, windows.ERROR_USER_MAPPED_FILE:
			if waitErr := waitForServicePoll(ctx, 100*time.Millisecond); waitErr != nil {
				return fmt.Errorf("CQ executable is still in use: %w", errors.Join(err, waitErr))
			}
		default:
			return fmt.Errorf("check CQ executable before replacement: %w", err)
		}
	}
}

func prepareWindowsMSIProxy(ctx context.Context, executable, recordPath string) error {
	digest, err := digestWindowsMSIPredecessor(executable)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	lifecycle, err := windowsServiceLifecycleForExecutable(executable)
	if err != nil {
		return err
	}
	if err := lifecycle.Store.CheckClaim(installstate.OwnerWinGet, executable); err != nil {
		return err
	}
	// Use the predecessor's normal compatibility and ownership checks before
	// touching the listener. The candidate must not advance its epoch here.
	output, err := windowsServiceCommand(ctx, executable, "service", "status", "--json").Output()
	if err != nil {
		return fmt.Errorf("predecessor CQ service preflight: %w", err)
	}
	var status serviceStatus
	if err := json.Unmarshal(output, &status); err != nil {
		return fmt.Errorf("decode predecessor CQ status: %w", err)
	}
	runtime := inspectWindowsProxyRuntime(ctx, executable)
	listenerAbsent := !runtime.Running && runtime.Error == errWindowsProxyListenerAbsent.Error()
	if listenerAbsent && !status.Proxy.Registered {
		return nil
	}
	if !listenerAbsent && !runtime.Healthy {
		return fmt.Errorf("cannot verify existing CQ proxy: %s", runtime.Error)
	}
	record := msiProxyRecovery{Digest: digest, Standalone: !listenerAbsent && !status.Proxy.Running}
	if status.Proxy.Running && (!status.Proxy.Healthy || status.Proxy.PID != runtime.PID) {
		return errors.New("existing listener differs from the scheduled CQ proxy")
	}
	if !record.Standalone {
		installed, err := lifecycle.Store.Load()
		if err != nil || installed.BinaryDigest != digest {
			return errors.Join(errors.New("cannot verify ownership of the scheduled CQ proxy"), err)
		}
	}

	var process windows.Handle
	if !listenerAbsent {
		process, err = openWindowsMSIProxyProcess(ctx, uint32(runtime.PID), executable)
		if err != nil {
			return err
		}
		defer windows.CloseHandle(process)
	}
	// Older executables do not advertise a drain endpoint. Once advertised,
	// failure to reach it or obtain a live acknowledgement must abort prepare.
	if status.MSIProxyDrain && !listenerAbsent {
		drain, err := requestWindowsMSIDrain(ctx, runtime.PID)
		if err != nil {
			return fmt.Errorf("drain CQ proxy before replacement: %w", err)
		}
		defer drain.Close()
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, windowsProxyStopBudget)
		defer cancel()
	}
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	if listenerAbsent {
		return fsutil.SecureAtomicWrite(fsutil.OSFileSystem{}, recordPath, data)
	}
	stop := func() error {
		if !status.MSIProxyDrain {
			// A legacy proxy remains open during scheduler validation. Recheck
			// its identity and sockets at the last possible point before stop.
			if err := verifyWindowsMSIProxyProcess(ctx, process, uint32(runtime.PID), executable); err != nil {
				return err
			}
			if err := checkLegacyWindowsMSIIdle(ctx, runtime.Listener, runtime.PID); err != nil {
				return err
			}
		}
		// A refused preflight must not arm RestoreCQOnError. Persist recovery
		// only once every admission and ownership check has passed.
		if err := fsutil.SecureAtomicWrite(fsutil.OSFileSystem{}, recordPath, data); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if record.Standalone {
			return terminateStandaloneMSIProxy(process)
		}
		return installedWindowsTasks.stopMSIProxyInstance(ctx, runtime.PID)
	}
	if record.Standalone {
		return stop()
	}
	return lifecycle.Platform.(*windowsTaskServicePlatform).stopMSIProxy(ctx, runtime.PID, stop)
}

func terminateStandaloneMSIProxy(process windows.Handle) error {
	if err := windows.TerminateProcess(process, 0); err != nil {
		wait, waitErr := windows.WaitForSingleObject(process, 0)
		if waitErr == nil && wait == windows.WAIT_OBJECT_0 {
			return nil
		}
		return fmt.Errorf("stop standalone CQ proxy: %w", err)
	}
	wait, err := windows.WaitForSingleObject(process, 10000)
	if err != nil {
		return fmt.Errorf("wait for standalone CQ proxy: %w", err)
	}
	if wait != windows.WAIT_OBJECT_0 {
		return errors.New("standalone CQ proxy did not exit")
	}
	return nil
}

// The paused listener cannot answer HTTP health probes. Recheck the secured
// task definition, user, and instance before stopping the verified process.
func (platform *windowsTaskServicePlatform) stopMSIProxy(ctx context.Context, pid int, stop func() error) error {
	status, state, err := platform.inspectTask(ctx, windowsProxyTask)
	if err != nil {
		return err
	}
	if !status.Running || pid <= 0 || len(state.EnginePIDs) != 1 || int(state.EnginePIDs[0]) != pid {
		return errors.New("scheduled CQ proxy changed during MSI handoff")
	}
	if err := stop(); err != nil {
		return err
	}
	return platform.waitTaskStopped(ctx, windowsProxyTaskPath)
}

// Stop only the matched IRunningTask. A task-wide /End could kill a new
// instance, and terminating a scheduled process bypasses its normal stop path.
func (folder windowsTaskFolder) stopMSIProxyInstance(ctx context.Context, pid int) error {
	script := fmt.Sprintf(`$ErrorActionPreference='Stop'
$service=New-Object -ComObject 'Schedule.Service'
$service.Connect()
$instances=$service.GetFolder('%s').GetTask('Proxy').GetInstances(0)
if ($instances.Count -ne 1) { throw 'CQ proxy instance count changed' }
$instance=$instances.Item(1)
if ([uint32]$instance.EnginePID -ne %d) { throw 'CQ proxy instance changed' }
$instance.Stop()`, folder.path(), pid)
	if _, err := runWindowsTaskPowerShell(ctx, script); err != nil {
		return fmt.Errorf("stop scheduled CQ proxy instance: %w", err)
	}
	return nil
}

func digestWindowsMSIPredecessor(executable string) (string, error) {
	programs := filepath.Dir(filepath.Dir(executable))
	for _, path := range []string{programs, filepath.Dir(executable), executable} {
		name, err := windows.UTF16PtrFromString(path)
		if err != nil {
			return "", err
		}
		attributes, err := windows.GetFileAttributes(name)
		if err != nil {
			return "", &os.PathError{Op: "inspect CQ installation", Path: path, Err: err}
		}
		if attributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
			return "", fmt.Errorf("CQ installation path is a reparse point: %s", path)
		}
	}
	return installstate.DigestFile(executable)
}

func openWindowsMSIProxyProcess(ctx context.Context, pid uint32, executable string) (windows.Handle, error) {
	handle, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.PROCESS_TERMINATE|windows.SYNCHRONIZE, false, pid)
	if err != nil {
		return 0, err
	}
	if err := verifyWindowsMSIProxyProcess(ctx, handle, pid, executable); err != nil {
		return 0, errors.Join(err, windows.CloseHandle(handle))
	}
	return handle, nil
}

func verifyWindowsMSIProxyProcess(ctx context.Context, handle windows.Handle, pid uint32, executable string) error {
	if err := verifyWindowsMSIUserSession(handle, pid); err != nil {
		return err
	}
	// Validate the image on the same handle used for termination. Recheck the
	// listener afterwards so a stale netstat observation cannot select a PID.
	image, err := windowsProcessImageFromHandle(handle)
	if err != nil {
		return err
	}
	listener := inspectWindowsProxyRuntime(ctx, executable)
	if !sameServiceExecutable(image, executable) || !listener.Healthy || listener.PID != int(pid) {
		return errors.New("CQ proxy identity changed")
	}
	return nil
}

func verifyWindowsMSIUserSession(handle windows.Handle, pid uint32) error {
	var token windows.Token
	if err := windows.OpenProcessToken(handle, windows.TOKEN_QUERY, &token); err != nil {
		return err
	}
	defer token.Close()
	owner, err := token.GetTokenUser()
	if err != nil {
		return err
	}
	current, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return err
	}
	var session, currentSession uint32
	if !owner.User.Sid.Equals(current.User.Sid) ||
		windows.ProcessIdToSessionId(pid, &session) != nil ||
		windows.ProcessIdToSessionId(windows.GetCurrentProcessId(), &currentSession) != nil ||
		session != currentSession {
		return errors.New("CQ MSI peer belongs to another user or session")
	}
	return nil
}

func restoreWindowsMSIProxy(ctx context.Context, executable string, record msiProxyRecovery) error {
	digest, err := digestWindowsMSIPredecessor(executable)
	if err != nil {
		return err
	}
	if digest != record.Digest {
		return errors.New("MSI rollback executable differs from the predecessor")
	}
	if !record.Standalone {
		lifecycle, err := windowsServiceLifecycleForExecutable(executable)
		if err != nil {
			return err
		}
		status, err := lifecycle.Platform.Inspect(ctx)
		if err != nil {
			return err
		}
		if status.Proxy.Healthy && status.Refresh.Healthy {
			return nil
		}
		if err := windowsServiceCommand(ctx, executable, "service", "install", "--owner=winget").Run(); err != nil {
			return fmt.Errorf("restore previous CQ services: %w", err)
		}
		return nil
	}
	runtime := inspectWindowsProxyRuntime(ctx, executable)
	if runtime.Healthy {
		return nil
	}
	if runtime.Error != errWindowsProxyListenerAbsent.Error() {
		return errors.New("cannot safely restore the standalone CQ listener")
	}
	// Do not tie the restored proxy's lifetime to the MSI helper's context.
	command := windowsServiceCommand(context.Background(), executable, "proxy", "start")
	if err := command.Start(); err != nil {
		return fmt.Errorf("restore standalone CQ proxy: %w", err)
	}
	defer command.Process.Release()
	for {
		runtime = inspectWindowsProxyRuntime(ctx, executable)
		if runtime.Healthy && runtime.PID == command.Process.Pid {
			return nil
		}
		if runtime.Running && runtime.PID != command.Process.Pid {
			return errors.New("another process took the CQ proxy listener during rollback")
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("standalone CQ proxy did not recover: %w", ctx.Err())
		case <-time.After(time.Second):
		}
	}
}
