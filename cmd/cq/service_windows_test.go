//go:build windows

package main

import (
	"context"
	"crypto/rand"
	"encoding/xml"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/userdirs"
)

func TestWindowsServiceCurrentSIDUsesProcessToken(t *testing.T) {
	sid, err := currentWindowsServiceSID()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(sid, "S-") {
		t.Fatalf("SID = %q", sid)
	}
}

func TestWindowsServiceLifecycleBindsTaskContract(t *testing.T) {
	root := t.TempDir()
	executable := filepath.Join(root, "cq.exe")
	if err := os.WriteFile(executable, []byte("cq"), 0o700); err != nil {
		t.Fatal(err)
	}
	roots := userdirs.Roots{State: filepath.Join(root, "state")}
	lifecycle := newWindowsServiceLifecycle(
		executable,
		testWindowsSID,
		roots,
		func(context.Context, ...string) ([]byte, error) { return nil, nil },
		func(context.Context, string) (windowsTaskRuntimeState, error) { return windowsTaskRuntimeState{}, nil },
		func(context.Context, string) componentStatus { return componentStatus{} },
	)
	platform, ok := lifecycle.Platform.(*windowsTaskServicePlatform)
	if !ok {
		t.Fatalf("platform = %T", lifecycle.Platform)
	}
	if platform.sid != testWindowsSID || platform.executable != executable || platform.temporaryRoot != filepath.Join(roots.State, "task-xml") {
		t.Fatalf("platform = %#v", platform)
	}
}

func TestWindowsTaskFolderSecurityLifecycleNative(t *testing.T) {
	if os.Getenv("CQ_NATIVE_WINDOWS_SCHEDULER_TEST") != "1" {
		t.Skip("set CQ_NATIVE_WINDOWS_SCHEDULER_TEST=1 to exercise the native scheduler")
	}
	ctx := context.Background()
	folder := windowsTaskFolder("cq-test-" + rand.Text())
	before, err := folder.query(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if before.Exists {
		t.Fatal("refusing to replace existing test folder")
	}
	sid, err := currentWindowsServiceSID()
	if err != nil {
		t.Fatal(err)
	}
	if err := folder.create(ctx, windowsTaskSecurityDescriptor(sid)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := folder.removeIfEmpty(context.Background()); err != nil {
			t.Errorf("cleanup task folder: %v", err)
		}
	})
	created, err := folder.query(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !created.Exists || !validWindowsTaskSecurityDescriptor(created.SecurityDescriptor, sid, true) {
		t.Fatalf("created folder state = %#v", created)
	}
	if err := folder.removeIfEmpty(ctx); err != nil {
		t.Fatal(err)
	}
	after, err := folder.query(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if after.Exists {
		t.Fatalf("task folder remains = %#v", after)
	}
}

func TestWindowsTaskAbsenceUsesStructuredCodesNative(t *testing.T) {
	if os.Getenv("CQ_NATIVE_WINDOWS_SCHEDULER_TEST") != "1" {
		t.Skip("set CQ_NATIVE_WINDOWS_SCHEDULER_TEST=1 to exercise the native scheduler")
	}
	const missingTask = `\cq\CQ-ReadOnly-Absence-Probe`
	_, err := installedWindowsTasks.run(context.Background(), "/Query", "/TN", missingTask, "/XML", "/HResult")
	if !isWindowsTaskNotFound(err) {
		t.Fatalf("query missing task error = %v", err)
	}
	_, err = installedWindowsTasks.queryTask(context.Background(), missingTask)
	if !isWindowsTaskNotFound(err) {
		t.Fatalf("inspect missing task error = %v", err)
	}
}

func TestNormaliseWindowsHRESULT(t *testing.T) {
	tests := []struct {
		name    string
		value   int64
		want    uint32
		wantErr bool
	}{
		{name: "success", value: 0, want: 0},
		{name: "signed file not found", value: -2147024894, want: 0x80070002},
		{name: "unsigned maximum", value: 1<<32 - 1, want: 0xffffffff},
		{name: "below signed minimum", value: -1<<31 - 1, wantErr: true},
		{name: "above unsigned maximum", value: 1 << 32, wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := normaliseWindowsHRESULT(test.value)
			if (err != nil) != test.wantErr {
				t.Fatalf("normaliseWindowsHRESULT(%d) error = %v", test.value, err)
			}
			if got != test.want {
				t.Fatalf("normaliseWindowsHRESULT(%d) = %#x, want %#x", test.value, got, test.want)
			}
		})
	}
}

func TestWindowsTaskRuntimeStateNative(t *testing.T) {
	if os.Getenv("CQ_NATIVE_WINDOWS_SCHEDULER_TEST") != "1" {
		t.Skip("set CQ_NATIVE_WINDOWS_SCHEDULER_TEST=1 to exercise the native scheduler")
	}
	ctx := context.Background()
	folder := windowsTaskFolder("cq-test-" + rand.Text())
	before, err := folder.query(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if before.Exists {
		t.Fatal("refusing to replace existing test folder")
	}
	sid, err := currentWindowsServiceSID()
	if err != nil {
		t.Fatal(err)
	}
	if err := folder.create(ctx, windowsTaskSecurityDescriptor(sid)); err != nil {
		t.Fatal(err)
	}
	taskPath := folder.path() + `\Proxy`
	t.Cleanup(func() {
		_, _ = folder.run(context.Background(), "/End", "/TN", taskPath)
		_, _ = folder.run(context.Background(), "/Delete", "/TN", taskPath, "/F")
		if err := folder.removeIfEmpty(context.Background()); err != nil {
			t.Errorf("cleanup task folder: %v", err)
		}
	})
	data, err := renderWindowsTaskDefinition(windowsProxyTask, sid, `C:\Windows\System32\WindowsPowerShell\v1.0\powershell.exe`, 1800)
	if err != nil {
		t.Fatal(err)
	}
	definition, err := parseWindowsTaskDefinition(data)
	if err != nil {
		t.Fatal(err)
	}
	definition.RegistrationInfo.URI = taskPath
	definition.Triggers.LogonTrigger.Enabled = new(bool)
	definition.Actions.Exec.Arguments = "-NoProfile -NonInteractive -WindowStyle Hidden -Command Start-Sleep -Seconds 60"
	definition.Actions.Exec.WorkingDirectory = `C:\Windows\System32\WindowsPowerShell\v1.0`
	data, err = xml.MarshalIndent(definition, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	data = append([]byte(xml.Header), append(data, '\n')...)
	path, cleanup, err := writeTemporaryWindowsTaskXML(t.TempDir(), data)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if _, err := folder.run(ctx, "/Create", "/TN", taskPath, "/XML", path, "/F"); err != nil {
		t.Fatal(err)
	}
	if _, err := folder.run(ctx, "/Run", "/TN", taskPath); err != nil {
		t.Fatal(err)
	}
	var state windowsTaskRuntimeState
	for attempt := 0; attempt < 20; attempt++ {
		state, err = folder.queryTask(ctx, taskPath)
		if err == nil && state.Running && len(state.EnginePIDs) == 1 && state.EnginePIDs[0] != 0 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	if !state.Running || len(state.EnginePIDs) != 1 || state.EnginePIDs[0] == 0 || !validWindowsTaskSecurityDescriptor(state.SecurityDescriptor, sid, false) {
		t.Fatalf("runtime state = %#v", state)
	}
	executable, err := queryWindowsProcessExecutable(state.EnginePIDs[0])
	if err != nil {
		t.Fatal(err)
	}
	if !equalWindowsPath(executable, definition.Actions.Exec.Command) {
		t.Fatalf("EnginePID executable = %q, want %q", executable, definition.Actions.Exec.Command)
	}
	pid := int(state.EnginePIDs[0])
	if err := folder.stopMSIProxyInstance(ctx, os.Getpid()); err == nil {
		t.Fatal("accepted a different PID for the running proxy task")
	}
	if err := folder.stopMSIProxyInstance(ctx, pid); err != nil {
		t.Fatalf("stop original instance after rejected mismatch: %v", err)
	}
	platform := windowsTaskServicePlatform{queryState: folder.queryTask}
	if err := platform.waitTaskStopped(ctx, taskPath); err != nil {
		t.Fatal(err)
	}
	if state, err := folder.queryTask(ctx, taskPath); err != nil || state.Queued || state.Running {
		t.Fatalf("proxy restarted or queued after instance stop: %#v, %v", state, err)
	}
}

func TestWindowsServiceRuntimeInspectionRequiresMatchingListenerProcessAndHealth(t *testing.T) {
	oldPort := loadWindowsProxyPort
	oldNetstat := runWindowsNetstat
	oldExecutable := windowsProcessExecutable
	oldHealth := checkWindowsProxyHealth
	t.Cleanup(func() {
		loadWindowsProxyPort = oldPort
		runWindowsNetstat = oldNetstat
		windowsProcessExecutable = oldExecutable
		checkWindowsProxyHealth = oldHealth
	})
	loadWindowsProxyPort = func() (int, error) { return 19280, nil }
	runWindowsNetstat = func(context.Context) ([]byte, error) {
		return []byte("  TCP    127.0.0.1:19280    0.0.0.0:0    LISTENING    4120\r\n"), nil
	}
	windowsProcessExecutable = func(pid uint32) (string, error) {
		if pid != 4120 {
			t.Fatalf("PID = %d", pid)
		}
		return `C:\Program Files\cq\cq.exe`, nil
	}
	checkWindowsProxyHealth = func(_ context.Context, address string) error {
		if address != "127.0.0.1:19280" {
			t.Fatalf("address = %q", address)
		}
		return nil
	}

	status := inspectWindowsProxyRuntime(context.Background(), `C:\Program Files\cq\cq.exe`)
	if !status.Running || !status.Healthy || status.PID != 4120 || status.Listener != "127.0.0.1:19280" || status.LiveExecutable != `C:\Program Files\cq\cq.exe` {
		t.Fatalf("status = %#v", status)
	}
	windowsProcessExecutable = func(uint32) (string, error) { return `C:\Other\cq.exe`, nil }
	status = inspectWindowsProxyRuntime(context.Background(), `C:\Program Files\cq\cq.exe`)
	if status.Healthy || status.Error == "" {
		t.Fatalf("mismatched status = %#v", status)
	}
	windowsProcessExecutable = func(uint32) (string, error) { return `C:\Program Files\cq\cq.exe`, nil }
	checkWindowsProxyHealth = func(context.Context, string) error { return errors.New("down") }
	status = inspectWindowsProxyRuntime(context.Background(), `C:\Program Files\cq\cq.exe`)
	if status.Healthy || !strings.Contains(status.Error, "health") {
		t.Fatalf("unhealthy status = %#v", status)
	}
}
