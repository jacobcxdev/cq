//go:build windows

package codexdesktop

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/winpackage"
	"golang.org/x/sys/windows"
)

func TestWindowsNativeSpawnChild(t *testing.T) {
	if os.Getenv("CQ_WINDOWS_NATIVE_SPAWN_FIXTURE") != "1" {
		return
	}
	var handles []string
	for _, arg := range os.Args {
		if strings.HasPrefix(arg, "--remote-debugging-io-pipes=") {
			handles = strings.Split(strings.TrimPrefix(arg, "--remote-debugging-io-pipes="), ",")
		}
	}
	if len(handles) != 2 {
		os.Exit(90)
	}
	readHandle, readErr := strconv.ParseUint(handles[0], 10, 64)
	writeHandle, writeErr := strconv.ParseUint(handles[1], 10, 64)
	if readErr != nil || writeErr != nil {
		os.Exit(91)
	}
	input := os.NewFile(uintptr(readHandle), "cdp-input")
	output := os.NewFile(uintptr(writeHandle), "cdp-output")
	defer input.Close()
	defer output.Close()
	data, err := io.ReadAll(io.LimitReader(input, 4096))
	if err != nil {
		os.Exit(92)
	}
	report := map[string]any{"pid": os.Getpid(), "payload": string(data), "args": os.Args, "value": os.Getenv("CQ_WINDOWS_NATIVE_SPAWN_VALUE")}
	if json.NewEncoder(output).Encode(report) != nil {
		os.Exit(93)
	}
	os.Exit(23)
}

func TestWindowsNativeSpawnInheritedPipesAndArguments(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	childRead, parentWrite, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer childRead.Close()
	defer parentWrite.Close()
	parentRead, childWrite, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer parentRead.Close()
	defer childWrite.Close()
	args := []string{"-test.run=^TestWindowsNativeSpawnChild$", "--", "literal space", "$(not-a-command)"}
	env := []string{"CQ_WINDOWS_NATIVE_SPAWN_FIXTURE=1", "CQ_WINDOWS_NATIVE_SPAWN_VALUE=literal value = yes"}
	app, err := startNativeApp(executable, args, env, childRead, childWrite)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = app.Kill(); _, _ = app.Wait() }()
	_ = childRead.Close()
	_ = childWrite.Close()
	payload := "private CDP payload\x00with literal data"
	if _, err := io.WriteString(parentWrite, payload); err != nil {
		t.Fatal(err)
	}
	_ = parentWrite.Close()
	var report struct {
		PID     int      `json:"pid"`
		Payload string   `json:"payload"`
		Args    []string `json:"args"`
		Value   string   `json:"value"`
	}
	read := make(chan error, 1)
	go func() {
		defer func() {
			if recover() != nil {
				read <- io.ErrUnexpectedEOF
			}
		}()
		read <- json.NewDecoder(io.LimitReader(parentRead, 8192)).Decode(&report)
	}()
	select {
	case err := <-read:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		_ = app.Kill()
		t.Fatal("Windows native child did not reply")
	}
	if report.PID != app.Pid || report.Payload != payload || report.Value != "literal value = yes" || !strings.Contains(strings.Join(report.Args, "|"), "literal space|$(not-a-command)") {
		t.Fatalf("Windows native spawn changed process contract: %#v", report)
	}
	if !bytes.Contains([]byte(strings.Join(report.Args, "\n")), []byte("--remote-debugging-pipe")) || !nativeDebugFlagsMatch(report.Args[len(report.Args)-2:]) {
		t.Fatal("Windows launch omitted Electron's pipe gate or Chromium's handle switch")
	}
	state, err := app.Wait()
	if err != nil || state.ExitCode() != 23 {
		t.Fatalf("Windows native spawn exit: %v %v", state, err)
	}
}

func TestWindowsNativeSpawnRejectsDebugFlagAndMissingExecutable(t *testing.T) {
	input, output, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	defer output.Close()
	for _, tc := range []struct {
		executable string
		args       []string
	}{
		{filepath.Join(t.TempDir(), "missing.exe"), nil},
		{os.Args[0], []string{"--remote-debugging-port=1"}},
		{os.Args[0], []string{"--remote-debugging-io-pipes=1,2"}},
	} {
		app, err := startNativeApp(tc.executable, tc.args, nil, input, output)
		if app != nil {
			_ = app.Kill()
			_, _ = app.Wait()
			t.Fatal("invalid Windows native spawn created a process")
		}
		if err == nil {
			t.Fatal("invalid Windows native spawn accepted")
		}
	}
}

func TestWindowsPackagedSpawnRejectedUnpackagedImage(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	null, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer null.Close()
	var pipes [2]windows.Handle
	process := windows.CurrentProcess()
	for i := range pipes {
		if err := windows.DuplicateHandle(process, windows.Handle(null.Fd()), process, &pipes[i], 0, true, windows.DUPLICATE_SAME_ACCESS); err != nil {
			t.Fatal(err)
		}
		defer windows.CloseHandle(pipes[i])
	}
	app, err := startWindowsPackagedApp(executable, "OpenAI.Codex_1.2.3.4_x64__2p2nqsd0c76g0", []string{executable}, os.Environ(), [3]*os.File{null, null, null}, pipes[0], pipes[1])
	if app != nil {
		_ = app.Kill()
		_, _ = app.Wait()
		t.Fatal("unpackaged executable was resumed")
	}
	if !errors.Is(err, windows.APPMODEL_ERROR_NO_PACKAGE) {
		t.Fatalf("unexpected unpackaged launch error: %v", err)
	}
}

// This opt-in test uses an isolated profile and requires an idle registered app.
func TestWindowsNativePipeInstalledApp(t *testing.T) {
	if os.Getenv("CQ_DOTS_WINDOWS_PIPE_ACCEPTANCE") != "1" {
		t.Skip("set CQ_DOTS_WINDOWS_PIPE_ACCEPTANCE=1 and CQ_DOTS_WINDOWS_PACKAGE for installed Desktop qualification")
	}
	root := os.Getenv("CQ_DOTS_WINDOWS_PACKAGE")
	if !filepath.IsAbs(root) {
		t.Fatal("CQ_DOTS_WINDOWS_PACKAGE must name the registered package root")
	}
	pin, executable, err := QualifyWindowsApp(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := CheckWindowsApp(&pin); err != nil {
		t.Fatal(err)
	}
	pids, err := dotsProcessIDs(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, pid := range pids {
		_, args, err := dotsProcessArguments(context.Background(), pid)
		if err == nil && len(args) > 0 && strings.EqualFold(args[0], executable) {
			t.Fatal("official Desktop is already running in this session")
		}
	}
	testWindowsNativePackagedPipe(t, pin, executable)
}

// This opt-in probe uses separate, empty Desktop and Codex directories and
// blocks outbound traffic through Chromium. It never attaches to the live app.
func TestWindowsNativePipeIsolatedRegisteredPackage(t *testing.T) {
	if os.Getenv("CQ_DOTS_WINDOWS_ISOLATED_PACKAGE") != "1" {
		t.Skip("set CQ_DOTS_WINDOWS_ISOLATED_PACKAGE=1 for isolated signed-package qualification")
	}
	pin, executable, err := ResolveRegisteredWindowsApp()
	if err != nil {
		t.Fatal(err)
	}
	testWindowsNativePackagedPipe(t, pin, executable)
}

func testWindowsNativePackagedPipe(t *testing.T, pin Settings, executable string) {
	t.Helper()
	isolated := t.TempDir()
	codexHome := filepath.Join(isolated, "codex-home")
	userData := filepath.Join(isolated, "electron-data")
	for _, path := range []string{codexHome, userData} {
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	childRead, parentWrite, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer childRead.Close()
	defer parentWrite.Close()
	parentRead, childWrite, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer parentRead.Close()
	defer childWrite.Close()
	env := setEnvironment(os.Environ(), "CODEX_HOME", codexHome)
	env = setEnvironment(env, "CODEX_ELECTRON_USER_DATA_PATH", userData)
	env = setEnvironment(env, "CODEX_SPARKLE_ENABLED", "false")
	app, err := startNativeApp(executable, []string{"--user-data-dir=" + userData, "--cq-desktop-runtime=" + isolated, "--disable-background-networking", "--proxy-server=http://127.0.0.1:1"}, env, childRead, childWrite)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = app.Kill(); _, _ = app.Wait() }()
	process, err := windowsOwnedProcess(app.Pid, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(process)
	if err := winpackage.CheckCodexProcessPackage(process, filepath.Base(pin.AppPath)); err != nil {
		t.Fatalf("official Windows Desktop lost Store package identity: %v", err)
	}
	_ = childRead.Close()
	_ = childWrite.Close()
	pipe := newNativePipe(parentRead, parentWrite)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	if _, err := pipe.call(ctx, "Browser.getVersion", nil, ""); err != nil {
		t.Fatalf("official Windows Desktop CDP pipe did not answer: %v", err)
	}
	parent, err := dotsParentPID(ctx, app.Pid)
	if err != nil || parent != os.Getpid() {
		t.Fatalf("official Windows Desktop was not started as a child of the broker: %d, %v", parent, err)
	}
	_, runningArgs, err := dotsProcessArguments(ctx, app.Pid)
	if err != nil || len(runningArgs) < 3 || !strings.EqualFold(runningArgs[0], executable) || !slices.Contains(runningArgs, "--cq-desktop-runtime="+isolated) || !nativeDebugFlagsMatch(runningArgs[len(runningArgs)-2:]) {
		t.Fatalf("official Windows Desktop CDP process identity unavailable: %v", err)
	}
	for {
		result, err := pipe.call(ctx, "Target.getTargets", nil, "")
		if err != nil {
			t.Fatalf("official Windows Desktop renderer target unavailable: %v", err)
		}
		infos, _ := result["targetInfos"].([]any)
		for _, value := range infos {
			info, _ := value.(map[string]any)
			if info["type"] == "page" && nativeRendererURL(info["url"]) {
				t.Log("official Windows Desktop CDP pipe and renderer target verified")
				return
			}
		}
		if ctx.Err() != nil {
			t.Fatal("official Windows Desktop did not expose its renderer target")
		}
		select {
		case <-ctx.Done():
			t.Fatal("official Windows Desktop did not expose its renderer target")
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// A command larger than the anonymous pipe buffer stays in flight until the
// reader drains it. Cancelling its caller must neither send EOF to the app nor
// allow another frame to interrupt the write.
func TestWindowsNativePipeCancelledWriteKeepsAppConnected(t *testing.T) {
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	defer reader.Close()
	in, out, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	p := newNativePipe(in, writer)
	defer func() { out.Close(); <-p.done; in.Close() }()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	frame := append(bytes.Repeat([]byte("x"), nativeMaxRequest-1), 0)
	done := make(chan error, 1)
	go func() {
		defer func() {
			if recover() != nil {
				done <- os.ErrInvalid
			}
		}()
		done <- p.writeCommand(ctx, frame)
	}()
	got := make([]byte, len(frame))
	if _, err := io.ReadFull(reader, got[:1]); err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled command returned %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cancellation waited for the app to drain the pipe")
	}
	wait, stop := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer stop()
	if err := p.writeCommand(wait, []byte("expired\x00")); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("waiting command returned %v", err)
	}
	if _, err := io.ReadFull(reader, got[1:]); err != nil || !bytes.Equal(got, frame) {
		t.Fatalf("interrupted original frame: %v", err)
	}
	next := []byte("next\x00")
	if err := p.writeCommand(t.Context(), next); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(reader, got[:len(next)]); err != nil || !bytes.Equal(got[:len(next)], next) {
		t.Fatalf("lost or interleaved next frame: %v", err)
	}
}
