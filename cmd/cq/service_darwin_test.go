//go:build darwin

package main

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/installstate"
	"github.com/jacobcxdev/cq/internal/userdirs"
)

func TestDarwinServiceInstallsExactProxyAndRefreshLaunchAgents(t *testing.T) {
	platform, runner := newDarwinServiceHarness(t)
	executable := platform.executable

	if err := platform.Preflight(context.Background(), executable); err != nil {
		t.Fatalf("Preflight() error = %v", err)
	}
	if err := platform.InstallProxy(context.Background(), executable); err != nil {
		t.Fatalf("InstallProxy() error = %v", err)
	}
	if err := platform.InstallRefresh(context.Background(), executable); err != nil {
		t.Fatalf("InstallRefresh() error = %v", err)
	}

	proxyDefinition := readDarwinDefinition(t, platform.plistPath(proxyAgentLabel))
	if proxyDefinition.Label != proxyAgentLabel || !reflect.DeepEqual(proxyDefinition.ProgramArguments, []string{executable, "proxy", "start"}) || !proxyDefinition.RunAtLoad || !proxyDefinition.KeepAlive || proxyDefinition.ExitTimeOut != darwinProxyExitTimeout {
		t.Fatalf("proxy definition = %#v", proxyDefinition)
	}
	if proxyDefinition.StandardErrorPath != filepath.Join(platform.roots.Logs, "proxy.log") {
		t.Fatalf("proxy log = %q", proxyDefinition.StandardErrorPath)
	}
	refreshDefinition := readDarwinDefinition(t, platform.plistPath(agentLabel))
	if refreshDefinition.Label != agentLabel || !reflect.DeepEqual(refreshDefinition.ProgramArguments, []string{executable, "refresh"}) || !refreshDefinition.RunAtLoad || refreshDefinition.StartInterval != 1800 || refreshDefinition.KeepAlive {
		t.Fatalf("refresh definition = %#v", refreshDefinition)
	}
	if refreshDefinition.StandardErrorPath != filepath.Join(platform.roots.Logs, "refresh.log") {
		t.Fatalf("refresh log = %q", refreshDefinition.StandardErrorPath)
	}
	for _, check := range []struct {
		label       string
		processType string
	}{
		{proxyAgentLabel, "Interactive"},
		{agentLabel, "Standard"},
	} {
		data, err := os.ReadFile(platform.plistPath(check.label))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(data), "<key>ProcessType</key>\n\t<string>"+check.processType+"</string>") {
			t.Errorf("%s must use %s process policy", check.label, check.processType)
		}
	}

	wantCalls := [][]string{
		{"print", "gui/501/" + homebrewProxyAgentLabel},
		{"print", "gui/501/" + proxyAgentLabel},
		{"print", "gui/501/" + agentLabel},
		{"print", "gui/501/" + proxyAgentLabel},
		{"bootout", "gui/501/" + proxyAgentLabel},
		{"bootstrap", "gui/501", platform.plistPath(proxyAgentLabel)},
		{"bootout", "gui/501/" + agentLabel},
		{"bootstrap", "gui/501", platform.plistPath(agentLabel)},
	}
	if !reflect.DeepEqual(runner.calls, wantCalls) {
		t.Fatalf("launchctl calls = %#v\nwant = %#v", runner.calls, wantCalls)
	}
	assertNoDarwinTemporaryFiles(t, filepath.Dir(platform.plistPath(proxyAgentLabel)))
}

func TestDarwinLaunchAgentProcessPolicy(t *testing.T) {
	for _, test := range []struct {
		label string
		want  string
	}{
		{agentLabel, "Standard"},
		{proxyAgentLabel, "Interactive"},
		{nativeNetworkIdentifier, "Interactive"},
		{"test.other", "Background"},
	} {
		t.Run(test.label, func(t *testing.T) {
			data, err := renderDarwinLaunchAgent(darwinLaunchAgentDefinition{
				Label:             test.label,
				ProgramArguments:  []string{"/test/cq"},
				StandardErrorPath: "/test/cq.log",
			})
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(data), "<key>ProcessType</key>\n\t<string>"+test.want+"</string>") {
				t.Errorf("%s must use %s process policy", test.label, test.want)
			}
		})
	}
}

func TestDarwinServiceReconcileStartsJobOnce(t *testing.T) {
	for _, runAtLoad := range []bool{true, false} {
		for _, alreadyLoaded := range []bool{true, false} {
			t.Run(fmt.Sprintf("runAtLoad=%t/loaded=%t", runAtLoad, alreadyLoaded), func(t *testing.T) {
				platform, runner := newDarwinServiceHarness(t)
				runner.loaded[agentLabel] = alreadyLoaded
				definition := darwinLaunchAgentDefinition{
					Label:             agentLabel,
					ProgramArguments:  []string{platform.executable, "refresh"},
					RunAtLoad:         runAtLoad,
					StartInterval:     darwinRefreshInterval,
					StandardErrorPath: filepath.Join(platform.roots.Logs, "refresh.log"),
				}
				if err := platform.reconcile(context.Background(), definition); err != nil {
					t.Fatal(err)
				}
				if got := runner.runs[agentLabel]; got != 1 {
					t.Fatalf("job starts = %d, want one bootstrap or explicit start", got)
				}
				status, err := platform.inspectRefreshComponent(context.Background())
				if err != nil || !status.Healthy {
					t.Fatalf("reconciled refresh status = %+v, error = %v", status, err)
				}
			})
		}
	}
}

func TestDarwinServiceWaitsForOldProxyBeforeBootstrap(t *testing.T) {
	platform, runner := newDarwinServiceHarness(t)
	runner.loaded[proxyAgentLabel] = true
	platform.waitProcessExit = func(_ context.Context, pid int) error {
		runner.calls = append(runner.calls, []string{"wait", strconv.Itoa(pid)})
		return nil
	}
	if err := platform.InstallProxy(context.Background(), platform.executable); err != nil {
		t.Fatal(err)
	}
	var bootout, wait, bootstrap int
	for index, call := range runner.calls {
		switch call[0] {
		case "bootout":
			bootout = index
		case "wait":
			wait = index
		case "bootstrap":
			bootstrap = index
		}
	}
	if bootout == 0 || wait <= bootout || bootstrap <= wait {
		t.Fatalf("handover order = %v", runner.calls)
	}
	if !reflect.DeepEqual(runner.calls[wait], []string{"wait", "4312"}) {
		t.Fatalf("waited for wrong process: %v", runner.calls[wait])
	}
}

func TestDarwinServiceRestartReloadsLegacyProxyPolicy(t *testing.T) {
	for _, processType := range []string{"Background", "Standard", "", "Interactive"} {
		t.Run(processType, func(t *testing.T) {
			platform, runner := newDarwinServiceHarness(t)
			pinned := filepath.Join(filepath.Dir(platform.executable), "retained-cq")
			if err := os.WriteFile(pinned, []byte("cq"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := platform.InstallProxy(context.Background(), pinned); err != nil {
				t.Fatal(err)
			}
			path := platform.plistPath(proxyAgentLabel)
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			policy := "\t<key>ProcessType</key>\n\t<string>Interactive</string>\n"
			replacement := strings.Replace(policy, "Interactive", processType, 1)
			if processType == "" {
				replacement = ""
			}
			data = []byte(strings.Replace(string(data), policy, replacement, 1))
			if err := atomicWriteDarwinLaunchAgent(path, data); err != nil {
				t.Fatal(err)
			}
			runner.calls = nil
			if err := platform.RestartProxy(context.Background()); err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(got), policy) {
				t.Fatal("legacy proxy policy was not migrated")
			}
			definition := readDarwinDefinition(t, path)
			if !reflect.DeepEqual(definition.ProgramArguments, []string{pinned, "proxy", "start"}) {
				t.Fatalf("retained executable changed: %v", definition.ProgramArguments)
			}
			want := [][]string{
				{"print", "gui/501/" + proxyAgentLabel},
				{"bootout", "gui/501/" + proxyAgentLabel},
				{"bootstrap", "gui/501", path},
			}
			if !reflect.DeepEqual(runner.calls, want) {
				t.Fatalf("policy migration did not reload launchd: %v", runner.calls)
			}
		})
	}
}

func TestDarwinServiceDoesNotBootstrapBeforeOldProxyExits(t *testing.T) {
	platform, runner := newDarwinServiceHarness(t)
	runner.loaded[proxyAgentLabel] = true
	platform.waitProcessExit = func(context.Context, int) error {
		return errors.New("old proxy still draining")
	}
	err := platform.InstallProxy(context.Background(), platform.executable)
	if err == nil || !strings.Contains(err.Error(), "old proxy still draining") {
		t.Fatalf("InstallProxy() error = %v", err)
	}
	for _, call := range runner.calls {
		if call[0] == "bootstrap" {
			t.Fatalf("bootstrapped before old proxy exited: %v", runner.calls)
		}
	}
}

func TestDarwinServiceRestartRejectsUnrelatedDefinition(t *testing.T) {
	platform, runner := newDarwinServiceHarness(t)
	if err := platform.InstallProxy(context.Background(), platform.executable); err != nil {
		t.Fatal(err)
	}
	path := platform.plistPath(proxyAgentLabel)
	definition := readDarwinDefinition(t, path)
	definition.ProgramArguments[2] = "other"
	data, err := renderDarwinLaunchAgent(definition)
	if err != nil {
		t.Fatal(err)
	}
	if err := atomicWriteDarwinLaunchAgent(path, data); err != nil {
		t.Fatal(err)
	}
	runner.calls = nil
	if err := platform.RestartProxy(context.Background()); !errors.Is(err, installstate.ErrOwnershipConflict) {
		t.Fatalf("RestartProxy() error = %v, want ownership conflict", err)
	}
	if len(runner.calls) != 0 {
		t.Fatalf("unrelated job was changed: %v", runner.calls)
	}
}

func TestDarwinServiceRestartRestoresPolicyWhenBootstrapFails(t *testing.T) {
	platform, runner := newDarwinServiceHarness(t)
	if err := platform.InstallProxy(context.Background(), platform.executable); err != nil {
		t.Fatal(err)
	}
	path := platform.plistPath(proxyAgentLabel)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	data = []byte(strings.Replace(string(data), "<string>Interactive</string>", "<string>Background</string>", 1))
	if err := atomicWriteDarwinLaunchAgent(path, data); err != nil {
		t.Fatal(err)
	}
	runner.failOnce["bootstrap\x00gui/501\x00"+path] = errors.New("bootstrap failed")
	if err := platform.RestartProxy(context.Background()); err == nil || !strings.Contains(err.Error(), "bootstrap failed") {
		t.Fatalf("RestartProxy() error = %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(data) || !runner.loaded[proxyAgentLabel] {
		t.Fatal("previous policy and job were not restored")
	}
}

func TestDarwinServiceEscapesLaunchAgentValues(t *testing.T) {
	platform, _ := newDarwinServiceHarness(t)
	platform.executable = filepath.Join(platform.home, "bin & tools", "cq")
	platform.roots.Logs = filepath.Join(platform.home, "Logs & State")

	if err := platform.InstallRefresh(context.Background(), platform.executable); err != nil {
		t.Fatalf("InstallRefresh() error = %v", err)
	}
	data, err := os.ReadFile(platform.plistPath(agentLabel))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "bin & tools") || strings.Contains(string(data), "Logs & State") {
		t.Fatalf("plist contains unescaped ampersand:\n%s", data)
	}
	definition := readDarwinDefinition(t, platform.plistPath(agentLabel))
	if definition.ProgramArguments[0] != platform.executable || definition.StandardErrorPath != filepath.Join(platform.roots.Logs, "refresh.log") {
		t.Fatalf("decoded definition = %#v", definition)
	}
}

func TestDarwinServicePreflightRejectsLegacyHomebrewJob(t *testing.T) {
	platform, runner := newDarwinServiceHarness(t)
	runner.loaded[homebrewProxyAgentLabel] = true

	err := platform.Preflight(context.Background(), platform.executable)
	if !errors.Is(err, installstate.ErrOwnershipConflict) {
		t.Fatalf("Preflight() error = %v, want ownership conflict", err)
	}
	if len(runner.calls) != 1 || runner.calls[0][1] != "gui/501/"+homebrewProxyAgentLabel {
		t.Fatalf("launchctl calls = %v", runner.calls)
	}
}

func TestDarwinServicePreflightRejectsDifferentExecutable(t *testing.T) {
	platform, _ := newDarwinServiceHarness(t)
	other := filepath.Join(platform.home, "other", "cq")
	data, err := renderDarwinLaunchAgent(darwinLaunchAgentDefinition{
		Label:             proxyAgentLabel,
		ProgramArguments:  []string{other, "proxy", "start"},
		RunAtLoad:         true,
		KeepAlive:         true,
		StandardErrorPath: filepath.Join(platform.roots.Logs, "proxy.log"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := atomicWriteDarwinLaunchAgent(platform.plistPath(proxyAgentLabel), data); err != nil {
		t.Fatal(err)
	}

	err = platform.Preflight(context.Background(), platform.executable)
	if !errors.Is(err, installstate.ErrOwnershipConflict) {
		t.Fatalf("Preflight() error = %v, want ownership conflict", err)
	}
}

func TestDarwinServiceRestoresPreviousDefinitionWhenBootstrapFails(t *testing.T) {
	platform, runner := newDarwinServiceHarness(t)
	oldExecutable := filepath.Join(platform.home, "old", "cq")
	oldData, err := renderDarwinLaunchAgent(darwinLaunchAgentDefinition{
		Label:             proxyAgentLabel,
		ProgramArguments:  []string{oldExecutable, "proxy", "start"},
		RunAtLoad:         true,
		KeepAlive:         true,
		StandardErrorPath: filepath.Join(platform.roots.Logs, "proxy.log"),
	})
	if err != nil {
		t.Fatal(err)
	}
	path := platform.plistPath(proxyAgentLabel)
	if err := atomicWriteDarwinLaunchAgent(path, oldData); err != nil {
		t.Fatal(err)
	}
	runner.loaded[proxyAgentLabel] = true
	runner.failOnce["bootstrap\x00gui/501\x00"+path] = errors.New("bootstrap failed")

	err = platform.InstallProxy(context.Background(), platform.executable)
	if err == nil || !strings.Contains(err.Error(), "bootstrap failed") {
		t.Fatalf("InstallProxy() error = %v", err)
	}
	got, readErr := os.ReadFile(path)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if string(got) != string(oldData) {
		t.Fatalf("restored plist differs\ngot:\n%s\nwant:\n%s", got, oldData)
	}
	if !runner.loaded[proxyAgentLabel] {
		t.Fatal("previous proxy job was not restored")
	}
}

func TestDarwinServiceRestartsAndRemovesBothJobs(t *testing.T) {
	platform, runner := newDarwinServiceHarness(t)
	if err := platform.InstallProxy(context.Background(), platform.executable); err != nil {
		t.Fatal(err)
	}
	if err := platform.InstallRefresh(context.Background(), platform.executable); err != nil {
		t.Fatal(err)
	}
	runner.calls = nil

	if err := platform.RestartRefresh(context.Background()); err != nil {
		t.Fatalf("RestartRefresh() error = %v", err)
	}
	if err := platform.RestartProxy(context.Background()); err != nil {
		t.Fatalf("RestartProxy() error = %v", err)
	}
	if err := platform.RemoveRefresh(context.Background()); err != nil {
		t.Fatalf("RemoveRefresh() error = %v", err)
	}
	if err := platform.RemoveProxy(context.Background()); err != nil {
		t.Fatalf("RemoveProxy() error = %v", err)
	}
	want := [][]string{
		{"kickstart", "-k", "gui/501/" + agentLabel},
		{"print", "gui/501/" + proxyAgentLabel},
		{"bootout", "gui/501/" + proxyAgentLabel},
		{"bootstrap", "gui/501", platform.plistPath(proxyAgentLabel)},
		{"bootout", "gui/501/" + agentLabel},
	}
	for range 10 {
		want = append(want, []string{"print", "gui/501/" + agentLabel})
	}
	want = append(want, []string{"bootout", "gui/501/" + proxyAgentLabel})
	for range 10 {
		want = append(want, []string{"print", "gui/501/" + proxyAgentLabel})
	}
	if !reflect.DeepEqual(runner.calls, want) {
		t.Fatalf("launchctl calls = %#v, want %#v", runner.calls, want)
	}
	for _, label := range []string{proxyAgentLabel, agentLabel} {
		if _, err := os.Stat(platform.plistPath(label)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("plist %s remains: %v", label, err)
		}
	}
}

func TestDarwinServiceWaitsForBootoutBeforeRemovingDefinition(t *testing.T) {
	platform, runner := newDarwinServiceHarness(t)
	if err := platform.InstallProxy(context.Background(), platform.executable); err != nil {
		t.Fatal(err)
	}
	runner.pendingBootout = map[string]int{proxyAgentLabel: 3}
	if err := platform.RemoveProxy(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := platform.Preflight(context.Background(), platform.executable); err != nil {
		t.Fatalf("upgrade preflight after delayed bootout: %v", err)
	}
}

func TestDarwinServiceKeepsDefinitionWhenBootoutDoesNotFinish(t *testing.T) {
	platform, runner := newDarwinServiceHarness(t)
	if err := platform.InstallProxy(context.Background(), platform.executable); err != nil {
		t.Fatal(err)
	}
	runner.pendingBootout = map[string]int{proxyAgentLabel: 1000}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	if err := platform.RemoveProxy(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("RemoveProxy() error = %v, want deadline", err)
	}
	if _, err := os.Stat(platform.plistPath(proxyAgentLabel)); err != nil {
		t.Fatalf("managed definition was removed before bootout finished: %v", err)
	}
}

func TestDarwinServiceInspectCombinesDefinitionsAndRuntime(t *testing.T) {
	platform, _ := newDarwinServiceHarness(t)
	if err := platform.InstallProxy(context.Background(), platform.executable); err != nil {
		t.Fatal(err)
	}
	if err := platform.InstallRefresh(context.Background(), platform.executable); err != nil {
		t.Fatal(err)
	}

	status, err := platform.Inspect(context.Background())
	if err != nil {
		t.Fatalf("Inspect() error = %v", err)
	}
	if !status.Proxy.Registered || !status.Proxy.Running || !status.Proxy.Healthy || status.Proxy.ConfiguredExecutable != platform.executable || status.Proxy.LiveExecutable != platform.executable || status.Proxy.PID != 4312 || status.Proxy.Listener != "127.0.0.1:19280" {
		t.Fatalf("proxy status = %#v", status.Proxy)
	}
	if !status.Refresh.Registered || status.Refresh.Running || !status.Refresh.Healthy || status.Refresh.ConfiguredExecutable != platform.executable || status.Refresh.LastResult != "success" {
		t.Fatalf("refresh status = %#v", status.Refresh)
	}
}

func TestDarwinRefreshInspectionReportsNeverExited(t *testing.T) {
	for _, tc := range []struct {
		name, state, exit string
		running, healthy  bool
		result            string
		invalid           bool
	}{
		{"running first invocation", "running", "(never exited)", true, false, "", false},
		{"waiting first invocation", "waiting", "(never exited)", false, false, "", false},
		{"completed success", "exited", "0", false, true, "success", false},
		{"account rejected", "exited", "42", false, true, "account_rejected", false},
		{"completed failure", "exited", "1", false, false, "failed", false},
		{"running after previous failure", "running", "1", true, false, "failed", false},
		{"malformed sentinel", "running", "(never exit)", false, false, "", true},
		{"negative code", "running", "-1", false, false, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			platform, runner := newDarwinServiceHarness(t)
			if err := platform.InstallRefresh(context.Background(), platform.executable); err != nil {
				t.Fatal(err)
			}
			platform.run = func(ctx context.Context, args ...string) ([]byte, error) {
				if args[0] == "print" {
					runs := 1
					if tc.name == "running after previous failure" {
						runs = 2
					}
					return []byte(fmt.Sprintf("gui/501/cq.refresh = {\n\tstate = %s\n\truns = %d\n\tpid = 4212\n\tlast exit code = %s\n\tresource coalition = {\n\t\tstate = active\n\t}\n\tjetsam coalition = {\n\t\tstate = active\n\t}\n}\n", tc.state, runs, tc.exit)), nil
				}
				return runner.Run(ctx, args...)
			}
			status, err := platform.inspectRefreshComponent(context.Background())
			if err != nil || status.Running != tc.running || status.Healthy != tc.healthy || status.LastResult != tc.result || (status.Error != "") != tc.invalid {
				t.Fatalf("refresh status=%+v err=%v", status, err)
			}
		})
	}
	if _, _, _, err := parseDarwinLaunchctlStatus([]byte("state = running\nruns = 1\n")); err == nil {
		t.Fatal("missing exit field was accepted")
	}
	state, _, _, err := parseDarwinLaunchctlStatus([]byte("\t\tstate = active\n\tstate = running\n\truns = 1\n\tlast exit code = 0\n\t\tstate = active\n"))
	if err != nil || state != "running" {
		t.Fatalf("nested state order replaced outer state: state=%s err=%v", state, err)
	}
}

func TestServiceStatusHealthyForAcceptsSymlinkedExecutable(t *testing.T) {
	directory := t.TempDir()
	target := filepath.Join(directory, "cq")
	if err := os.WriteFile(target, []byte("cq"), 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(directory, "linked-cq")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	status := serviceStatus{
		Proxy: componentStatus{
			Registered:           true,
			Running:              true,
			Healthy:              true,
			ConfiguredExecutable: link,
			LiveExecutable:       target,
		},
		Refresh: componentStatus{
			Registered:           true,
			Healthy:              true,
			ConfiguredExecutable: link,
		},
	}

	if !status.healthyFor(link) {
		t.Fatal("healthy Cask symlink and runtime target rejected")
	}
}

func newDarwinServiceHarness(t *testing.T) (*darwinServicePlatform, *fakeDarwinLaunchctl) {
	t.Helper()
	home := filepath.Join(t.TempDir(), "home")
	logs := filepath.Join(home, "Library", "Logs", "cq")
	executable := filepath.Join(home, "bin", "cq")
	if err := os.MkdirAll(filepath.Dir(executable), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(executable, []byte("cq"), 0o700); err != nil {
		t.Fatal(err)
	}
	runner := &fakeDarwinLaunchctl{
		loaded:   map[string]bool{},
		runs:     map[string]int{},
		failOnce: map[string]error{},
	}
	platform := &darwinServicePlatform{
		home:       home,
		roots:      userdirs.Roots{Logs: logs},
		uid:        501,
		executable: executable,
		run:        runner.Run,
		waitProcessExit: func(context.Context, int) error {
			return nil
		},
		inspectProxy: func(context.Context, string) componentStatus {
			return componentStatus{
				ID:                   proxyAgentLabel,
				Manager:              "launchd",
				Registered:           true,
				Running:              true,
				ConfiguredExecutable: executable,
				LiveExecutable:       executable,
				PID:                  4312,
				Listener:             "127.0.0.1:19280",
				Healthy:              true,
			}
		},
	}
	return platform, runner
}

type fakeDarwinLaunchctl struct {
	calls                  [][]string
	loaded                 map[string]bool
	pendingBootout         map[string]int
	runs                   map[string]int
	failOnce               map[string]error
	rejectPendingBootstrap bool
}

func (runner *fakeDarwinLaunchctl) Run(_ context.Context, args ...string) ([]byte, error) {
	runner.calls = append(runner.calls, append([]string(nil), args...))
	key := strings.Join(args, "\x00")
	if err := runner.failOnce[key]; err != nil {
		delete(runner.failOnce, key)
		return nil, err
	}
	switch args[0] {
	case "print":
		label := filepath.Base(args[1])
		loaded := runner.loaded[label] || runner.pendingBootout[label] > 0
		if runner.pendingBootout[label] > 0 {
			runner.pendingBootout[label]--
		}
		if !loaded {
			return nil, darwinLaunchctlExitError(113)
		}
		if label == agentLabel {
			return []byte(fmt.Sprintf("%s = {\n\tstate = exited\n\truns = %d\n\tlast exit code = 0\n}\n", args[1], runner.runs[label])), nil
		}
		return []byte(fmt.Sprintf("%s = {\n\tstate = running\n\truns = %d\n\tpid = 4312\n\tlast exit code = 0\n}\n", args[1], runner.runs[label])), nil
	case "bootout":
		label := filepath.Base(args[1])
		if !runner.loaded[label] {
			return nil, darwinLaunchctlExitError(113)
		}
		runner.loaded[label] = false
		return nil, nil
	case "bootstrap":
		label := strings.TrimSuffix(filepath.Base(args[2]), ".plist")
		if runner.rejectPendingBootstrap && runner.pendingBootout[label] > 0 {
			return nil, errors.New("job still unloading")
		}
		data, err := os.ReadFile(args[2])
		if err != nil {
			return nil, err
		}
		definition, err := parseDarwinLaunchAgent(data)
		if err != nil {
			return nil, err
		}
		runner.loaded[label] = true
		if definition.RunAtLoad {
			runner.runs[label]++
		}
		return nil, nil
	case "kickstart":
		label := filepath.Base(args[2])
		if !runner.loaded[label] {
			return nil, darwinLaunchctlExitError(113)
		}
		runner.runs[label]++
		return nil, nil
	default:
		return nil, fmt.Errorf("unexpected launchctl command %q", args[0])
	}
}

type darwinLaunchctlExitError int

func (err darwinLaunchctlExitError) Error() string { return fmt.Sprintf("exit status %d", err) }
func (err darwinLaunchctlExitError) ExitCode() int { return int(err) }

func readDarwinDefinition(t *testing.T, path string) darwinLaunchAgentDefinition {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := validateDarwinPlistXML(data); err != nil {
		t.Fatalf("invalid plist XML: %v\n%s", err, data)
	}
	definition, err := parseDarwinLaunchAgent(data)
	if err != nil {
		t.Fatalf("parse plist: %v\n%s", err, data)
	}
	return definition
}

func validateDarwinPlistXML(data []byte) error {
	decoder := xml.NewDecoder(strings.NewReader(string(data)))
	for {
		if _, err := decoder.Token(); errors.Is(err, io.EOF) {
			return nil
		} else if err != nil {
			return err
		}
	}
}

func assertNoDarwinTemporaryFiles(t *testing.T, directory string) {
	t.Helper()
	entries, err := os.ReadDir(directory)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.Contains(entry.Name(), ".tmp-") {
			t.Fatalf("temporary LaunchAgent remains: %s", entry.Name())
		}
	}
}

var _ servicePlatform = (*darwinServicePlatform)(nil)

func TestDarwinServiceRestoreWaitsForUnloadingJob(t *testing.T) {
	platform, runner := newDarwinServiceHarness(t)
	if err := platform.InstallProxy(context.Background(), platform.executable); err != nil {
		t.Fatal(err)
	}
	snapshot, err := platform.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	runner.pendingBootout = map[string]int{proxyAgentLabel: 3}
	runner.rejectPendingBootstrap = true
	if err := platform.Restore(context.Background(), snapshot); err != nil {
		t.Fatalf("restore bootstrapped before unload: %v", err)
	}
	if !runner.loaded[proxyAgentLabel] {
		t.Fatal("previous job not restored")
	}
}

func TestDarwinServiceRestoreStartsJobOnce(t *testing.T) {
	for _, runAtLoad := range []bool{true, false} {
		t.Run(fmt.Sprintf("runAtLoad=%t", runAtLoad), func(t *testing.T) {
			platform, runner := newDarwinServiceHarness(t)
			if err := platform.InstallRefresh(context.Background(), platform.executable); err != nil {
				t.Fatal(err)
			}
			path := platform.plistPath(agentLabel)
			definition := readDarwinDefinition(t, path)
			definition.RunAtLoad = runAtLoad
			data, err := renderDarwinLaunchAgent(definition)
			if err != nil {
				t.Fatal(err)
			}
			runner.runs[agentLabel] = 0
			if err := platform.restore(context.Background(), agentLabel, path, data, true, true); err != nil {
				t.Fatal(err)
			}
			if got := runner.runs[agentLabel]; got != 1 {
				t.Fatalf("restored job starts = %d, want one bootstrap or explicit start", got)
			}
			status, err := platform.inspectRefreshComponent(context.Background())
			if err != nil || !status.Healthy {
				t.Fatalf("restored refresh status = %+v, error = %v", status, err)
			}
		})
	}
}

func TestDarwinServiceRestoreRejectsInvalidDefinitionBeforeMutation(t *testing.T) {
	platform, runner := newDarwinServiceHarness(t)
	if err := platform.InstallRefresh(context.Background(), platform.executable); err != nil {
		t.Fatal(err)
	}
	path := platform.plistPath(agentLabel)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	runner.calls = nil
	if err := platform.restore(context.Background(), agentLabel, path, []byte("invalid plist"), true, true); err == nil || !strings.Contains(err.Error(), "previous definition") {
		t.Fatalf("restore error = %v, want invalid previous definition", err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(runner.calls) != 0 || !runner.loaded[agentLabel] || string(after) != string(before) {
		t.Fatal("invalid saved definition changed the current job")
	}
}
