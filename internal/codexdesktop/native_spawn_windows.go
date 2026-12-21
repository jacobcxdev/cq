//go:build windows

package codexdesktop

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"github.com/jacobcxdev/cq/internal/winpackage"
	"golang.org/x/sys/windows"
)

func spawnDesktopBrokerForStartup(_ context.Context, s *Settings, args, env []string, cancel context.CancelCauseFunc) error {
	_, err := spawnWindowsHelper(s, helperExecutable(s), "native-broker", args, env, func(code int) { brokerExit(cancel, code) })
	return err
}

func brokerExit(cancel context.CancelCauseFunc, code int) {
	if code == DesktopPackageBusyExitCode {
		cancel(ErrDesktopPackageBusy)
	}
}

func launchWindowsPackage(create func() error, sleep func(time.Duration)) error {
	for attempt := 0; ; attempt++ {
		err := create()
		if !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
			return err
		}
		if attempt == 6 {
			return ErrDesktopPackageBusy
		}
		sleep(time.Second << min(attempt, 3))
	}
}

func nativeAppExecutable(s *Settings) string { return filepath.Join(s.AppPath, "app", "ChatGPT.exe") }
func nativeAppCheck(s *Settings) error       { return CheckWindowsApp(s) }
func nativeAppArchive(s *Settings) (string, error) {
	return windowsRendererArchive(s.AppPath)
}
func nativePipeLaunchArgs(args []string) []string {
	return append([]string(nil), args...)
}
func nativeDebugFlagsMatch(flags []string) bool {
	if len(flags) != 2 || flags[0] != "--remote-debugging-pipe" || !strings.HasPrefix(flags[1], "--remote-debugging-io-pipes=") {
		return false
	}
	values := strings.Split(strings.TrimPrefix(flags[1], "--remote-debugging-io-pipes="), ",")
	if len(values) != 2 || values[0] == values[1] {
		return false
	}
	for _, value := range values {
		number, err := strconv.ParseUint(value, 10, 64)
		if err != nil || number == 0 {
			return false
		}
	}
	return true
}

// Chromium on Windows receives native HANDLE values in this switch. Its
// --remote-debugging-pipe descriptor 3/4 contract applies only to POSIX.
func startNativeApp(executable string, args, env []string, input, output *os.File) (*os.Process, error) {
	if input == nil || output == nil {
		return nil, errors.New("native debugger pipe unavailable")
	}
	for _, arg := range args {
		if strings.HasPrefix(arg, "--remote-debugging-") {
			return nil, errors.New("native debugger flags are broker-owned")
		}
	}
	process := windows.CurrentProcess()
	var childInput, childOutput windows.Handle
	if err := windows.DuplicateHandle(process, windows.Handle(input.Fd()), process, &childInput, 0, true, windows.DUPLICATE_SAME_ACCESS); err != nil {
		return nil, err
	}
	defer windows.CloseHandle(childInput)
	if err := windows.DuplicateHandle(process, windows.Handle(output.Fd()), process, &childOutput, 0, true, windows.DUPLICATE_SAME_ACCESS); err != nil {
		return nil, err
	}
	defer windows.CloseHandle(childOutput)
	flag := "--remote-debugging-io-pipes=" + strconv.FormatUint(uint64(childInput), 10) + "," + strconv.FormatUint(uint64(childOutput), 10)
	arguments := append(append([]string{executable}, args...), "--remote-debugging-pipe", flag)
	null, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		return nil, err
	}
	defer null.Close()
	fullName := filepath.Base(filepath.Dir(filepath.Dir(executable)))
	if winpackage.OfficialCodexPackage(fullName) {
		alias, err := winpackage.CodexDesktopAlias()
		if err != nil {
			return nil, err
		}
		return startWindowsPackagedApp(alias, fullName, arguments, env, [3]*os.File{null, null, null}, childInput, childOutput)
	}
	return os.StartProcess(executable, arguments, &os.ProcAttr{
		Env:   env,
		Files: []*os.File{null, null, null},
		Sys:   &syscall.SysProcAttr{AdditionalInheritedHandles: []syscall.Handle{syscall.Handle(childInput), syscall.Handle(childOutput)}},
	})
}

// Windows grants Store identity when it resolves the registered execution
// alias, including when CreateProcess inherits a handle list. Validate the
// exact image and package on the suspended child before it can use those pipes.
func startWindowsPackagedApp(alias, fullName string, arguments, env []string, std [3]*os.File, input, output windows.Handle) (*os.Process, error) {
	application, err := windows.UTF16PtrFromString(alias)
	if err != nil {
		return nil, err
	}
	line := windows.ComposeCommandLine(arguments)
	block, err := windowsLaunchEnvironment(env)
	if err != nil {
		return nil, err
	}
	handles := [...]windows.Handle{0, 0, 0, input, output}
	parent := windows.CurrentProcess()
	for i, file := range std {
		if err := windows.DuplicateHandle(parent, windows.Handle(file.Fd()), parent, &handles[i], 0, true, windows.DUPLICATE_SAME_ACCESS); err != nil {
			return nil, err
		}
		defer windows.CloseHandle(handles[i])
	}
	list, err := windows.NewProcThreadAttributeList(1)
	if err != nil {
		return nil, err
	}
	defer list.Delete()
	if err := list.Update(windows.PROC_THREAD_ATTRIBUTE_HANDLE_LIST, unsafe.Pointer(&handles[0]), unsafe.Sizeof(handles)); err != nil {
		return nil, err
	}
	var startup windows.StartupInfoEx
	startup.Cb = uint32(unsafe.Sizeof(startup))
	startup.Flags = windows.STARTF_USESTDHANDLES
	startup.StdInput, startup.StdOutput, startup.StdErr = handles[0], handles[1], handles[2]
	startup.ProcThreadAttributeList = list.List()
	var info windows.ProcessInformation
	flags := uint32(windows.EXTENDED_STARTUPINFO_PRESENT | windows.CREATE_UNICODE_ENVIRONMENT | windows.CREATE_SUSPENDED)
	prepareWindowsGitSigning()
	err = launchWindowsPackage(func() error {
		// CreateProcess may modify its command line, even on failure.
		command, err := windows.UTF16PtrFromString(line)
		if err != nil {
			return err
		}
		return windows.CreateProcess(application, command, nil, nil, true, flags, &block[0], nil, &startup.StartupInfo, &info)
	}, time.Sleep)
	runtime.KeepAlive(handles)
	if err != nil {
		return nil, fmt.Errorf("launch registered ChatGPT execution alias: %w", err)
	}
	defer windows.CloseHandle(info.Process)
	defer windows.CloseHandle(info.Thread)
	started := false
	defer func() {
		if !started {
			_ = windows.TerminateProcess(info.Process, 1)
		}
	}()
	image, err := windowsProcessImage(info.Process)
	if err != nil || !dotsSamePath(image, arguments[0]) {
		return nil, errors.New("registered ChatGPT alias resolved to a different executable")
	}
	if err := winpackage.CheckCodexProcessPackage(info.Process, fullName); err != nil {
		return nil, err
	}
	app, err := os.FindProcess(int(info.ProcessId))
	if err != nil {
		return nil, err
	}
	if _, err := windows.ResumeThread(info.Thread); err != nil {
		_ = app.Release()
		return nil, err
	}
	started = true
	return app, nil
}

func windowsLaunchEnvironment(env []string) ([]uint16, error) {
	if len(env) == 0 {
		return []uint16{0, 0}, nil
	}
	env = slices.Clone(env)
	slices.SortStableFunc(env, func(left, right string) int {
		leftName, _, _ := strings.Cut(left, "=")
		rightName, _, _ := strings.Cut(right, "=")
		return strings.Compare(strings.ToUpper(leftName), strings.ToUpper(rightName))
	})
	var block []uint16
	for _, entry := range env {
		encoded, err := windows.UTF16FromString(entry)
		if err != nil {
			return nil, errors.New("invalid Windows Desktop launch environment")
		}
		block = append(block, encoded...)
	}
	return append(block, 0), nil
}
