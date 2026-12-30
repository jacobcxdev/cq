//go:build windows

package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestWindowsMSIWaitForExecutable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cq.exe")
	if err := waitWindowsMSIExecutable(t.Context(), path); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("predecessor"), 0o600); err != nil {
		t.Fatal(err)
	}
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	err = waitWindowsMSIExecutable(ctx, path)
	if closeErr := file.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
		t.Fatalf("open predecessor: %v", err)
	}
	if err := waitWindowsMSIExecutable(t.Context(), path); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "predecessor" {
		t.Fatalf("probe modified predecessor: %v", err)
	}
}

func TestWindowsMSIScheduledProxyHandoff(t *testing.T) {
	for _, tc := range []string{"running", "replaced", "stop failed"} {
		t.Run(tc, func(t *testing.T) {
			ctx := t.Context()
			platform, runner := newWindowsTaskServiceHarness(t)
			if err := platform.InstallProxy(ctx, platform.executable); err != nil {
				t.Fatal(err)
			}
			pid := int(runner.proxyPID)
			stop := []string{"/End", "/TN", windowsProxyTaskPath}
			switch tc {
			case "replaced":
				// Task Scheduler and the listener agree on a healthy replacement.
				runner.proxyPID++
				runner.enginePIDs[windowsProxyTaskPath] = []uint32{runner.proxyPID}
			}
			platform.inspectProxy = func(context.Context, string) componentStatus {
				t.Fatal("paused proxy cannot serve health probes")
				return componentStatus{}
			}
			stopped := false
			err := platform.stopMSIProxy(ctx, pid, func() error {
				stopped = true
				if tc == "stop failed" {
					return errors.New("task busy")
				}
				runner.running[windowsProxyTaskPath] = false
				delete(runner.enginePIDs, windowsProxyTaskPath)
				return nil
			})
			if (err == nil) != (tc == "running") {
				t.Fatalf("stop: %v", err)
			}
			if hasWindowsTaskCall(runner.calls, stop) || stopped != (tc != "replaced") ||
				runner.running[windowsProxyTaskPath] != (tc != "running") ||
				runner.tasks[windowsProxyTaskPath] == nil {
				t.Fatalf("unexpected handoff: %v", runner.calls)
			}
		})
	}
}

func TestWindowsMSIProxyProcessChecksLiveListenerAndImage(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		if request.URL.Path != "/health" {
			http.NotFound(response, request)
			return
		}
		response.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	originalPort := loadWindowsProxyPort
	defer func() { loadWindowsProxyPort = originalPort }()
	loadWindowsProxyPort = func() (int, error) {
		return server.Listener.Addr().(*net.TCPAddr).Port, nil
	}

	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	pid := windows.GetCurrentProcessId()
	handle, err := openWindowsMSIProxyProcess(ctx, pid, executable)
	if err != nil {
		t.Fatal(err)
	}
	windows.CloseHandle(handle)

	foreignImage := filepath.Join(filepath.Dir(executable), "foreign-cq.exe")
	if handle, err := openWindowsMSIProxyProcess(ctx, pid, foreignImage); err == nil {
		windows.CloseHandle(handle)
		t.Fatal("accepted the correct listener PID with a different installed image")
	}
	server.Close()
	if handle, err := openWindowsMSIProxyProcess(ctx, pid, executable); err == nil {
		windows.CloseHandle(handle)
		t.Fatal("accepted a former listener after its port closed")
	}
}

// Use a subprocess so a general CLI parse error cannot exit the test runner.
func TestWindowsMSIProxyDispatchPrecedesCLIParsing(t *testing.T) {
	if os.Getenv("CQ_MSI_PROXY_DISPATCH_TEST") == "1" {
		windowsMSIProxyHook = func(args []string) error {
			if len(args) != 2 || args[0] != "prepare" || args[1] != "{D790DD2F-9076-4771-B711-41D2B0BC43DD}" {
				return fmt.Errorf("unexpected installer arguments: %v", args)
			}
			fmt.Println("MSI proxy hook dispatched")
			return nil
		}
		os.Args = []string{os.Args[0], "__msi-proxy", "prepare", "{D790DD2F-9076-4771-B711-41D2B0BC43DD}"}
		main()
		return
	}

	t.Setenv("CQ_MSI_PROXY_DISPATCH_TEST", "1")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestWindowsMSIProxyDispatchPrecedesCLIParsing$")
	output, err := command.CombinedOutput()
	if err != nil || !strings.Contains(string(output), "MSI proxy hook dispatched") {
		t.Fatalf("installer helper dispatch: %v\n%s", err, output)
	}
}
