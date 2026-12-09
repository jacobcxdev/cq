//go:build windows

package main

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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
