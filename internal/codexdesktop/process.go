package codexdesktop

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/jacobcxdev/cq/internal/fsutil"
)

const (
	desktopRuntimeName       = "cq-desktop-runtime"
	legacyDesktopRuntimeName = "cq-dots-runtime"
	desktopRuntimeMarker     = "--" + desktopRuntimeName + "="
	legacyRuntimeMarker      = "--" + legacyDesktopRuntimeName + "="
)

func helperFileName(base string) string {
	if runtime.GOOS == "windows" {
		return base + ".exe"
	}
	return base
}

func helperExecutable(s *Settings) string {
	return filepath.Join(s.RuntimeRoot, helperFileName(desktopRuntimeName))
}

func legacyHelperExecutable(s *Settings) string {
	return filepath.Join(s.RuntimeRoot, helperFileName(legacyDesktopRuntimeName))
}

// Recognise both on-disk paths so a new controller can safely observe and stop
// an older installation while keeping its executable available for rollback.
func helperExecutableMatches(s *Settings, path string) bool {
	return dotsSamePath(path, helperExecutable(s)) || dotsSamePath(path, legacyHelperExecutable(s))
}

func isDesktopRuntimeMarker(arg string) bool {
	return strings.HasPrefix(arg, desktopRuntimeMarker) || strings.HasPrefix(arg, legacyRuntimeMarker)
}

func desktopRuntimeMarkerMatches(markers []string, root string) bool {
	return len(markers) == 1 && (markers[0] == desktopRuntimeMarker+root || markers[0] == legacyRuntimeMarker+root)
}

// RuntimeProcess is an owned process belonging to this installation.
type RuntimeProcess struct {
	PID  int
	Role string
}

var legacyRoles = map[string]string{
	"probe.py": "probe", "realtime_probe.py": "realtime",
	"room_coordination.py": "relay", "native_debug.py": "native-broker",
	"account_watch.py": "account-watch", "secondary_executors.py": "executors",
	"local_executor.py": "local-executor", "native_null_executor.py": "native-executor",
}

func helperRole(role string) bool {
	return slices.Contains([]string{"probe", "realtime", "relay", "native-broker", "account-watch", "executors", "local-executor", "native-executor", "desktop-recover"}, role)
}

type processOperations struct {
	list      func(context.Context) ([]int, error)
	arguments func(context.Context, int) (int, []string, error)
	cwd       func(context.Context, int) (string, error)
	signal    func(int) error
}

func defaultProcessOperations() processOperations {
	return processOperations{dotsProcessIDs, dotsProcessArguments, dotsProcessCWD, dotsTerminate}
}

func runtimeExecutableMatches(arguments []string, executable string) bool {
	if len(arguments) == 0 {
		return false
	}
	name := filepath.Base(arguments[0])
	if name != helperFileName(desktopRuntimeName) && name != helperFileName(legacyDesktopRuntimeName) && name != "ChatGPT" && name != "ChatGPT.exe" {
		return true
	}
	// The staged pathname can be replaced while the old mapped inode is alive.
	// Linux reports that old inode with this suffix; its original path is retained.
	executable = strings.TrimSuffix(executable, " (deleted)")
	expected, err := CanonicalPath(arguments[0])
	if err != nil {
		return false
	}
	actual, err := CanonicalPath(executable)
	return err == nil && expected == actual
}

func dotsSamePath(left, right string) bool {
	if runtime.GOOS == "windows" {
		return strings.EqualFold(filepath.Clean(left), filepath.Clean(right))
	}
	return left == right
}

func normalAppArguments(s *Settings, uid int, args []string) bool {
	if uid != os.Getuid() || len(args) == 0 || !dotsSamePath(args[0], nativeAppExecutable(s)) {
		return false
	}
	for _, arg := range args[1:] {
		// On Windows Chromium children reuse ChatGPT.exe and don't always
		// inherit --user-data-dir. Only the browser process owns the profile.
		if strings.HasPrefix(arg, "--user-data-dir") || (runtime.GOOS == "windows" && strings.HasPrefix(arg, "--type=")) {
			return false
		}
	}
	return true
}

// NormalAppRunning identifies the ordinary profile without attaching to it.
func NormalAppRunning(ctx context.Context, s *Settings) (bool, error) {
	return normalAppRunning(ctx, s, defaultProcessOperations())
}

func normalAppRunning(ctx context.Context, s *Settings, ops processOperations) (bool, error) {
	if s == nil {
		return false, errors.New("Dots settings unavailable")
	}
	pids, err := ops.list(ctx)
	if err != nil {
		return false, err
	}
	for _, pid := range pids {
		uid, args, err := ops.arguments(ctx, pid)
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		if err == nil && normalAppArguments(s, uid, args) {
			return true, nil
		}
	}
	return false, nil
}

func pythonExecutables(s *Settings) map[string]bool {
	configured := filepath.Join(s.RuntimeRoot, "venv", "bin", "python")
	values := map[string]bool{configured: true}
	resolved, err := filepath.EvalSymlinks(configured)
	if err != nil {
		return values
	}
	version := filepath.Dir(filepath.Dir(resolved))
	if filepath.Base(resolved) == "python3.14" && filepath.Base(filepath.Dir(resolved)) == "bin" && filepath.Base(version) == "3.14" && filepath.Base(filepath.Dir(version)) == "Versions" && filepath.Base(filepath.Dir(filepath.Dir(version))) == "Python.framework" {
		framework := filepath.Join(version, "Resources", "Python.app", "Contents", "MacOS", "Python")
		if info, err := os.Stat(framework); err == nil && info.Mode().IsRegular() {
			values[framework] = true
		}
	}
	return values
}

func runtimeRole(s *Settings, pid, uid int, args []string, cwd string, python map[string]bool) string {
	if uid != os.Getuid() || len(args) == 0 {
		return ""
	}
	root := s.RuntimeRoot
	if dotsSamePath(args[0], nativeAppExecutable(s)) {
		if s.IntegrationMode == "native" {
			data, err := readPrivate(filepath.Join(root, "native-debug.json"), root, true)
			var state struct {
				AppPID int `json:"app_pid"`
			}
			if err != nil || json.Unmarshal(data, &state) != nil || state.AppPID != pid || !normalAppArguments(s, uid, args) {
				return ""
			}
			var runtimeFlags, debugFlags []string
			for _, arg := range args[1:] {
				if isDesktopRuntimeMarker(arg) {
					runtimeFlags = append(runtimeFlags, arg)
				}
				if strings.HasPrefix(arg, "--remote-debugging-") {
					debugFlags = append(debugFlags, arg)
				}
			}
			if desktopRuntimeMarkerMatches(runtimeFlags, root) && nativeDebugFlagsMatch(debugFlags) {
				return "app"
			}
			return ""
		}
		var directories []string
		for _, arg := range args[1:] {
			if strings.HasPrefix(arg, "--user-data-dir=") {
				directories = append(directories, strings.TrimPrefix(arg, "--user-data-dir="))
			}
		}
		if len(directories) == 1 && directories[0] == filepath.Join(root, "user-data") {
			return "app"
		}
		return ""
	}
	if runtime.GOOS != "windows" && cwd != root {
		return ""
	}
	if helperExecutableMatches(s, args[0]) && len(args) >= 4 && args[1] == "__dots" && helperRole(args[2]) && args[2] != "desktop-recover" && args[3] == filepath.Dir(root) {
		return args[2]
	}
	if !python[args[0]] {
		return ""
	}
	rest := args[1:]
	if len(rest) > 0 && rest[0] == "-u" {
		rest = rest[1:]
	}
	if len(rest) == 0 {
		return ""
	}
	name := filepath.Base(rest[0])
	role := legacyRoles[name]
	if role == "" || (rest[0] != name && rest[0] != filepath.Join(root, name)) {
		return ""
	}
	info, err := os.Lstat(filepath.Join(root, name))
	if err != nil || !info.Mode().IsRegular() || !owned(info) {
		return ""
	}
	return role
}

// RuntimeProcesses lists exact owned app and helper identities, including legacy Python workers.
func RuntimeProcesses(ctx context.Context, s *Settings) ([]RuntimeProcess, error) {
	return runtimeProcesses(ctx, s, defaultProcessOperations())
}

func runtimeProcesses(ctx context.Context, s *Settings, ops processOperations) ([]RuntimeProcess, error) {
	if s == nil || !cleanAbsolute(s.RuntimeRoot) {
		return nil, errors.New("Dots runtime unavailable")
	}
	if err := ValidateRuntimePaths(s.RuntimeRoot); err != nil {
		return nil, err
	}
	pids, err := ops.list(ctx)
	if err != nil {
		return nil, err
	}
	python := pythonExecutables(s)
	rows := make([]RuntimeProcess, 0)
	app := nativeAppExecutable(s)
	for _, pid := range pids {
		uid, args, err := ops.arguments(ctx, pid)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err != nil || uid != os.Getuid() || len(args) == 0 {
			continue
		}
		if !dotsSamePath(args[0], app) && !helperExecutableMatches(s, args[0]) && !python[args[0]] {
			continue
		}
		cwd := ""
		if !dotsSamePath(args[0], app) && runtime.GOOS != "windows" {
			cwd, err = ops.cwd(ctx, pid)
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if err != nil {
				continue
			}
		}
		if role := runtimeRole(s, pid, uid, args, cwd, python); role != "" {
			rows = append(rows, RuntimeProcess{pid, role})
		}
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].PID < rows[j].PID })
	return rows, nil
}

var errNormalDesktopRunning = errors.New("Quit the normal desktop app before stopping Dots; CQ will not interrupt its tasks")
var errReplaceDotsHelper = errors.New("could not replace the existing Windows Dots helper")

// StopRuntime refuses to interrupt any ordinary app and never escalates beyond SIGTERM.
func StopRuntime(ctx context.Context, s *Settings, preserveWatcher bool) error {
	ops := defaultProcessOperations()
	ops.signal = func(pid int) error { return dotsTerminateForSettings(s, pid) }
	return stopRuntime(ctx, s, preserveWatcher, ops)
}

func stopRuntime(ctx context.Context, s *Settings, preserveWatcher bool, ops processOperations) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	checkApp := func() error {
		running, err := normalAppRunning(ctx, s, ops)
		if err != nil {
			return err
		}
		if running {
			return errNormalDesktopRunning
		}
		return nil
	}
	if err := checkApp(); err != nil {
		return err
	}
	rows, err := runtimeProcesses(ctx, s, ops)
	if err != nil {
		return err
	}
	// An isolated app must finish exiting before its pipe broker can be stopped.
	for _, appPhase := range []bool{true, false} {
		for _, row := range rows {
			if (row.Role == "app") != appPhase || preserveWatcher && row.Role == "account-watch" {
				continue
			}
			if err := checkApp(); err != nil {
				return err
			}
			current, err := runtimeProcesses(ctx, s, ops)
			if err != nil {
				return err
			}
			if !slices.Contains(current, row) {
				continue
			}
			if err := ops.signal(row.PID); err != nil && !errors.Is(err, os.ErrProcessDone) {
				return fmt.Errorf("Could not stop owned Dots helper: %w", err)
			}
		}
		for {
			current, err := runtimeProcesses(ctx, s, ops)
			if err != nil {
				return err
			}
			remaining := false
			for _, row := range current {
				if (row.Role == "app") == appPhase && !(preserveWatcher && row.Role == "account-watch") {
					remaining = true
				}
			}
			if !remaining {
				break
			}
			if err := waitContext(ctx, 100*time.Millisecond); err != nil {
				return errors.New("Dots processes have not stopped; no forced termination attempted")
			}
		}
	}
	return nil
}

// StageExecutable reuses an identical private helper or atomically installs new bytes.
func StageExecutable(source, runtimeRoot string) (string, error) {
	if !cleanAbsolute(source) || !cleanAbsolute(runtimeRoot) {
		return "", errors.New("Dots executable paths must be absolute")
	}
	if err := privateDirectory(runtimeRoot); err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(source)
	if err != nil {
		return "", err
	}
	inputFS := fsutil.OSFileSystem{}
	input, err := inputFS.OpenNoFollow(resolved)
	if err != nil {
		return "", err
	}
	defer input.Close()
	before, err := input.Stat()
	if err != nil {
		return "", err
	}
	if runtime.GOOS == "windows" {
		// The MSI can install cq.exe with Administrators as its owner.
		if filepath.Ext(resolved) != ".exe" || fsutil.ValidateRetainedExternalImportFile(inputFS, before) != nil {
			return "", errors.New("Dots executable source must have a trusted owner and no untrusted writers")
		}
	} else if !before.Mode().IsRegular() || before.Mode().Perm()&0o111 == 0 || before.Mode().Perm()&0o022 != 0 {
		return "", errors.New("Dots executable source must be a regular executable without shared writes")
	}
	name := helperFileName(desktopRuntimeName)
	destination := filepath.Join(runtimeRoot, name)
	fs, err := dotsFileSystem(destination)
	if err != nil {
		return "", err
	}
	directory, err := fs.OpenSecureDirectory(runtimeRoot)
	if err != nil {
		return "", err
	}
	defer directory.Close()
	parent, err := directory.Stat()
	if err != nil {
		return "", err
	}
	existing, err := fs.Lstat(destination)
	if err == nil {
		if runtime.GOOS == "windows" {
			if err := windowsValidatePrivateFile(destination); err != nil {
				return "", errors.New("Staged Dots executable must be an owned private regular file")
			}
		} else if !existing.Mode().IsRegular() || !owned(existing) || existing.Mode().Perm() != 0o700 {
			return "", errors.New("Staged Dots executable must be owned and mode 0700")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", err
	}
	temporary := "." + name + "-" + hex.EncodeToString(random[:])
	output, err := directory.CreateExclusive(temporary, 0o700)
	if err != nil {
		return "", err
	}
	defer directory.Remove(temporary)
	var copyTo io.Writer = output
	digest := sha256.New()
	compareExisting := existing != nil && existing.Size() == before.Size()
	if compareExisting {
		copyTo = io.MultiWriter(output, digest)
	}
	if _, err = io.Copy(copyTo, input); err != nil {
		output.Close()
		return "", err
	}
	after, err := input.Stat()
	if err != nil {
		output.Close()
		return "", err
	}
	if revision(before) != revision(after) {
		output.Close()
		return "", errors.New("Dots executable changed during staging")
	}
	if compareExisting {
		matches, err := stagedExecutableMatches(fs, directory, destination, existing, digest.Sum(nil))
		if err != nil {
			return "", errors.Join(err, output.Close())
		}
		if matches {
			if err := output.Close(); err != nil {
				return "", err
			}
			return destination, nil
		}
	}
	if err = output.Sync(); err != nil {
		output.Close()
		return "", err
	}
	info, err := output.(fsutil.DurableFileInspector).Stat()
	if err != nil {
		output.Close()
		return "", err
	}
	identity, ok := fs.FileIdentity(info)
	if !ok {
		output.Close()
		return "", fsutil.ErrSecureCapabilityUnavailable
	}
	if err = output.Close(); err != nil {
		return "", err
	}
	if runtime.GOOS == "windows" {
		current, err := fs.Lstat(runtimeRoot)
		parentIdentity, parentOK := fs.FileIdentity(parent)
		currentIdentity, currentOK := fs.FileIdentity(current)
		if err != nil || !parentOK || !currentOK || parentIdentity != currentIdentity {
			return "", errors.New("Dots runtime directory changed during staging")
		}
	} else {
		current, err := os.Lstat(runtimeRoot)
		if err != nil || !os.SameFile(parent, current) {
			return "", errors.New("Dots runtime directory changed during staging")
		}
	}
	if err = directory.(fsutil.IdentityBoundRenamer).RenameChecked(temporary, name, identity); err != nil {
		if runtime.GOOS == "windows" && existing != nil && !errors.Is(err, fsutil.ErrCommitIndeterminate) {
			return "", fmt.Errorf("%w: %w", errReplaceDotsHelper, err)
		}
		return "", err
	}
	if err = directory.Sync(); err != nil {
		return "", err
	}
	return destination, nil
}

func stagedExecutableMatches(fsys fsutil.OSFileSystem, directory fsutil.SecureDirectory, destination string, expected os.FileInfo, sourceDigest []byte) (bool, error) {
	staged, err := directory.OpenNoFollow(filepath.Base(destination))
	if err != nil {
		return false, err
	}
	defer staged.Close()
	info, err := staged.Stat()
	if err != nil {
		return false, err
	}
	if revision(info) != revision(expected) {
		return false, errors.New("Staged Dots executable changed during comparison")
	}
	digest := sha256.New()
	read, err := io.Copy(digest, io.LimitReader(staged, expected.Size()+1))
	if err != nil {
		return false, err
	}
	current, err := fsys.Lstat(destination)
	if err != nil {
		return false, err
	}
	if read != expected.Size() || revision(current) != revision(expected) {
		return false, errors.New("Staged Dots executable changed during comparison")
	}
	return bytes.Equal(digest.Sum(nil), sourceDigest), nil
}
