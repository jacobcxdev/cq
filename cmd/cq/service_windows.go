//go:build windows

package main

//go:generate go run github.com/tc-hib/go-winres@v0.3.3 make --in console_windows.json --arch amd64,arm64 --out console

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"

	"github.com/jacobcxdev/cq/internal/fsutil"
	"github.com/jacobcxdev/cq/internal/httputil"
	"github.com/jacobcxdev/cq/internal/installer"
	"github.com/jacobcxdev/cq/internal/installstate"
	"github.com/jacobcxdev/cq/internal/proxy"
	"github.com/jacobcxdev/cq/internal/userdirs"
	"golang.org/x/sys/windows"
)

var (
	errWindowsProxyListenerAbsent = errors.New("proxy listener is absent")
	errWindowsProxyListenerPID    = errors.New("proxy listener PID is invalid")
	errWindowsProxyListenerOwners = errors.New("proxy listener ownership is ambiguous")
	loadWindowsProxyPort          = func() (int, error) {
		config, err := proxy.LoadExistingConfig()
		if err != nil {
			return 0, err
		}
		return config.Port, nil
	}
	runWindowsNetstat = func(ctx context.Context) ([]byte, error) {
		return windowsServiceCommand(ctx, "netstat.exe", "-ano", "-p", "tcp").Output()
	}
	windowsProcessExecutable = queryWindowsProcessExecutable
	checkWindowsProxyHealth  = checkWindowsProxyHTTPHealth
)

func init() {
	serviceLifecycleFactory = defaultWindowsServiceLifecycle
	legacyMSIServiceLifecycleFactory = newWindowsLegacyMSIServiceLifecycle
}

func defaultWindowsServiceLifecycle(stableExecutable string) (*serviceLifecycle, error) {
	executable, err := resolveServiceExecutable(stableExecutable)
	if err != nil {
		return nil, err
	}
	return windowsServiceLifecycleForExecutable(executable)
}

func windowsServiceLifecycleForExecutable(executable string) (*serviceLifecycle, error) {
	roots, err := userdirs.Default()
	if err != nil {
		return nil, err
	}
	sid, err := currentWindowsServiceSID()
	if err != nil {
		return nil, err
	}
	return newWindowsServiceLifecycle(
		executable,
		sid,
		roots,
		installedWindowsTasks.run,
		installedWindowsTasks.queryTask,
		inspectWindowsProxyRuntime,
	), nil
}

// The v0.53.5 patch runs CQ from Windows Installer's Binary table. Service
// ownership and rollback still refer to the original, unchanged executable.
func newWindowsLegacyMSIServiceLifecycle(path string) (*serviceLifecycle, error) {
	anchors, err := userdirs.WindowsAppDataAnchors()
	if err != nil {
		return nil, err
	}
	programs := filepath.Join(anchors.LocalAppData, "Programs")
	directory := filepath.Join(programs, "cq")
	executable := filepath.Join(directory, "cq.exe")
	if !equalWindowsPath(path, executable) {
		return nil, fmt.Errorf("%w: legacy MSI executable is outside the current user's CQ installation", installstate.ErrOwnershipConflict)
	}
	for _, entry := range []string{programs, directory, executable} {
		name, err := windows.UTF16PtrFromString(entry)
		if err != nil {
			return nil, err
		}
		attributes, err := windows.GetFileAttributes(name)
		if err != nil {
			return nil, fmt.Errorf("inspect legacy MSI path: %w", err)
		}
		if attributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
			return nil, fmt.Errorf("%w: legacy MSI path contains a reparse point", installstate.ErrOwnershipConflict)
		}
	}
	var expected string
	switch runtime.GOARCH {
	case "amd64":
		expected = "797fa89597c4010af2132356d79d46f8f4abe47021b0328377ce40ef67fc89bd"
	case "arm64":
		expected = "b4a50a379821b81fb07b4c1b79be141610badff27f7a72affc2b5875d0c75c0a"
	default:
		return nil, fmt.Errorf("unsupported legacy MSI architecture %s", runtime.GOARCH)
	}
	digest, err := installstate.DigestFile(executable)
	if err != nil {
		return nil, fmt.Errorf("verify legacy MSI executable: %w", err)
	}
	if digest != expected {
		return nil, fmt.Errorf("%w: legacy MSI executable differs from the published CQ v0.53.5 binary", installstate.ErrOwnershipConflict)
	}
	lifecycle, err := windowsServiceLifecycleForExecutable(path)
	if err != nil {
		return nil, err
	}
	lifecycle.Version = "0.53.5"
	// Rollback runs this newer helper on behalf of the pinned older binary.
	// That binary only recognises a repeating logon trigger for Refresh.
	lifecycle.Platform.(*windowsTaskServicePlatform).legacyRefreshTrigger = true
	return lifecycle, nil
}

func newWindowsServiceLifecycle(
	executable string,
	sid string,
	roots userdirs.Roots,
	run func(context.Context, ...string) ([]byte, error),
	queryState func(context.Context, string) (windowsTaskRuntimeState, error),
	inspectProxy func(context.Context, string) componentStatus,
) *serviceLifecycle {
	platform := &windowsTaskServicePlatform{
		sid:             sid,
		executable:      executable,
		temporaryRoot:   filepath.Join(roots.State, "task-xml"),
		refreshInterval: 1800,
		run:             run,
		queryState:      queryState,
		queryFolder:     installedWindowsTasks.query,
		createFolder:    installedWindowsTasks.create,
		removeFolder:    installedWindowsTasks.removeIfEmpty,
		inspectProxy:    inspectProxy,
	}
	return &serviceLifecycle{
		Platform:       platform,
		Store:          &installstate.Store{FS: fsutil.OSFileSystem{}, Roots: roots},
		Executable:     executable,
		Version:        version,
		StatusAttempts: 30,
		StatusInterval: time.Second,
		MutationLocker: installer.FileInstallLocker{FS: fsutil.OSFileSystem{}, StateRoot: roots.State},
	}
}

func currentWindowsServiceSID() (string, error) {
	token, err := windows.OpenCurrentProcessToken()
	if err != nil {
		return "", fmt.Errorf("open current Windows process token: %w", err)
	}
	defer token.Close()
	user, err := token.GetTokenUser()
	if err != nil {
		return "", fmt.Errorf("read current Windows token user: %w", err)
	}
	if user.User.Sid == nil || !user.User.Sid.IsValid() {
		return "", fmt.Errorf("current Windows token has invalid SID")
	}
	return user.User.Sid.String(), nil
}

func resolveWindowsExecutable() (string, error) {
	return resolveServiceExecutable("")
}

func windowsServiceCommand(ctx context.Context, name string, args ...string) *exec.Cmd {
	command := exec.CommandContext(ctx, name, args...)
	command.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW}
	return command
}

// Production binds the installed folder. Native tests bind a disposable sibling
// so their lifecycle never stops or replaces a running service.
type windowsTaskFolder string

const installedWindowsTasks windowsTaskFolder = windowsTaskFolderName

func (folder windowsTaskFolder) path() string {
	return `\` + string(folder)
}

func (folder windowsTaskFolder) run(ctx context.Context, args ...string) ([]byte, error) {
	if len(args) >= 3 && strings.EqualFold(args[1], "/TN") {
		switch strings.ToLower(args[0]) {
		case "/run", "/end", "/delete":
			return folder.mutate(ctx, strings.ToLower(args[0]), args[2])
		}
	}
	output, err := windowsServiceCommand(ctx, "schtasks.exe", args...).CombinedOutput()
	if err == nil {
		return output, nil
	}
	message := strings.TrimSpace(string(output))
	code := uint32(1)
	var exitError *exec.ExitError
	if errors.As(err, &exitError) {
		code = uint32(exitError.ExitCode())
	}
	return output, windowsTaskCommandError{Code: code, Output: message}
}

func (folder windowsTaskFolder) mutate(ctx context.Context, action, taskPath string) ([]byte, error) {
	taskFolder, taskName, err := folder.splitPath(taskPath)
	if err != nil {
		return nil, err
	}
	comTaskFolder := strings.TrimSuffix(taskFolder, `\`)
	var operation string
	switch action {
	case "/run":
		operation = fmt.Sprintf(`$task=$service.GetFolder('%s').GetTask('%s'); $null=$task.Run($null)`, comTaskFolder, taskName)
	case "/end":
		operation = fmt.Sprintf(`$task=$service.GetFolder('%s').GetTask('%s'); $instances=$task.GetInstances(0); for($index=1;$index -le $instances.Count;$index++){ $instances.Item($index).Stop() }`, comTaskFolder, taskName)
	case "/delete":
		operation = fmt.Sprintf(`$service.GetFolder('%s').DeleteTask('%s',0)`, comTaskFolder, taskName)
	default:
		return nil, fmt.Errorf("unsupported Windows task mutation %q", action)
	}
	script := fmt.Sprintf(
		`$ErrorActionPreference='Stop'; $service=New-Object -ComObject 'Schedule.Service'; $service.Connect(); $code=[int64]0; try { %s } catch { $code=[int64]$_.Exception.HResult }; [pscustomobject]@{Code=$code} | ConvertTo-Json -Compress`,
		operation,
	)
	output, err := runWindowsTaskPowerShell(ctx, script)
	if err != nil {
		return nil, err
	}
	var result struct {
		Code int64 `json:"Code"`
	}
	decoder := json.NewDecoder(bytes.NewReader(output))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&result); err != nil {
		return nil, fmt.Errorf("decode Windows task mutation: %w", err)
	}
	code, err := normaliseWindowsHRESULT(result.Code)
	if err != nil {
		return nil, fmt.Errorf("decode Windows task mutation: %w", err)
	}
	if code != 0 {
		return nil, windowsTaskCommandError{Code: code}
	}
	return nil, nil
}

func (folder windowsTaskFolder) queryTask(ctx context.Context, taskPath string) (windowsTaskRuntimeState, error) {
	taskFolder, taskName, err := folder.splitPath(taskPath)
	if err != nil {
		return windowsTaskRuntimeState{}, err
	}
	comTaskFolder := strings.TrimSuffix(taskFolder, `\`)
	script := fmt.Sprintf(
		`$ErrorActionPreference='Stop'; $service=New-Object -ComObject 'Schedule.Service'; $service.Connect(); try { $registered=$service.GetFolder('%s').GetTask('%s'); $instances=$registered.GetInstances(0); $pids=@(); for($index=1;$index -le $instances.Count;$index++){ $pids += [uint32]$instances.Item($index).EnginePID }; $state=[int]$registered.State; [pscustomobject]@{Exists=$true;Code=[int64]0;Running=($state -eq 4);Queued=($state -eq 2);LastResult=[int64]$registered.LastTaskResult;EnginePIDs=@($pids);SecurityDescriptor=[string]$registered.GetSecurityDescriptor(4)} | ConvertTo-Json -Compress } catch { $code=[int64]$_.Exception.HResult; if($code -eq -2147024894){ [pscustomobject]@{Exists=$false;Code=$code;Running=$false;LastResult=[int64]0;EnginePIDs=@();SecurityDescriptor=''} | ConvertTo-Json -Compress } else { throw } }`,
		comTaskFolder,
		taskName,
	)
	output, err := windowsServiceCommand(ctx, "powershell.exe", "-NoLogo", "-NoProfile", "-NonInteractive", "-Command", script).CombinedOutput()
	if err != nil {
		message := strings.TrimSpace(string(output))
		return windowsTaskRuntimeState{}, fmt.Errorf("query Windows task runtime: %w: %s", err, message)
	}
	if len(output) > 64<<10 {
		return windowsTaskRuntimeState{}, fmt.Errorf("Windows task runtime output exceeds size limit")
	}
	var state struct {
		Exists             bool     `json:"Exists"`
		Code               int64    `json:"Code"`
		Running            bool     `json:"Running"`
		Queued             bool     `json:"Queued"`
		LastResult         int64    `json:"LastResult"`
		EnginePIDs         []uint32 `json:"EnginePIDs"`
		SecurityDescriptor string   `json:"SecurityDescriptor"`
	}
	decoder := json.NewDecoder(bytes.NewReader(output))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&state); err != nil {
		return windowsTaskRuntimeState{}, fmt.Errorf("decode Windows task runtime: %w", err)
	}
	code, err := normaliseWindowsHRESULT(state.Code)
	if err != nil {
		return windowsTaskRuntimeState{}, fmt.Errorf("decode Windows task runtime code: %w", err)
	}
	if !state.Exists {
		return windowsTaskRuntimeState{}, windowsTaskCommandError{Code: code}
	}
	lastResult, err := normaliseWindowsHRESULT(state.LastResult)
	if err != nil {
		return windowsTaskRuntimeState{}, fmt.Errorf("decode Windows task last result: %w", err)
	}
	return windowsTaskRuntimeState{
		Running:            state.Running,
		Queued:             state.Queued,
		LastResult:         lastResult,
		HasLastResult:      true,
		EnginePIDs:         append([]uint32(nil), state.EnginePIDs...),
		SecurityDescriptor: state.SecurityDescriptor,
	}, nil
}

func normaliseWindowsHRESULT(value int64) (uint32, error) {
	if value < -1<<31 || value > 1<<32-1 {
		return 0, fmt.Errorf("Windows HRESULT %d is outside 32-bit range", value)
	}
	return uint32(value), nil
}

func (folder windowsTaskFolder) query(ctx context.Context) (windowsTaskFolderState, error) {
	script := fmt.Sprintf(`$ErrorActionPreference='Stop'; $service=New-Object -ComObject 'Schedule.Service'; $service.Connect(); try { $folder=$service.GetFolder('%s'); [pscustomobject]@{Exists=$true;SecurityDescriptor=[string]$folder.GetSecurityDescriptor(4)} | ConvertTo-Json -Compress } catch { if ($_.Exception.HResult -eq -2147024894) { [pscustomobject]@{Exists=$false;SecurityDescriptor=''} | ConvertTo-Json -Compress } else { throw } }`, folder.path())
	output, err := runWindowsTaskPowerShell(ctx, script)
	if err != nil {
		return windowsTaskFolderState{}, fmt.Errorf("query Windows task folder: %w", err)
	}
	var state windowsTaskFolderState
	decoder := json.NewDecoder(bytes.NewReader(output))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&state); err != nil {
		return windowsTaskFolderState{}, fmt.Errorf("decode Windows task folder: %w", err)
	}
	return state, nil
}

func (folder windowsTaskFolder) create(ctx context.Context, securityDescriptor string) error {
	script := fmt.Sprintf(
		`$ErrorActionPreference='Stop'; $service=New-Object -ComObject 'Schedule.Service'; $service.Connect(); $root=$service.GetFolder('\'); try { $null=$service.GetFolder('%s') } catch { if ($_.Exception.HResult -ne -2147024894) { throw }; $null=$root.CreateFolder('%s','%s') }`,
		folder.path(), folder, securityDescriptor,
	)
	_, err := runWindowsTaskPowerShell(ctx, script)
	if err != nil {
		return fmt.Errorf("create Windows task folder: %w", err)
	}
	return nil
}

func (folder windowsTaskFolder) removeIfEmpty(ctx context.Context) error {
	script := fmt.Sprintf(`$ErrorActionPreference='Stop'; $service=New-Object -ComObject 'Schedule.Service'; $service.Connect(); $root=$service.GetFolder('\'); $folder=$null; try { $folder=$service.GetFolder('%s') } catch { if ($_.Exception.HResult -ne -2147024894) { throw } }; if ($null -ne $folder -and $folder.GetTasks(0).Count -eq 0 -and $folder.GetFolders(0).Count -eq 0) { $root.DeleteFolder('%s',0) }; exit 0`, folder.path(), folder)
	_, err := runWindowsTaskPowerShell(ctx, script)
	if err != nil {
		return fmt.Errorf("remove empty Windows task folder: %w", err)
	}
	return nil
}

func runWindowsTaskPowerShell(ctx context.Context, script string) ([]byte, error) {
	output, err := windowsServiceCommand(ctx, "powershell.exe", "-NoLogo", "-NoProfile", "-NonInteractive", "-Command", script).CombinedOutput()
	if len(output) > 64<<10 {
		return nil, fmt.Errorf("Windows Task Scheduler output exceeds size limit")
	}
	if err != nil {
		return nil, fmt.Errorf("PowerShell failed: %w: %s", err, strings.TrimSpace(string(output)))
	}
	return output, nil
}

func (folder windowsTaskFolder) splitPath(taskPath string) (string, string, error) {
	prefix := folder.path() + `\`
	if !strings.HasPrefix(taskPath, prefix) {
		return "", "", fmt.Errorf("unexpected Windows task path %q", taskPath)
	}
	name := strings.TrimPrefix(taskPath, prefix)
	if name == "" || strings.Contains(name, `\`) {
		return "", "", fmt.Errorf("unexpected Windows task path %q", taskPath)
	}
	return prefix, name, nil
}

func inspectWindowsProxyRuntime(ctx context.Context, executable string) componentStatus {
	status := componentStatus{ID: windowsProxyTaskPath, Manager: "task-scheduler"}
	port, err := loadWindowsProxyPort()
	if err != nil || port <= 0 || port > 65535 {
		status.Error = "proxy configuration is unavailable"
		return status
	}
	output, err := runWindowsNetstat(ctx)
	if err != nil {
		status.Error = "proxy listener inspection failed"
		return status
	}
	pid, err := parseWindowsListeningPID(output, port)
	if err != nil {
		status.Error = err.Error()
		return status
	}
	liveExecutable, err := windowsProcessExecutable(pid)
	if err != nil {
		status.Error = "proxy process inspection failed"
		return status
	}
	status.Running = true
	status.PID = int(pid)
	status.Listener = fmt.Sprintf("127.0.0.1:%d", port)
	status.LiveExecutable = liveExecutable
	if !sameServiceExecutable(liveExecutable, executable) {
		status.Error = "proxy listener executable differs from configured task"
		return status
	}
	if err := checkWindowsProxyHealth(ctx, status.Listener); err != nil {
		status.Error = "proxy health check failed"
		return status
	}
	status.Healthy = true
	return status
}

func parseWindowsListeningPID(output []byte, port int) (uint32, error) {
	wantAddress := fmt.Sprintf("127.0.0.1:%d", port)
	var found uint32
	for _, line := range strings.Split(string(output), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 5 || !strings.EqualFold(fields[0], "TCP") || !strings.EqualFold(fields[3], "LISTENING") || fields[1] != wantAddress {
			continue
		}
		pid, err := strconv.ParseUint(fields[4], 10, 32)
		if err != nil || pid == 0 {
			return 0, errWindowsProxyListenerPID
		}
		if found != 0 && found != uint32(pid) {
			return 0, errWindowsProxyListenerOwners
		}
		found = uint32(pid)
	}
	if found == 0 {
		return 0, errWindowsProxyListenerAbsent
	}
	return found, nil
}

func queryWindowsProcessExecutable(pid uint32) (string, error) {
	process, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return "", err
	}
	defer windows.CloseHandle(process)
	return windowsProcessImageFromHandle(process)
}

func windowsProcessImageFromHandle(process windows.Handle) (string, error) {
	buffer := make([]uint16, 32768)
	size := uint32(len(buffer))
	if err := windows.QueryFullProcessImageName(process, 0, &buffer[0], &size); err != nil {
		return "", err
	}
	if size == 0 || int(size) > len(buffer) {
		return "", fmt.Errorf("invalid process executable length")
	}
	return string(utf16.Decode(buffer[:size])), nil
}

func checkWindowsProxyHTTPHealth(ctx context.Context, address string) error {
	response, err := windowsProxyHealthResponse(ctx, address)
	if err == nil {
		response.Body.Close()
	}
	return err
}

func windowsProxyHealthResponse(ctx context.Context, address string) (*http.Response, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+address+"/health", http.NoBody)
	if err != nil {
		return nil, err
	}
	client := &http.Client{
		Timeout: 5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errors.New("proxy health redirect refused")
		},
	}
	response, err := client.Do(request)
	if err != nil {
		return nil, err
	}

	if response.StatusCode != http.StatusOK {
		response.Body.Close()
		return nil, fmt.Errorf("proxy health returned %s", response.Status)
	}
	return response, nil
}

func probeWindowsProxyHealth(ctx context.Context, address string) (bool, error) {
	response, err := windowsProxyHealthResponse(ctx, address)
	if err != nil {
		return false, err
	}
	defer response.Body.Close()
	body, err := httputil.ReadBody(response.Body)
	if err != nil {
		return false, err
	}
	var health struct {
		Status  string `json:"status"`
		Runtime struct {
			Completed uint64 `json:"completed_responses"`
		} `json:"codex_runtime_observability"`
	}
	if err := json.Unmarshal(body, &health); err != nil || health.Status != "ok" {
		return false, errors.New("proxy health response unhealthy or invalid")
	}
	return health.Runtime.Completed > 0, nil
}

func ensureAgent() {}

func installAgent(interval int) error {
	lifecycle, err := defaultWindowsServiceLifecycle("")
	if err != nil {
		return err
	}
	platform := lifecycle.Platform.(*windowsTaskServicePlatform)
	platform.refreshInterval = normaliseWindowsRefreshInterval(interval)
	ctx := context.Background()
	if err := platform.Preflight(ctx, lifecycle.Executable); err != nil {
		return err
	}
	return platform.InstallRefresh(ctx, lifecycle.Executable)
}

func uninstallAgent() error {
	lifecycle, err := defaultWindowsServiceLifecycle("")
	if err != nil {
		return err
	}
	return lifecycle.Platform.RemoveRefresh(context.Background())
}

func installProxyAgent() error {
	lifecycle, err := defaultWindowsServiceLifecycle("")
	if err != nil {
		return err
	}
	ctx := context.Background()
	if err := lifecycle.Platform.Preflight(ctx, lifecycle.Executable); err != nil {
		return err
	}
	return lifecycle.Platform.InstallProxy(ctx, lifecycle.Executable)
}

func uninstallProxyAgent() error {
	lifecycle, err := defaultWindowsServiceLifecycle("")
	if err != nil {
		return err
	}
	return lifecycle.Platform.RemoveProxy(context.Background())
}

func restartProxyAgent() (returnErr error) {
	lifecycle, err := defaultWindowsServiceLifecycle("")
	if err != nil {
		return err
	}
	lock, err := lifecycle.MutationLocker.Acquire()
	if err != nil {
		return err
	}
	defer func() { returnErr = errors.Join(returnErr, lock.Close()) }()
	return lifecycle.Platform.RestartProxy(context.Background())
}

func normaliseWindowsRefreshInterval(interval int) int {
	if interval <= 0 {
		return 1800
	}
	return interval
}
