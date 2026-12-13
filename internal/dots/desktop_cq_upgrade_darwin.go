package dots

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jacobcxdev/cq/internal/installstate"
)

// Avoid reading the entire staged binary on every idle check.
type darwinDesktopDigest struct {
	mu     sync.Mutex
	file   fileRevision
	digest string
}

func (d *darwinDesktopDigest) matches(path, expected string) (bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	info, err := os.Lstat(path)
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() {
		return false, errors.New("invalid staged Desktop executable")
	}
	current := revision(info)
	if current != d.file || d.digest == "" {
		digest, err := installstate.DigestFile(path)
		if err != nil {
			return false, err
		}
		d.file, d.digest = current, digest
	}
	return d.digest == expected, nil
}

var stagedDarwinDesktop darwinDesktopDigest

// ReconcileDarwinDesktopUpgrade only acts on an open app owned by the native
// broker. The operation lock protects settings until the old app has exited.
func (c Controller) ReconcileDarwinDesktopUpgrade(ctx context.Context, installedDigest string) error {
	if _, err := os.Lstat(filepath.Join(c.Root, "runtime", nativeSocketName)); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	lock, err := OperationLock(ctx, c.Root, time.Second)
	if err != nil {
		return err
	}
	closed, err := func() (bool, error) {
		defer lock.Close()
		s, err := c.settings()
		if err != nil {
			return false, err
		}
		if s.IntegrationMode != "native" || len(s.Dots) == 0 {
			return false, nil
		}
		launch, err := readDesktopLaunch(s)
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if launch.Archive != s.ASARSHA256 || !digestPattern.MatchString(launch.Revision) {
			return false, nil
		}
		if launch.Revision == s.CatalogueRevision() {
			current, err := stagedDarwinDesktop.matches(helperExecutable(s), installedDigest)
			if err != nil || current {
				return false, err
			}
		}
		owned := func() int { pid, _ := nativeProcessPID(ctx, s, 0); return pid }
		idle := func() bool {
			digest, err := installstate.DigestFile(c.Executable)
			return err == nil && digest == installedDigest && desktopIdle(ctx, s)
		}
		return closeIdleDarwinDesktop(ctx, owned, idle, func(ctx context.Context, pid int) (bool, error) {
			return quitDarwinDesktop(ctx, pid, nativeAppExecutable(s))
		})
	}()
	if err != nil || !closed {
		return err
	}

	// The installed launcher owns startup and its recovery watchdog, even if
	// another proxy upgrade retires this worker during launch.
	cmd := exec.Command(c.Executable, "codex", "desktop", "launch", "--root", c.Root)
	cmd.Env = setEnvironment(os.Environ(), "CQ_DOTS_CQ_PATH", c.Executable)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() {
		defer func() { _ = recover() }()
		_ = cmd.Wait()
	}()
	return nil
}

func closeIdleDarwinDesktop(ctx context.Context, owned func() int, idle func() bool, quit func(context.Context, int) (bool, error)) (bool, error) {
	pid := owned()
	if pid < 2 || !idle() || owned() != pid || ctx.Err() != nil {
		return false, nil
	}
	// After macOS accepts the graceful quit, finish observing the handoff
	// even if the next proxy update requests worker shutdown.
	quitCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	return quit(quitCtx, pid)
}

// NSRunningApplication targets a specific running instance. Never send a quit
// by bundle ID, launch a closed app, or escalate a refused quit to a signal.
const darwinDesktopQuitScript = `
ObjC.import("AppKit")
function run(args) {
  const app = $.NSRunningApplication.runningApplicationWithProcessIdentifier(Number(args[0]))
  if (!app || app.isNil() || app.isTerminated || ObjC.unwrap(app.executableURL.path) !== args[1]) return false
  return app.terminate
}`

func quitDarwinDesktop(ctx context.Context, pid int, executable string) (bool, error) {
	output, err := exec.CommandContext(ctx, "/usr/bin/osascript", "-l", "JavaScript", "-e", darwinDesktopQuitScript, "--", strconv.Itoa(pid), executable).Output()
	if err != nil || strings.TrimSpace(string(output)) != "true" {
		return false, err
	}
	// AppKit caches isTerminated until its run loop advances. Check process
	// existence directly (signal zero sends nothing) before relaunching.
	for {
		err := syscall.Kill(pid, 0)
		if errors.Is(err, syscall.ESRCH) {
			return true, nil
		}
		if err != nil {
			return false, err
		}
		if err := waitContext(ctx, 100*time.Millisecond); err != nil {
			return false, err
		}
	}
}
