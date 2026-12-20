package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/installstate"
)

const testWindowsSID = "S-1-5-21-111111111-222222222-333333333-1001"

func TestWindowsTaskDefinitionProxyMatchesGoldenFile(t *testing.T) {
	assertWindowsTaskGolden(t, windowsProxyTask, `C:\Users\Test & Co\cq.exe`, "proxy-task.xml")
}

func TestWindowsTaskDefinitionRefreshMatchesGoldenFile(t *testing.T) {
	assertWindowsTaskGolden(t, windowsRefreshTask, `C:\Users\Test & Co\cq.exe`, "refresh-task.xml")
}

func TestWindowsTaskDefinitionKeepsCommandAndArgumentsSeparate(t *testing.T) {
	executable := `C:\Users\Test & Co\cq.exe`
	data, err := renderWindowsTaskDefinition(windowsProxyTask, testWindowsSID, executable, 1800)
	if err != nil {
		t.Fatal(err)
	}
	definition, err := parseWindowsTaskDefinition(data)
	if err != nil {
		t.Fatal(err)
	}
	if definition.Actions.Exec.Command != executable || definition.Actions.Exec.Arguments != "proxy start" || definition.Actions.Exec.WorkingDirectory != `C:\Users\Test & Co` {
		t.Fatalf("action = %#v", definition.Actions.Exec)
	}
	if strings.Contains(definition.Actions.Exec.Command, "proxy") {
		t.Fatalf("command embeds arguments: %q", definition.Actions.Exec.Command)
	}
}

func TestWindowsTaskDefinitionRejectsWrongPrincipalAndAction(t *testing.T) {
	data, err := renderWindowsTaskDefinition(windowsProxyTask, testWindowsSID, `C:\cq\cq.exe`, 1800)
	if err != nil {
		t.Fatal(err)
	}
	definition, err := parseWindowsTaskDefinition(data)
	if err != nil {
		t.Fatal(err)
	}
	definition.Principals.Principal.UserID = "S-1-5-18"
	if err := validateWindowsTaskDefinition(definition, windowsProxyTask, testWindowsSID, `C:\cq\cq.exe`, 1800); !errors.Is(err, installstate.ErrOwnershipConflict) {
		t.Fatalf("principal validation error = %v", err)
	}
	definition.Principals.Principal.UserID = testWindowsSID
	definition.Principals.Principal.ID = "OtherUser"
	if err := validateWindowsTaskDefinition(definition, windowsProxyTask, testWindowsSID, `C:\cq\cq.exe`, 1800); !errors.Is(err, installstate.ErrOwnershipConflict) {
		t.Fatalf("principal ID validation error = %v", err)
	}
	definition.Principals.Principal.ID = "CQUser"
	definition.Actions.Context = "OtherUser"
	if err := validateWindowsTaskDefinition(definition, windowsProxyTask, testWindowsSID, `C:\cq\cq.exe`, 1800); !errors.Is(err, installstate.ErrOwnershipConflict) {
		t.Fatalf("action context validation error = %v", err)
	}
	definition.Actions.Context = "CQUser"
	definition.Actions.Exec.Arguments = "proxy stop"
	if err := validateWindowsTaskDefinition(definition, windowsProxyTask, testWindowsSID, `C:\cq\cq.exe`, 1800); !errors.Is(err, installstate.ErrOwnershipConflict) {
		t.Fatalf("action validation error = %v", err)
	}
}

func TestWindowsTaskDefinitionAcceptsSchedulerDefaultCanonicalisation(t *testing.T) {
	data, err := renderWindowsTaskDefinition(windowsProxyTask, testWindowsSID, `C:\cq\cq.exe`, 1800)
	if err != nil {
		t.Fatal(err)
	}
	definition, err := parseWindowsTaskDefinition(data)
	if err != nil {
		t.Fatal(err)
	}
	definition.Triggers.LogonTrigger.Enabled = nil
	definition.Principals.Principal.RunLevel = ""
	definition.Settings.Enabled = nil
	if err := validateWindowsTaskDefinition(definition, windowsProxyTask, testWindowsSID, `C:\cq\cq.exe`, 1800); err != nil {
		t.Fatal(err)
	}
	definition.Triggers.LogonTrigger.Enabled = windowsTaskBool(false)
	if err := validateWindowsTaskDefinition(definition, windowsProxyTask, testWindowsSID, `C:\cq\cq.exe`, 1800); !errors.Is(err, installstate.ErrOwnershipConflict) {
		t.Fatalf("disabled trigger error = %v", err)
	}
}

func TestWindowsTaskDefinitionRejectsWrongSchema(t *testing.T) {
	data, err := renderWindowsTaskDefinition(windowsProxyTask, testWindowsSID, `C:\cq\cq.exe`, 1800)
	if err != nil {
		t.Fatal(err)
	}
	definition, err := parseWindowsTaskDefinition(data)
	if err != nil {
		t.Fatal(err)
	}
	definition.Version = "1.1"
	if err := validateWindowsTaskDefinition(definition, windowsProxyTask, testWindowsSID, `C:\cq\cq.exe`, 1800); !errors.Is(err, installstate.ErrOwnershipConflict) {
		t.Fatalf("schema validation error = %v", err)
	}
}

func TestWindowsTaskDefinitionRejectsDifferentSecurityDescriptor(t *testing.T) {
	data, err := renderWindowsTaskDefinition(windowsProxyTask, testWindowsSID, `C:\cq\cq.exe`, 1800)
	if err != nil {
		t.Fatal(err)
	}
	definition, err := parseWindowsTaskDefinition(data)
	if err != nil {
		t.Fatal(err)
	}
	definition.RegistrationInfo.SecurityDescriptor = "D:(A;;FA;;;WD)"
	if err := validateWindowsTaskDefinition(definition, windowsProxyTask, testWindowsSID, `C:\cq\cq.exe`, 1800); !errors.Is(err, installstate.ErrOwnershipConflict) {
		t.Fatalf("security descriptor validation error = %v", err)
	}
}

func TestWindowsTaskSecurityDescriptorAcceptsSchedulerCanonicalForms(t *testing.T) {
	taskDescriptor := "D:(A;;FA;;;SY)(A;;FA;;;" + testWindowsSID + ")(A;;FR;;;" + testWindowsSID + ")"
	folderDescriptor := "D:PAI(A;;FA;;;SY)(A;;FA;;;" + testWindowsSID + ")"
	if !validWindowsTaskSecurityDescriptor(taskDescriptor, testWindowsSID, false) {
		t.Fatal("scheduler-normalised task descriptor was rejected")
	}
	if !validWindowsTaskSecurityDescriptor(folderDescriptor, testWindowsSID, true) {
		t.Fatal("scheduler-normalised folder descriptor was rejected")
	}
}

func TestWindowsTaskSecurityDescriptorAcceptsAdministratorAlias(t *testing.T) {
	administratorSID := "S-1-5-21-111111111-222222222-333333333-500"
	taskDescriptor := "D:(A;;FA;;;SY)(A;;FA;;;LA)(A;;FR;;;LA)"
	folderDescriptor := "D:PAI(A;;FA;;;SY)(A;;FA;;;LA)"
	if !validWindowsTaskSecurityDescriptor(taskDescriptor, administratorSID, false) {
		t.Fatal("scheduler Administrator task descriptor was rejected")
	}
	if !validWindowsTaskSecurityDescriptor(folderDescriptor, administratorSID, true) {
		t.Fatal("scheduler Administrator folder descriptor was rejected")
	}
	if validWindowsTaskSecurityDescriptor(taskDescriptor, testWindowsSID, false) {
		t.Fatal("Administrator alias accepted for non-Administrator SID")
	}
}

func TestWindowsTaskSecurityDescriptorRejectsBroaderOrWeakerAccess(t *testing.T) {
	tests := []struct {
		name       string
		descriptor string
		folder     bool
	}{
		{name: "foreign trustee", descriptor: "D:P(A;;FA;;;SY)(A;;FA;;;" + testWindowsSID + ")(A;;FR;;;WD)"},
		{name: "deny", descriptor: "D:P(D;;FR;;;WD)(A;;FA;;;SY)(A;;FA;;;" + testWindowsSID + ")"},
		{name: "missing system full", descriptor: "D:P(A;;FR;;;SY)(A;;FA;;;" + testWindowsSID + ")"},
		{name: "missing user full", descriptor: "D:P(A;;FA;;;SY)(A;;FR;;;" + testWindowsSID + ")"},
		{name: "unprotected folder", descriptor: "D:(A;;FA;;;SY)(A;;FA;;;" + testWindowsSID + ")", folder: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if validWindowsTaskSecurityDescriptor(test.descriptor, testWindowsSID, test.folder) {
				t.Fatalf("accepted %q", test.descriptor)
			}
		})
	}
}

func TestWindowsTaskDefinitionSupportsCustomRefreshInterval(t *testing.T) {
	data, err := renderWindowsTaskDefinition(windowsRefreshTask, testWindowsSID, `C:\cq\cq.exe`, 75)
	if err != nil {
		t.Fatal(err)
	}
	definition, err := parseWindowsTaskDefinition(data)
	if err != nil {
		t.Fatal(err)
	}
	clock := definition.Triggers.TimeTrigger
	if definition.Triggers.LogonTrigger.Repetition != nil || clock == nil || clock.Repetition == nil || clock.Repetition.Interval != "PT1M15S" {
		t.Fatalf("triggers = %#v", definition.Triggers)
	}
	if err := validateWindowsTaskDefinition(definition, windowsRefreshTask, testWindowsSID, `C:\cq\cq.exe`, 75); err != nil {
		t.Fatal(err)
	}
	clock.Enabled = windowsTaskBool(false)
	if err := validateWindowsTaskDefinition(definition, windowsRefreshTask, testWindowsSID, `C:\cq\cq.exe`, 75); err == nil {
		t.Fatal("disabled clock accepted")
	}
	definition.Triggers.TimeTrigger = nil
	definition.Triggers.LogonTrigger.Repetition = clock.Repetition
	if err := validateWindowsTaskDefinition(definition, windowsRefreshTask, testWindowsSID, `C:\cq\cq.exe`, 75); err != nil {
		t.Fatalf("legacy task must remain readable during upgrade: %v", err)
	}
}

func TestWindowsTaskDefinitionLegacyRollbackKeepsLogonRepetition(t *testing.T) {
	data, err := renderWindowsTaskDefinitionForMSI(windowsRefreshTask, testWindowsSID, `C:\cq\cq.exe`, 1800, true)
	if err != nil {
		t.Fatal(err)
	}
	definition, err := parseWindowsTaskDefinition(data)
	if err != nil {
		t.Fatal(err)
	}
	// This is the shape required by the published executable restored by MSI.
	repetition := definition.Triggers.LogonTrigger.Repetition
	if definition.Triggers.TimeTrigger != nil || repetition == nil || repetition.Interval != "PT30M" {
		t.Fatalf("legacy rollback triggers = %#v", definition.Triggers)
	}
}

func TestWindowsTaskDefinitionTemporaryFileUsesUTF16(t *testing.T) {
	definition, err := renderWindowsTaskDefinition(windowsProxyTask, testWindowsSID, `C:\cq\cq.exe`, 1800)
	if err != nil {
		t.Fatal(err)
	}
	path, cleanup, err := writeTemporaryWindowsTaskXML(t.TempDir(), definition)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	fileData, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(fileData) < 2 || fileData[0] != 0xff || fileData[1] != 0xfe {
		t.Fatalf("temporary XML prefix = %x", fileData[:min(len(fileData), 4)])
	}
	parsed, err := parseWindowsTaskDefinition(fileData)
	if err != nil {
		t.Fatal(err)
	}
	if parsed.Actions.Exec.Command != `C:\cq\cq.exe` {
		t.Fatalf("round-trip command = %q", parsed.Actions.Exec.Command)
	}
}

func TestWindowsTaskDefinitionAcceptsUTF8SchedulerOutputWithUTF16Declaration(t *testing.T) {
	data, err := renderWindowsTaskDefinition(windowsProxyTask, testWindowsSID, `C:\cq\cq.exe`, 1800)
	if err != nil {
		t.Fatal(err)
	}
	data = bytes.Replace(data, []byte(`encoding="UTF-8"`), []byte(`encoding="UTF-16"`), 1)
	parsed, err := parseWindowsTaskDefinition(data)
	if err != nil {
		t.Fatal(err)
	}
	if parsed.Actions.Exec.Command != `C:\cq\cq.exe` {
		t.Fatalf("command = %q", parsed.Actions.Exec.Command)
	}
}

func TestWindowsTaskDefinitionServiceReconcilesTasksInOrder(t *testing.T) {
	platform, runner := newWindowsTaskServiceHarness(t)
	if err := platform.Preflight(context.Background(), platform.executable); err != nil {
		t.Fatal(err)
	}
	if err := platform.InstallProxy(context.Background(), platform.executable); err != nil {
		t.Fatal(err)
	}
	if err := platform.InstallRefresh(context.Background(), platform.executable); err != nil {
		t.Fatal(err)
	}
	want := [][]string{
		{"/Query", "/TN", windowsProxyTaskPath, "/XML", "/HResult"},
		{"/Query", "/TN", windowsRefreshTaskPath, "/XML", "/HResult"},
		{"/Query", "/TN", windowsProxyTaskPath, "/XML", "/HResult"},
		{"/Create", "/TN", windowsProxyTaskPath, "/XML", runner.xmlPaths[0], "/F"},
		{"/Run", "/TN", windowsProxyTaskPath},
		{"/Query", "/TN", windowsRefreshTaskPath, "/XML", "/HResult"},
		{"/Create", "/TN", windowsRefreshTaskPath, "/XML", runner.xmlPaths[1], "/F"},
		{"/Run", "/TN", windowsRefreshTaskPath},
	}
	if !reflect.DeepEqual(runner.calls, want) {
		t.Fatalf("schtasks calls = %#v\nwant = %#v", runner.calls, want)
	}
	if len(runner.tasks) != 2 || !runner.running[windowsProxyTaskPath] || !runner.running[windowsRefreshTaskPath] {
		t.Fatalf("tasks/running = %#v/%#v", runner.tasks, runner.running)
	}
	if !runner.folderExists {
		t.Fatal("protected task folder was not created")
	}
	for _, path := range runner.xmlPaths {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("temporary task XML remains at %s: %v", path, err)
		}
	}
}

func TestWindowsTaskDefinitionServiceRestoresPreviousTaskOnRunFailure(t *testing.T) {
	platform, runner := newWindowsTaskServiceHarness(t)
	oldExecutable := `C:\Old\cq.exe`
	oldDefinition, err := renderWindowsTaskDefinition(windowsProxyTask, platform.sid, oldExecutable, 1800)
	if err != nil {
		t.Fatal(err)
	}
	runner.tasks[windowsProxyTaskPath] = oldDefinition
	runner.running[windowsProxyTaskPath] = true
	runner.failOnce["/Run\x00/TN\x00"+windowsProxyTaskPath] = errors.New("run failed")

	err = platform.InstallProxy(context.Background(), platform.executable)
	if err == nil || !strings.Contains(err.Error(), "run failed") {
		t.Fatalf("InstallProxy() error = %v", err)
	}
	if string(runner.tasks[windowsProxyTaskPath]) != string(oldDefinition) || !runner.running[windowsProxyTaskPath] {
		t.Fatalf("previous task was not restored")
	}
}

func TestWindowsTaskDefinitionServiceWaitsForCandidateExitBeforeRestore(t *testing.T) {
	platform, runner := newWindowsTaskServiceHarness(t)
	oldDefinition, err := renderWindowsTaskDefinition(windowsProxyTask, platform.sid, `C:\Old\cq.exe`, 1800)
	if err != nil {
		t.Fatal(err)
	}
	runner.folderExists = true
	runner.folderSDDL = windowsTaskSecurityDescriptor(platform.sid)
	runner.tasks[windowsProxyTaskPath] = oldDefinition
	runner.running[windowsProxyTaskPath] = true
	runner.enginePIDs[windowsProxyTaskPath] = []uint32{901}
	runner.failOnce["/Run\x00/TN\x00"+windowsProxyTaskPath] = errors.New("run failed")

	stateQueries := 0
	baseQueryState := platform.queryState
	platform.queryState = func(ctx context.Context, taskPath string) (windowsTaskRuntimeState, error) {
		stateQueries++
		if stateQueries == 2 {
			return windowsTaskRuntimeState{EnginePIDs: []uint32{902}}, nil
		}
		return baseQueryState(ctx, taskPath)
	}

	err = platform.InstallProxy(context.Background(), platform.executable)
	if err == nil || !strings.Contains(err.Error(), "run failed") {
		t.Fatalf("InstallProxy() error = %v", err)
	}
	if stateQueries != 3 {
		t.Fatalf("task state queries = %d, want 3", stateQueries)
	}
	if string(runner.tasks[windowsProxyTaskPath]) != string(oldDefinition) || !runner.running[windowsProxyTaskPath] {
		t.Fatal("previous task was not restored after candidate exit")
	}
}

func TestWindowsTaskDefinitionServiceRestartProxyReplacesInstance(t *testing.T) {
	platform, runner := newWindowsTaskServiceHarness(t)
	baseRun := platform.run
	nextPID := uint32(901)
	platform.run = func(ctx context.Context, args ...string) ([]byte, error) {
		output, err := baseRun(ctx, args...)
		if err == nil && reflect.DeepEqual(args, []string{"/Run", "/TN", windowsProxyTaskPath}) {
			nextPID++
			runner.enginePIDs[windowsProxyTaskPath] = []uint32{nextPID}
		}
		return output, err
	}
	if err := platform.InstallProxy(context.Background(), platform.executable); err != nil {
		t.Fatal(err)
	}
	before := runner.enginePIDs[windowsProxyTaskPath][0]
	runner.calls = nil

	if err := platform.RestartProxy(context.Background()); err != nil {
		t.Fatal(err)
	}
	after := runner.enginePIDs[windowsProxyTaskPath][0]
	if before == after {
		t.Fatalf("proxy PID remained %d", after)
	}
	want := [][]string{
		{"/Query", "/TN", windowsProxyTaskPath, "/XML", "/HResult"},
		{"/End", "/TN", windowsProxyTaskPath},
		{"/Run", "/TN", windowsProxyTaskPath},
	}
	if !reflect.DeepEqual(runner.calls, want) {
		t.Fatalf("restart calls = %#v, want %#v", runner.calls, want)
	}
}

func TestWindowsTaskDefinitionServiceRestartProxyHonoursCancellationBeforeStop(t *testing.T) {
	platform, runner := newWindowsTaskServiceHarness(t)
	if err := platform.InstallProxy(context.Background(), platform.executable); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	inspect := platform.inspectProxy
	platform.inspectProxy = func(ctx context.Context, executable string) componentStatus {
		status := inspect(ctx, executable)
		cancel()
		return status
	}
	before := runner.proxyPID

	if err := platform.RestartProxy(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("restart = %v, want cancellation", err)
	}
	if runner.proxyPID != before || !runner.running[windowsProxyTaskPath] || hasWindowsTaskCall(runner.calls, []string{"/End", "/TN", windowsProxyTaskPath}) {
		t.Fatal("cancelled restart stopped the running proxy")
	}
}

func TestWindowsTaskDefinitionServiceRestartProxyCompletesAfterStopCancellation(t *testing.T) {
	platform, runner := newWindowsTaskServiceHarness(t)
	if err := platform.InstallProxy(context.Background(), platform.executable); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	platform.run = func(ctx context.Context, args ...string) ([]byte, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		out, err := runner.Run(ctx, args...)
		if args[0] == "/End" {
			cancel()
		}
		return out, err
	}
	before := runner.proxyPID

	if err := platform.RestartProxy(ctx); err != nil {
		t.Fatal(err)
	}
	if runner.proxyPID == before || !runner.running[windowsProxyTaskPath] {
		t.Fatal("proxy was not restored after cancellation")
	}
}

func TestWindowsTaskDefinitionServiceRestartProxyRecoversFromAmbiguousStop(t *testing.T) {
	platform, runner := newWindowsTaskServiceHarness(t)
	ctx := context.Background()
	if err := platform.InstallProxy(ctx, platform.executable); err != nil {
		t.Fatal(err)
	}
	before := runner.proxyPID
	stops, stopPolls := 0, 0
	var stopDeadline time.Time
	platform.run = func(ctx context.Context, args ...string) ([]byte, error) {
		switch args[0] {
		case "/End":
			stops++
			stopDeadline, _ = ctx.Deadline()
			return nil, context.DeadlineExceeded
		case "/Query":
			if stops > 0 {
				deadline, _ := ctx.Deadline()
				if stopDeadline.IsZero() || !deadline.After(stopDeadline) {
					t.Fatal("stop consumed the whole replacement budget")
				}
			}
		case "/Run":
			if runner.running[windowsProxyTaskPath] {
				t.Fatal("replacement launched before the predecessor stopped")
			}
		}
		return runner.Run(ctx, args...)
	}
	platform.queryState = func(ctx context.Context, taskPath string) (windowsTaskRuntimeState, error) {
		if stops > 0 {
			stopPolls++
			if stopPolls == 2 {
				runner.running[windowsProxyTaskPath] = false
				delete(runner.enginePIDs, windowsProxyTaskPath)
			}
		}
		return runner.State(ctx, taskPath)
	}

	if err := platform.RestartProxy(ctx); err != nil {
		t.Fatal(err)
	}
	if stops != 1 || runner.proxyPID == before || !runner.running[windowsProxyTaskPath] {
		t.Fatalf("restart made %d stop requests, PID = %d, running = %t", stops, runner.proxyPID, runner.running[windowsProxyTaskPath])
	}
}

func TestWindowsTaskDefinitionServiceRestartProxyRecoversFromLaunchError(t *testing.T) {
	for _, test := range []struct {
		name                 string
		firstLaunchSucceeded bool
		allLaunchesFail      bool
		wantLaunches         int
	}{
		{name: "task stayed idle", wantLaunches: 2},
		{name: "task started before the error", firstLaunchSucceeded: true, wantLaunches: 1},
		{name: "attempts exhausted", allLaunchesFail: true, wantLaunches: windowsProxyLaunchLimit},
	} {
		t.Run(test.name, func(t *testing.T) {
			platform, runner := newWindowsTaskServiceHarness(t)
			ctx := context.Background()
			if err := platform.InstallProxy(ctx, platform.executable); err != nil {
				t.Fatal(err)
			}
			before := runner.proxyPID
			launches := 0
			launchErr := errors.New("Task Scheduler launch acknowledgement lost")
			platform.run = func(ctx context.Context, args ...string) ([]byte, error) {
				if args[0] == "/Run" {
					launches++
					if test.allLaunchesFail {
						return nil, launchErr
					}
					if launches == 1 {
						if test.firstLaunchSucceeded {
							if _, err := runner.Run(ctx, args...); err != nil {
								return nil, err
							}
						}
						return nil, launchErr
					}
				}
				return runner.Run(ctx, args...)
			}

			err := platform.RestartProxy(ctx)
			if launches != test.wantLaunches {
				t.Fatalf("restart made %d launch requests, want %d", launches, test.wantLaunches)
			}
			if test.allLaunchesFail {
				if !errors.Is(err, ErrServiceUnhealthy) || !errors.Is(err, launchErr) {
					t.Fatalf("restart = %v, want unhealthy service and launch error", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if runner.proxyPID == before || !runner.running[windowsProxyTaskPath] {
				t.Fatalf("replacement PID = %d, running=%t", runner.proxyPID, runner.running[windowsProxyTaskPath])
			}
		})
	}
}

func TestWindowsTaskDefinitionServiceRestartProxyReconcilesTimedOutLaunch(t *testing.T) {
	for _, test := range []struct {
		name         string
		started      bool
		wantLaunches int
	}{
		{name: "accepted", started: true, wantLaunches: 1},
		{name: "left idle", wantLaunches: 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			platform, runner := newWindowsTaskServiceHarness(t)
			ctx := context.Background()
			if err := platform.InstallProxy(ctx, platform.executable); err != nil {
				t.Fatal(err)
			}
			before := runner.proxyPID
			launches := 0
			platform.run = func(ctx context.Context, args ...string) ([]byte, error) {
				if args[0] != "/Run" {
					return runner.Run(ctx, args...)
				}
				launches++
				if launches > 1 {
					return runner.Run(ctx, args...)
				}
				deadline, ok := ctx.Deadline()
				if !ok || time.Until(deadline) >= windowsProxyStopBudget {
					t.Fatal("one launch can consume the restart's remaining recovery budget")
				}
				if test.started {
					if _, err := runner.Run(ctx, args...); err != nil {
						return nil, err
					}
				}
				<-ctx.Done()
				return nil, ctx.Err()
			}

			if err := platform.RestartProxy(ctx); err != nil {
				t.Fatal(err)
			}
			if launches != test.wantLaunches || runner.proxyPID == before || !runner.running[windowsProxyTaskPath] {
				t.Fatalf("restart made %d launch requests, replacement PID = %d, running = %t", launches, runner.proxyPID, runner.running[windowsProxyTaskPath])
			}
		})
	}
}

func TestWindowsTaskDefinitionServiceRestartProxyAcceptsSchedulerStartedReplacement(t *testing.T) {
	platform, runner := newWindowsTaskServiceHarness(t)
	ctx := context.Background()
	if err := platform.InstallProxy(ctx, platform.executable); err != nil {
		t.Fatal(err)
	}
	if _, err := runner.Run(ctx, "/End", "/TN", windowsProxyTaskPath); err != nil {
		t.Fatal(err)
	}

	stopped := false
	platform.run = func(ctx context.Context, args ...string) ([]byte, error) {
		if args[0] == "/Run" {
			t.Fatal("restart sent a Run request after Scheduler started a replacement")
		}
		output, err := runner.Run(ctx, args...)
		if args[0] == "/End" {
			stopped = true
		}
		return output, err
	}
	observedReplacement := false
	platform.queryState = func(ctx context.Context, taskPath string) (windowsTaskRuntimeState, error) {
		if stopped {
			if observedReplacement {
				t.Fatal("restart did not accept a healthy Scheduler-started replacement")
			}
			if _, err := runner.Run(ctx, "/Run", "/TN", taskPath); err != nil {
				return windowsTaskRuntimeState{}, err
			}
			observedReplacement = true
		}
		return runner.State(ctx, taskPath)
	}

	if err := platform.RestartProxy(ctx); err != nil {
		t.Fatal(err)
	}
	if !observedReplacement || !runner.running[windowsProxyTaskPath] {
		t.Fatal("restart finished without observing a running replacement")
	}
}

func TestWindowsTaskDefinitionServiceRestartProxyRetriesStateReadAfterStop(t *testing.T) {
	for _, test := range []struct {
		name         string
		losesOwner   bool
		wantPolls    int
		wantLaunches int
	}{
		{name: "verified idle", wantPolls: 4, wantLaunches: 2},
		{name: "invalid task permissions", losesOwner: true, wantPolls: 2, wantLaunches: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			platform, runner := newWindowsTaskServiceHarness(t)
			ctx := context.Background()
			if err := platform.InstallProxy(ctx, platform.executable); err != nil {
				t.Fatal(err)
			}
			launches, polls := 0, 0
			platform.run = func(ctx context.Context, args ...string) ([]byte, error) {
				if args[0] == "/Run" {
					launches++
					if launches == 1 {
						return nil, nil
					}
					if polls != 3 {
						t.Fatal("replacement launched before a secured idle state was observed")
					}
				}
				return runner.Run(ctx, args...)
			}
			platform.queryState = func(ctx context.Context, taskPath string) (windowsTaskRuntimeState, error) {
				state, err := runner.State(ctx, taskPath)
				if launches == 0 || err != nil {
					return state, err
				}
				polls++
				if polls == 1 {
					return windowsTaskRuntimeState{}, errors.New("Task Scheduler temporarily unavailable")
				}
				if polls == 2 {
					if test.losesOwner {
						state.SecurityDescriptor = ""
					} else {
						state.Queued = true
					}
				}
				return state, nil
			}

			err := platform.RestartProxy(ctx)
			if test.losesOwner {
				if !errors.Is(err, installstate.ErrOwnershipConflict) {
					t.Fatalf("restart = %v, want ownership conflict", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if launches != test.wantLaunches || polls != test.wantPolls {
				t.Fatalf("restart made %d launch requests and %d state reads, want %d and %d", launches, polls, test.wantLaunches, test.wantPolls)
			}
		})
	}
}

func TestWindowsTaskDefinitionServiceRestartProxyRetriesIgnoredLaunch(t *testing.T) {
	platform, runner := newWindowsTaskServiceHarness(t)
	ctx := context.Background()
	if err := platform.InstallProxy(ctx, platform.executable); err != nil {
		t.Fatal(err)
	}
	before := runner.enginePIDs[windowsProxyTaskPath][0]
	launches := 0
	run := platform.run
	platform.run = func(ctx context.Context, args ...string) ([]byte, error) {
		if reflect.DeepEqual(args, []string{"/Run", "/TN", windowsProxyTaskPath}) {
			launches++
			if launches == 1 {
				return nil, nil // Task Scheduler acknowledged Run without starting an instance.
			}
		}
		return run(ctx, args...)
	}

	if err := platform.RestartProxy(ctx); err != nil {
		t.Fatal(err)
	}
	state, err := platform.inspect(ctx, windowsProxyTask)
	if err != nil || launches != 2 || !state.Healthy || state.PID == int(before) {
		t.Fatalf("restart = %d launches, new state %#v, %v", launches, state, err)
	}
}

func TestWindowsTaskDefinitionServiceRestartProxyWaitsForReplacementListener(t *testing.T) {
	platform, runner := newWindowsTaskServiceHarness(t)
	ctx := context.Background()
	if err := platform.InstallProxy(ctx, platform.executable); err != nil {
		t.Fatal(err)
	}
	before := runner.enginePIDs[windowsProxyTaskPath][0]
	probes := 0
	platform.inspectProxy = func(ctx context.Context, executable string) componentStatus {
		pid := runner.proxyPID
		if pid != before {
			probes++
			if probes == 1 {
				pid = before // The retiring listener still answers /health.
			}
		}
		return componentStatus{Running: true, Healthy: true, PID: int(pid), LiveExecutable: executable, Listener: "127.0.0.1:19280"}
	}

	if err := platform.RestartProxy(ctx); err != nil {
		t.Fatal(err)
	}
	if probes != 2 {
		t.Fatalf("restart took %d probes of the replacement, want 2", probes)
	}
}

func TestWindowsTaskDefinitionServiceWaitsForTaskInstanceExitBeforeRestart(t *testing.T) {
	platform, _ := newWindowsTaskServiceHarness(t)
	if err := platform.InstallProxy(context.Background(), platform.executable); err != nil {
		t.Fatal(err)
	}

	polls := 0
	stopping := false
	baseQueryState := platform.queryState
	platform.queryState = func(ctx context.Context, taskPath string) (windowsTaskRuntimeState, error) {
		state, err := baseQueryState(ctx, taskPath)
		if stopping {
			polls++
			if polls == 1 {
				return windowsTaskRuntimeState{}, errors.New("Task Scheduler temporarily unavailable after End")
			}
			if polls == 2 {
				state.EnginePIDs = []uint32{902}
			}
		}
		return state, err
	}
	baseRun := platform.run
	platform.run = func(ctx context.Context, args ...string) ([]byte, error) {
		switch args[0] {
		case "/End":
			stopping = true
		case "/Run":
			if polls != 3 {
				t.Fatal("task launched before Scheduler reported its predecessor exited")
			}
			stopping = false
		}
		return baseRun(ctx, args...)
	}

	if err := platform.RestartProxy(context.Background()); err != nil {
		t.Fatal(err)
	}
	if polls != 3 {
		t.Fatalf("task stop polls = %d, want 3", polls)
	}
}

func TestWindowsTaskDefinitionServiceRestartProxyDoesNotRelaunchQueuedTask(t *testing.T) {
	platform, runner := newWindowsTaskServiceHarness(t)
	ctx := context.Background()
	if err := platform.InstallProxy(ctx, platform.executable); err != nil {
		t.Fatal(err)
	}
	launches, queuedPolls := 0, 0
	platform.run = func(ctx context.Context, args ...string) ([]byte, error) {
		if args[0] == "/Run" {
			launches++
			return nil, nil
		}
		return runner.Run(ctx, args...)
	}
	platform.queryState = func(ctx context.Context, path string) (windowsTaskRuntimeState, error) {
		if launches > 0 {
			queuedPolls++
			if queuedPolls == 2 {
				if _, err := runner.Run(ctx, "/Run", "/TN", path); err != nil {
					return windowsTaskRuntimeState{}, err
				}
			}
		}
		state, err := runner.State(ctx, path)
		state.Queued = queuedPolls == 1
		return state, err
	}
	if err := platform.RestartProxy(ctx); err != nil {
		t.Fatal(err)
	}
	if launches != 1 || queuedPolls != 2 {
		t.Fatalf("restart took %d launch requests and %d queued polls", launches, queuedPolls)
	}
}

func TestWindowsTaskDefinitionServiceRestartAndRemovalAreIdempotent(t *testing.T) {
	platform, runner := newWindowsTaskServiceHarness(t)
	if err := platform.InstallProxy(context.Background(), platform.executable); err != nil {
		t.Fatal(err)
	}
	if err := platform.InstallRefresh(context.Background(), platform.executable); err != nil {
		t.Fatal(err)
	}
	runner.calls = nil
	runner.failOnce["/Run\x00/TN\x00"+windowsProxyTaskPath] = windowsTaskCommandError{Code: windowsTaskAlreadyRunning, Output: "already running"}

	if err := platform.RestartRefresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := platform.RestartProxy(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := platform.RemoveRefresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := platform.RemoveProxy(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := platform.RemoveRefresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := platform.RemoveProxy(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(runner.tasks) != 0 {
		t.Fatalf("tasks remain = %#v", runner.tasks)
	}
	if runner.folderExists {
		t.Fatal("empty task folder remains")
	}
	if !hasWindowsTaskCall(runner.calls, []string{"/End", "/TN", windowsRefreshTaskPath}) || !hasWindowsTaskCall(runner.calls, []string{"/Delete", "/TN", windowsProxyTaskPath, "/F"}) {
		t.Fatalf("removal calls = %#v", runner.calls)
	}
}

func TestWindowsTaskDefinitionServiceWaitsForTaskInstanceExitBeforeDelete(t *testing.T) {
	platform, _ := newWindowsTaskServiceHarness(t)
	if err := platform.InstallProxy(context.Background(), platform.executable); err != nil {
		t.Fatal(err)
	}

	polls := 0
	platform.queryState = func(context.Context, string) (windowsTaskRuntimeState, error) {
		polls++
		state := windowsTaskRuntimeState{HasLastResult: true}
		if polls == 1 {
			state.EnginePIDs = []uint32{902}
		}
		return state, nil
	}
	originalRun := platform.run
	platform.run = func(ctx context.Context, args ...string) ([]byte, error) {
		if strings.EqualFold(args[0], "/Delete") && polls < 2 {
			return nil, errors.New("task deleted before its process exited")
		}
		return originalRun(ctx, args...)
	}

	if err := platform.RemoveProxy(context.Background()); err != nil {
		t.Fatal(err)
	}
	if polls != 2 {
		t.Fatalf("task stop polls = %d, want 2", polls)
	}
}

func TestWindowsTaskDefinitionServiceStopWaitHonoursCancellation(t *testing.T) {
	platform, _ := newWindowsTaskServiceHarness(t)
	platform.queryState = func(context.Context, string) (windowsTaskRuntimeState, error) {
		return windowsTaskRuntimeState{Running: true, EnginePIDs: []uint32{902}}, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := platform.waitTaskStoppedWithPolicy(ctx, windowsProxyTaskPath, 3, time.Hour)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("waitTaskStoppedWithPolicy() error = %v", err)
	}
}

func TestWindowsTaskDefinitionServiceStopWaitRejectsInspectionError(t *testing.T) {
	platform, _ := newWindowsTaskServiceHarness(t)
	want := errors.New("query failed")
	platform.queryState = func(context.Context, string) (windowsTaskRuntimeState, error) {
		return windowsTaskRuntimeState{}, want
	}

	err := platform.waitTaskStoppedWithPolicy(context.Background(), windowsProxyTaskPath, 3, 0)
	if !errors.Is(err, want) {
		t.Fatalf("waitTaskStoppedWithPolicy() error = %v", err)
	}
}

func TestWindowsTaskDefinitionServiceStopWaitStopsAfterBoundedAttempts(t *testing.T) {
	platform, _ := newWindowsTaskServiceHarness(t)
	polls := 0
	platform.queryState = func(context.Context, string) (windowsTaskRuntimeState, error) {
		polls++
		return windowsTaskRuntimeState{Running: true, EnginePIDs: []uint32{902}}, nil
	}

	err := platform.waitTaskStoppedWithPolicy(context.Background(), windowsProxyTaskPath, 2, 0)
	if err == nil || !strings.Contains(err.Error(), "remained running") {
		t.Fatalf("waitTaskStoppedWithPolicy() error = %v", err)
	}
	if polls != 2 {
		t.Fatalf("task stop polls = %d, want 2", polls)
	}
}

func TestWindowsTaskDefinitionServiceInspectCombinesSchedulerAndRuntime(t *testing.T) {
	platform, runner := newWindowsTaskServiceHarness(t)
	if err := platform.InstallProxy(context.Background(), platform.executable); err != nil {
		t.Fatal(err)
	}
	if err := platform.InstallRefresh(context.Background(), platform.executable); err != nil {
		t.Fatal(err)
	}
	runner.running[windowsRefreshTaskPath] = false
	runner.lastResult[windowsRefreshTaskPath] = 0

	status, err := platform.Inspect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !status.Proxy.Registered || !status.Proxy.Running || !status.Proxy.Healthy || status.Proxy.PID != 902 || status.Proxy.ConfiguredExecutable != platform.executable || status.Proxy.LiveExecutable != platform.executable || status.Proxy.Listener != "127.0.0.1:19280" {
		t.Fatalf("proxy status = %#v", status.Proxy)
	}
	if !status.Refresh.Registered || status.Refresh.Running || !status.Refresh.Healthy || status.Refresh.LastResult != "success" || status.Refresh.ConfiguredExecutable != platform.executable {
		t.Fatalf("refresh status = %#v", status.Refresh)
	}
	for _, tc := range []struct {
		exit       uint32
		healthy    bool
		lastResult string
	}{
		{42, true, "account_rejected"},
		{1, false, "failed"},
		{0x8007002a, false, "failed"},
	} {
		runner.lastResult[windowsRefreshTaskPath] = tc.exit
		status, err := platform.Inspect(t.Context())
		if err != nil || status.Refresh.Healthy != tc.healthy || status.Refresh.LastResult != tc.lastResult {
			t.Errorf("exit %d, refresh status = %#v, err=%v", tc.exit, status.Refresh, err)
		}
	}
}

func TestWindowsTaskDefinitionServiceKeepsSchedulerPIDAuthoritative(t *testing.T) {
	platform, runner := newWindowsTaskServiceHarness(t)
	if err := platform.InstallProxy(context.Background(), platform.executable); err != nil {
		t.Fatal(err)
	}
	if err := platform.InstallRefresh(context.Background(), platform.executable); err != nil {
		t.Fatal(err)
	}
	runner.enginePIDs[windowsProxyTaskPath] = []uint32{777}

	status, err := platform.Inspect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if status.Proxy.PID != 777 || status.Proxy.Healthy || !strings.Contains(status.Proxy.Error, "PID") {
		t.Fatalf("proxy status = %#v", status.Proxy)
	}
}

func TestWindowsTaskDefinitionServiceReportsProxyExitCode(t *testing.T) {
	platform, runner := newWindowsTaskServiceHarness(t)
	if err := platform.InstallProxy(context.Background(), platform.executable); err != nil {
		t.Fatal(err)
	}
	runner.running[windowsProxyTaskPath] = false
	runner.lastResult[windowsProxyTaskPath] = 0x80041320

	status, err := platform.Inspect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if status.Proxy.Running || status.Proxy.Healthy || status.Proxy.LastResult != "0x80041320" {
		t.Fatalf("proxy status = %#v", status.Proxy)
	}
}

func TestWindowsTaskDefinitionServiceRejectsForeignFolderSecurity(t *testing.T) {
	platform, runner := newWindowsTaskServiceHarness(t)
	runner.folderExists = true
	runner.folderSDDL = "D:P(A;;FA;;;SY)(A;;FA;;;WD)"

	err := platform.Preflight(context.Background(), platform.executable)
	if !errors.Is(err, installstate.ErrOwnershipConflict) || !strings.Contains(err.Error(), "folder") {
		t.Fatalf("Preflight() error = %v", err)
	}
}

func TestWindowsTaskDefinitionServiceRollbackRemovesCreatedFolder(t *testing.T) {
	platform, runner := newWindowsTaskServiceHarness(t)
	restore, err := platform.PrepareRollback(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := platform.InstallProxy(context.Background(), platform.executable); err != nil {
		t.Fatal(err)
	}
	if !runner.folderExists {
		t.Fatal("task folder was not created")
	}
	if err := restore(context.Background()); err != nil {
		t.Fatal(err)
	}
	if runner.folderExists || len(runner.tasks) != 0 {
		t.Fatalf("rollback left folder/tasks = %t/%#v", runner.folderExists, runner.tasks)
	}
}

func TestWindowsTaskDefinitionServiceRestoreRecreatesExactFolderFirst(t *testing.T) {
	platform, runner := newWindowsTaskServiceHarness(t)
	if err := platform.InstallProxy(context.Background(), platform.executable); err != nil {
		t.Fatal(err)
	}
	if err := platform.InstallRefresh(context.Background(), platform.executable); err != nil {
		t.Fatal(err)
	}
	priorFolderSDDL := "D:PAR(A;;FA;;;SY)(A;;FA;;;" + testWindowsSID + ")"
	runner.folderSDDL = priorFolderSDDL
	snapshot, err := platform.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	runner.tasks = map[string][]byte{}
	runner.running = map[string]bool{}
	runner.folderExists = false
	runner.folderSDDL = ""

	if err := platform.Restore(context.Background(), snapshot); err != nil {
		t.Fatal(err)
	}
	if !runner.folderExists || runner.folderSDDL != priorFolderSDDL {
		t.Fatalf("restored folder = %t, %q", runner.folderExists, runner.folderSDDL)
	}
}

func newWindowsTaskServiceHarness(t *testing.T) (*windowsTaskServicePlatform, *fakeWindowsTaskRunner) {
	t.Helper()
	runner := &fakeWindowsTaskRunner{
		tasks:      map[string][]byte{},
		running:    map[string]bool{},
		lastResult: map[string]uint32{},
		enginePIDs: map[string][]uint32{},
		failOnce:   map[string]error{},
		proxyPID:   901,
	}
	platform := &windowsTaskServicePlatform{
		sid:             testWindowsSID,
		executable:      `C:\Users\Test\cq.exe`,
		temporaryRoot:   t.TempDir(),
		refreshInterval: 1800,
		run:             runner.Run,
		queryState:      runner.State,
		queryFolder:     runner.FolderState,
		createFolder:    runner.CreateFolder,
		removeFolder:    runner.RemoveFolderIfEmpty,
		inspectProxy: func(_ context.Context, executable string) componentStatus {
			return componentStatus{ID: windowsProxyTaskPath, Manager: "task-scheduler", Running: true, LiveExecutable: executable, PID: int(runner.proxyPID), Listener: "127.0.0.1:19280", Healthy: true}
		},
	}
	return platform, runner
}

type fakeWindowsTaskRunner struct {
	calls        [][]string
	xmlPaths     []string
	tasks        map[string][]byte
	running      map[string]bool
	lastResult   map[string]uint32
	enginePIDs   map[string][]uint32
	proxyPID     uint32
	failOnce     map[string]error
	folderExists bool
	folderSDDL   string
}

func (runner *fakeWindowsTaskRunner) Run(_ context.Context, args ...string) ([]byte, error) {
	runner.calls = append(runner.calls, append([]string(nil), args...))
	key := strings.Join(args, "\x00")
	if err := runner.failOnce[key]; err != nil {
		delete(runner.failOnce, key)
		return nil, err
	}
	switch strings.ToLower(args[0]) {
	case "/query":
		path := args[2]
		definition := runner.tasks[path]
		if definition == nil {
			return nil, windowsTaskCommandError{Code: windowsTaskNotFound, Output: "cannot find the file"}
		}
		return append([]byte(nil), definition...), nil
	case "/create":
		if !runner.folderExists {
			return nil, errors.New("Task Scheduler folder does not exist")
		}
		path, xmlPath := args[2], args[4]
		definition, err := os.ReadFile(xmlPath)
		if err != nil {
			return nil, err
		}
		definition, err = normaliseWindowsTaskXML(definition)
		if err != nil {
			return nil, err
		}
		runner.xmlPaths = append(runner.xmlPaths, xmlPath)
		runner.tasks[path] = definition
		return nil, nil
	case "/run":
		path := args[2]
		if runner.running[path] {
			return nil, windowsTaskCommandError{Code: windowsTaskAlreadyRunning, Output: "already running"}
		}
		runner.running[path] = true
		if path == windowsProxyTaskPath && len(runner.enginePIDs[path]) == 0 {
			runner.proxyPID++
			runner.enginePIDs[path] = []uint32{runner.proxyPID}
		}
		return nil, nil
	case "/end":
		path := args[2]
		if runner.tasks[path] == nil {
			return nil, windowsTaskCommandError{Code: windowsTaskNotFound, Output: "cannot find the file"}
		}
		runner.running[path] = false
		delete(runner.enginePIDs, path)
		return nil, nil
	case "/delete":
		path := args[2]
		if runner.tasks[path] == nil {
			return nil, windowsTaskCommandError{Code: windowsTaskNotFound, Output: "cannot find the file"}
		}
		delete(runner.tasks, path)
		delete(runner.running, path)
		delete(runner.enginePIDs, path)
		return nil, nil
	default:
		return nil, fmt.Errorf("unexpected schtasks command %q", args[0])
	}
}

func (runner *fakeWindowsTaskRunner) State(_ context.Context, path string) (windowsTaskRuntimeState, error) {
	if runner.tasks[path] == nil {
		return windowsTaskRuntimeState{}, windowsTaskCommandError{Code: windowsTaskNotFound, Output: "cannot find the file"}
	}
	return windowsTaskRuntimeState{
		Running:            runner.running[path],
		LastResult:         runner.lastResult[path],
		HasLastResult:      true,
		EnginePIDs:         append([]uint32(nil), runner.enginePIDs[path]...),
		SecurityDescriptor: "D:(A;;FA;;;SY)(A;;FA;;;" + testWindowsSID + ")(A;;FR;;;" + testWindowsSID + ")",
	}, nil
}

func (runner *fakeWindowsTaskRunner) FolderState(context.Context) (windowsTaskFolderState, error) {
	return windowsTaskFolderState{Exists: runner.folderExists, SecurityDescriptor: runner.folderSDDL}, nil
}

func (runner *fakeWindowsTaskRunner) CreateFolder(_ context.Context, securityDescriptor string) error {
	runner.folderExists = true
	runner.folderSDDL = securityDescriptor
	return nil
}

func (runner *fakeWindowsTaskRunner) RemoveFolderIfEmpty(context.Context) error {
	if len(runner.tasks) == 0 {
		runner.folderExists = false
		runner.folderSDDL = ""
	}
	return nil
}

func hasWindowsTaskCall(calls [][]string, want []string) bool {
	for _, call := range calls {
		if reflect.DeepEqual(call, want) {
			return true
		}
	}
	return false
}

func assertWindowsTaskGolden(t *testing.T, kind windowsTaskKind, executable, name string) {
	t.Helper()
	start := time.Now().Add(30 * time.Minute).Truncate(time.Second)
	data, err := renderWindowsTaskDefinition(kind, testWindowsSID, executable, 1800)
	if err != nil {
		t.Fatal(err)
	}
	if kind == windowsRefreshTask {
		definition, err := parseWindowsTaskDefinition(data)
		if err != nil {
			t.Fatal(err)
		}
		if definition.Triggers.TimeTrigger == nil {
			t.Fatal("missing refresh time trigger")
		}
		boundary := definition.Triggers.TimeTrigger.StartBoundary
		at, err := time.Parse(time.RFC3339, boundary)
		if err != nil || at.Before(start) || at.After(time.Now().Add(30*time.Minute)) {
			t.Fatalf("refresh start boundary = %q", boundary)
		}
		data = bytes.Replace(data, []byte(boundary), []byte("REFRESH_START_BOUNDARY"), 1)
	}
	want, err := os.ReadFile(filepath.Join("testdata", "windows", name))
	if err != nil {
		t.Fatal(err)
	}
	data = normaliseWindowsTaskXMLNewlines(data)
	want = normaliseWindowsTaskXMLNewlines(want)
	if string(data) != string(want) {
		t.Fatalf("definition differs\ngot:\n%s\nwant:\n%s", data, want)
	}
}

func normaliseWindowsTaskXMLNewlines(value []byte) []byte {
	return bytes.ReplaceAll(value, []byte("\r\n"), []byte("\n"))
}
