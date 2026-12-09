//go:build windows

package main

import (
	"context"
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
