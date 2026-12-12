package dots

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	if os.Getenv("CQ_DOTS_CONTROL_PROCESS_FIXTURE") == "1" {
		_, _ = io.Copy(io.Discard, os.Stdin)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func controllerFixture(t *testing.T) (Controller, *Settings) {
	t.Helper()
	options, s := preparedInstallationFixture(t)
	if err := PrivateDirectory(s.CQAccounts); err != nil {
		t.Fatal(err)
	}
	for _, owner := range []string{s.SystemAccountID, "fixture-secondary"} {
		name := "Pingy"
		if owner != s.SystemAccountID {
			name = "null"
		}
		handle := StableHandle(owner, "profile-"+owner)
		s.Dots[handle] = Dot{OwnerAlias: AccountAlias(owner), OwnerAccountID: owner, ProfileID: "profile-" + owner, RootThreadID: "root-" + owner, DisplayName: name}
	}
	if err := SaveJSON(filepath.Join(options.Root, "settings.json"), s); err != nil {
		t.Fatal(err)
	}
	return Controller{Root: options.Root, Executable: options.Executable}, s
}

func controllerReadyStatus() map[string]any {
	return map[string]any{"profiles": []any{"profile-fixture-secondary", "profile-fixture-owner"}, "primary": "profile-fixture-owner", "available": true, "workspaceError": false}
}

func TestControllerStatusVerifiedAllConfiguredProfilesAndWorkspace(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("native process enumeration")
	}
	c, s := controllerFixture(t)
	calls := 0
	c.Native = nativeEvaluationFunc(func(_ context.Context, expression string) ([]any, error) {
		calls++
		for _, required := range []string{s.ModuleAsset, "safeGet('/tbo')", "safeGet('/tbo/primary')", "load workspace settings"} {
			if !strings.Contains(expression, required) {
				t.Fatalf("status omitted %q", required)
			}
		}
		if strings.Contains(expression, "safePost") || strings.Contains(expression, "safePatch") {
			t.Fatal("status performed native writes")
		}
		return []any{nil, map[string]any{"profiles": []any{}}, controllerReadyStatus()}, nil
	})
	value, err := c.Execute(context.Background(), Request{Operation: "status"})
	if err != nil || value["native_catalog_ready"] != true || value["profiles"] != 2 || value["controller_runtime"] != "go" || value["system_app_modified"] != false || calls != 1 {
		t.Fatalf("status %#v, calls %d, error %v", value, calls, err)
	}
	roles, ok := value["research_components"].([]string)
	if !ok || len(roles) != 0 {
		t.Fatalf("synthetic installation matched unrelated runtime processes: %#v", value["research_components"])
	}
	missing, ok := value["missing_workers"].([]string)
	if !ok || len(missing) != 6 || value["workers_ready"] != false {
		t.Fatalf("catalogue readiness hid missing workers: %#v", value)
	}
}

func TestControllerWorkerFailureDoesNotSendSetup(t *testing.T) {
	c, s := controllerFixture(t)
	c.Native = nativeEvaluationFunc(func(_ context.Context, expression string) ([]any, error) {
		if strings.Contains(expression, "safePost(") {
			t.Fatal("setup send preceded worker startup")
		}
		return []any{map[string]any{"installed": true}}, nil
	})
	// No staged executable exists. Worker startup must fail before optional
	// one-time setup creates delivery records or contacts a Dot.
	if _, err := c.finishStart(context.Background(), s, map[string]any{"native_catalog_ready": true}); err == nil {
		t.Fatal("missing worker executable accepted")
	}
	if _, err := os.Stat(filepath.Join(s.RuntimeRoot, "awareness")); !os.IsNotExist(err) {
		t.Fatalf("failed startup attempted setup: %v", err)
	}
}

func TestWorkerReadinessRequiresExactlyOneOfEachWorker(t *testing.T) {
	_, settings := controllerFixture(t)
	complete := []RuntimeProcess{{Role: "probe"}, {Role: "realtime"}, {Role: "native-broker"}, {Role: "relay"}, {Role: "executors"}, {Role: "account-watch"}}
	if ready, missing := workerReadiness(settings, complete); !ready || len(missing) != 0 {
		t.Fatalf("complete workers rejected: %v %v", ready, missing)
	}
	if ready, missing := workerReadiness(settings, complete[:4]); ready || len(missing) != 2 {
		t.Fatalf("partial startup accepted: %v %v", ready, missing)
	}
	if ready, _ := workerReadiness(settings, append(complete, RuntimeProcess{Role: "relay"})); ready {
		t.Fatal("duplicate worker accepted")
	}
	settings.Dots = map[string]Dot{"primary": {OwnerAlias: settings.SystemAlias}}
	primary := append(append([]RuntimeProcess{}, complete[:4]...), complete[5])
	if ready, missing := workerReadiness(settings, primary); !ready || len(missing) != 0 {
		t.Fatalf("primary-only installation required secondary executors: %v %v", ready, missing)
	}
}

func TestControllerRepairDoesNotLaunchAnUnownedApp(t *testing.T) {
	c, _ := controllerFixture(t)
	c.Native = nativeEvaluationFunc(func(context.Context, string) ([]any, error) {
		t.Fatal("repair contacted renderer before proving owned app")
		return nil, nil
	})
	if _, err := c.Execute(context.Background(), Request{Operation: "repair"}); err == nil || !strings.Contains(err.Error(), "CQ-owned") {
		t.Fatalf("unowned repair result: %v", err)
	}
}

func TestControllerStatusRejectedIncompleteOrForeignNativeCatalogue(t *testing.T) {
	for _, variant := range []string{"missing profile", "foreign profile", "duplicate profile", "missing primary", "foreign primary", "workspace failure", "unknown workspace", "wrong profile shape", "isolated unavailable"} {
		t.Run(variant, func(t *testing.T) {
			c, s := controllerFixture(t)
			value := controllerReadyStatus()
			switch variant {
			case "missing profile":
				value["profiles"] = []any{"profile-fixture-owner"}
			case "foreign profile":
				value["profiles"] = []any{"profile-fixture-owner", "foreign"}
			case "duplicate profile":
				value["profiles"] = []any{"profile-fixture-owner", "profile-fixture-owner"}
			case "missing primary":
				delete(value, "primary")
			case "foreign primary":
				value["primary"] = "foreign"
			case "workspace failure":
				value["workspaceError"] = true
			case "unknown workspace":
				delete(value, "workspaceError")
			case "wrong profile shape":
				value["profiles"] = []string{"profile-fixture-owner", "profile-fixture-secondary"}
			case "isolated unavailable":
				s.IntegrationMode = "isolated"
				if err := SaveJSON(filepath.Join(c.Root, "settings.json"), s); err != nil {
					t.Fatal(err)
				}
				value["available"] = false
			}
			c.Native = nativeEvaluationFunc(func(context.Context, string) ([]any, error) { return []any{value}, nil })
			if _, err := c.Status(context.Background()); err == nil || !strings.Contains(err.Error(), "not ready") {
				t.Fatalf("invalid status accepted: %v", err)
			}
		})
	}
}

func TestControllerStatusReportedOnboardingAndSanitisedNativeFailure(t *testing.T) {
	c, _ := controllerFixture(t)
	c.Native = nativeEvaluationFunc(func(context.Context, string) ([]any, error) {
		return []any{map[string]any{"native_catalog_ready": false, "onboarding_required": true}}, nil
	})
	value, err := c.Status(context.Background())
	if err != nil || value["onboarding_required"] != true || value["native_catalog_ready"] != false {
		t.Fatalf("onboarding %#v, %v", value, err)
	}
	c.Native = nativeEvaluationFunc(func(context.Context, string) ([]any, error) {
		return nil, errors.New("private native transport details")
	})
	if _, err := c.Status(context.Background()); err == nil || err.Error() != "Native Dot status unavailable" {
		t.Fatalf("native failure exposed: %v", err)
	}
	if _, err := c.Execute(t.Context(), Request{Operation: "status"}); err == nil || !strings.Contains(err.Error(), "cq codex desktop launch") || strings.Contains(err.Error(), "private native") {
		t.Fatalf("expected safe recovery command: %v", err)
	}
}

func TestControllerRefreshRetainedUnavailableOwnerThenPropagatedRename(t *testing.T) {
	c, s := controllerFixture(t)
	now := time.Unix(1_800_000_000, 0)
	catalogueTestWrite(t, s.SystemAuth, catalogueTestDocument(s.SystemAccountID, now.Unix()+3600))
	secondaryPath := filepath.Join(s.CQAccounts, "secondary.auth.json")
	catalogueTestWrite(t, secondaryPath, catalogueTestDocument("fixture-secondary", now.Unix()+3600))
	systemBefore, _ := os.ReadFile(s.SystemAuth)
	secondaryBefore, _ := os.ReadFile(secondaryPath)
	secondaryUnavailable, secondaryAbsent, renamed := true, false, false
	c.Catalogue = &CatalogueClient{Settings: s, Now: func() time.Time { return now }, Origin: "https://synthetic.invalid", HTTP: catalogueTestDoer(func(request *http.Request) (*http.Response, error) {
		if request.Method != http.MethodGet || request.URL.Path != "/backend-api/tbo/primary" || request.URL.Host != "synthetic.invalid" {
			t.Fatalf("unexpected discovery request %s %s", request.Method, request.URL)
		}
		owner := request.Header.Get("ChatGPT-Account-Id")
		if owner != s.SystemAccountID && owner != "fixture-secondary" || !strings.HasPrefix(request.Header.Get("Authorization"), "Bearer synthetic.") {
			t.Fatal("discovery lost owner authentication")
		}
		if owner == "fixture-secondary" {
			if secondaryUnavailable {
				return catalogueTestResponse(http.StatusServiceUnavailable, map[string]any{"error": "unavailable"}), nil
			}
			if secondaryAbsent {
				return catalogueTestResponse(http.StatusOK, map[string]any{"selection": map[string]any{"available": false}}), nil
			}
			name, root := "null", "root-fixture-secondary"
			if renamed {
				name, root = "Null", "new-root-fixture-secondary"
			}
			return catalogueTestResponse(http.StatusOK, catalogueTestPrimary(owner, name, root)), nil
		}
		return catalogueTestResponse(http.StatusOK, catalogueTestPrimary(owner, "Pingy", "root-"+owner)), nil
	})}
	handle := StableHandle("fixture-secondary", "profile-fixture-secondary")
	changed, outcomes, err := c.Refresh(context.Background())
	if err != nil || changed || len(outcomes) != 2 {
		t.Fatalf("unavailable refresh changed %v, outcomes %#v, error %v", changed, outcomes, err)
	}
	loaded, err := c.settings()
	if err != nil || loaded.Dots[handle] != s.Dots[handle] {
		t.Fatalf("unavailable owner lost known profile: %#v %v", loaded, err)
	}
	secondaryUnavailable, renamed = false, true
	changed, _, err = c.Refresh(context.Background())
	if err != nil || !changed {
		t.Fatalf("rename was not propagated: %v %v", changed, err)
	}
	loaded, err = c.settings()
	if err != nil || len(loaded.Dots) != 2 || loaded.Dots[handle].DisplayName != "Null" || loaded.Dots[handle].RootThreadID != "new-root-fixture-secondary" || loaded.Dots[handle].ProfileID != "profile-fixture-secondary" {
		t.Fatalf("stable handle or rename lost: %#v %v", loaded, err)
	}
	if changed, _, err = c.Refresh(context.Background()); err != nil || changed {
		t.Fatalf("unchanged refresh changed state: %v %v", changed, err)
	}
	secondaryAbsent = true
	if changed, _, err = c.Refresh(context.Background()); err != nil || !changed {
		t.Fatalf("authoritative removal ignored: %v %v", changed, err)
	}
	loaded, err = c.settings()
	if err != nil || len(loaded.Dots) != 1 {
		t.Fatalf("removed owner retained: %#v %v", loaded, err)
	}
	for path, before := range map[string][]byte{s.SystemAuth: systemBefore, secondaryPath: secondaryBefore} {
		after, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(before, after) {
			t.Fatalf("discovery changed credentials: %v", err)
		}
	}
}

func TestControllerRefreshRetainedKnownOwnerWithExpiredLocalCredential(t *testing.T) {
	c, s := controllerFixture(t)
	now := time.Unix(1_800_000_000, 0)
	catalogueTestWrite(t, s.SystemAuth, catalogueTestDocument(s.SystemAccountID, now.Unix()+3600))
	catalogueTestWrite(t, filepath.Join(s.CQAccounts, "expired.auth.json"), catalogueTestDocument("fixture-secondary", 0))
	c.Catalogue = &CatalogueClient{Settings: s, Now: func() time.Time { return now }, HTTP: catalogueTestDoer(func(request *http.Request) (*http.Response, error) {
		if request.Header.Get("ChatGPT-Account-Id") != s.SystemAccountID {
			t.Fatal("expired owner sent an upstream request")
		}
		return catalogueTestResponse(http.StatusOK, catalogueTestPrimary(s.SystemAccountID, "Pingy", "root-"+s.SystemAccountID)), nil
	})}
	changed, outcomes, err := c.Refresh(context.Background())
	loaded, loadErr := c.settings()
	if err != nil || loadErr != nil || changed || len(outcomes) != 2 || len(loaded.Dots) != 2 {
		t.Fatalf("local unavailability lost stable profile: changed %v, outcomes %#v, error %v, load %v", changed, outcomes, err, loadErr)
	}
}

func TestControllerWatcherSyncAfterQuitOnlyRefreshesDiscovery(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("native process enumeration")
	}
	for _, test := range []struct {
		name      string
		renamed   bool
		retryable bool
	}{
		{name: "unchanged catalogue"},
		{name: "changed catalogue", renamed: true},
		{name: "discovery retry", retryable: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			c, s := controllerFixture(t)
			now := time.Unix(1_800_000_000, 0)
			catalogueTestWrite(t, s.SystemAuth, catalogueTestDocument(s.SystemAccountID, now.Unix()+3600))
			catalogueTestWrite(t, filepath.Join(s.CQAccounts, "secondary.auth.json"), catalogueTestDocument("fixture-secondary", now.Unix()+3600))
			c.Catalogue = &CatalogueClient{Settings: s, Now: func() time.Time { return now }, HTTP: catalogueTestDoer(func(request *http.Request) (*http.Response, error) {
				owner := request.Header.Get("ChatGPT-Account-Id")
				if owner == "fixture-secondary" {
					if test.retryable {
						return catalogueTestResponse(http.StatusServiceUnavailable, map[string]any{"error": "unavailable"}), nil
					}
					name := "null"
					if test.renamed {
						name = "Renamed"
					}
					return catalogueTestResponse(http.StatusOK, catalogueTestPrimary(owner, name, "root-"+owner)), nil
				}
				return catalogueTestResponse(http.StatusOK, catalogueTestPrimary(owner, "Pingy", "root-"+owner)), nil
			})}
			// An idle watcher must not need an executable, stage workers or attach
			// to the absent app. Explicit user startup still needs that executable.
			if err := os.Remove(c.Executable); err != nil {
				t.Fatal(err)
			}
			c.Native = nativeEvaluationFunc(func(context.Context, string) ([]any, error) {
				t.Fatal("watcher attached to the absent app")
				return nil, nil
			})
			result, err := c.Execute(context.Background(), Request{Operation: "sync", Watcher: true})
			if err != nil {
				t.Fatalf("watcher tried to start the app after quit: %v", err)
			}
			if result["started"] != false || result["catalogue_changed"] != test.renamed || result["discovery_complete"] != !test.retryable || result["discovery_retryable"] != test.retryable {
				t.Fatalf("idle watcher lost discovery outcome: %#v", result)
			}
			if accounts, ok := result["accounts"].([]AccountOutcome); !ok || len(accounts) != 2 {
				t.Fatalf("idle watcher skipped account discovery: %#v", result)
			}
			if _, err := os.Stat(filepath.Join(s.RuntimeRoot, "cq-desktop-runtime")); !os.IsNotExist(err) {
				t.Fatalf("idle watcher staged an executable: %v", err)
			}
			for _, operation := range []string{"sync", "start"} {
				if _, err := c.Execute(context.Background(), Request{Operation: operation}); !os.IsNotExist(err) {
					t.Fatalf("explicit %s no longer attempted startup: %v", operation, err)
				}
			}
		})
	}
}

func TestControllerWatcherSyncPreservesExistingNativeProcess(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("native process enumeration")
	}
	for _, appRunning := range []bool{false, true} {
		t.Run(map[bool]string{false: "leftover worker after quit", true: "running app"}[appRunning], func(t *testing.T) {
			c, s := controllerFixture(t)
			now := time.Unix(1_800_000_000, 0)
			catalogueTestWrite(t, s.SystemAuth, catalogueTestDocument(s.SystemAccountID, now.Unix()+3600))
			catalogueTestWrite(t, filepath.Join(s.CQAccounts, "secondary.auth.json"), catalogueTestDocument("fixture-secondary", now.Unix()+3600))
			c.Catalogue = &CatalogueClient{Settings: s, Now: func() time.Time { return now }, HTTP: catalogueTestDoer(func(request *http.Request) (*http.Response, error) {
				owner := request.Header.Get("ChatGPT-Account-Id")
				return catalogueTestResponse(http.StatusOK, catalogueTestPrimary(owner, "Renamed", "root-"+owner)), nil
			})}
			// A real, inert executable accepts the same process identity arguments.
			// No app, worker implementation or network listener is started.
			source, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			binary, err := os.ReadFile(source)
			if err != nil {
				t.Fatal(err)
			}
			helper := filepath.Join(s.RuntimeRoot, "cq-desktop-runtime")
			if err := os.WriteFile(helper, binary, 0o700); err != nil {
				t.Fatal(err)
			}
			role := "probe"
			if appRunning {
				role = "account-watch"
			} else if err := os.Remove(c.Executable); err != nil {
				t.Fatal(err)
			}
			worker := exec.Command(helper, "__dots", role, c.Root)
			worker.Dir = s.RuntimeRoot
			input, keepAlive, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = input.Close(); _ = keepAlive.Close() })
			worker.Stdin = input
			worker.Env = append(os.Environ(), "CQ_DOTS_CONTROL_PROCESS_FIXTURE=1")
			if err := worker.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = worker.Process.Kill(); _ = worker.Wait() })
			process := worker.Process
			if appRunning {
				app := filepath.Join(s.AppPath, "Contents", "MacOS", "ChatGPT")
				if err := os.MkdirAll(filepath.Dir(app), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(app, binary, 0o700); err != nil {
					t.Fatal(err)
				}
				command := exec.Command(app, "--", "--cq-desktop-runtime="+s.RuntimeRoot, "--remote-debugging-pipe")
				command.Stdin, command.Env = input, worker.Env
				if err := command.Start(); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = command.Process.Kill(); _ = command.Wait() })
				process = command.Process
				if err := SaveJSON(filepath.Join(s.RuntimeRoot, nativeStateName), map[string]any{"app_pid": process.Pid}); err != nil {
					t.Fatal(err)
				}
			}
			c.Native = nativeEvaluationFunc(func(context.Context, string) ([]any, error) {
				t.Fatal("catalogue change attached to or restarted the native app")
				return nil, nil
			})
			result, err := c.Execute(context.Background(), Request{Operation: "sync", Watcher: true})
			if err != nil || result["started"] != false || result["catalogue_changed"] != true || result["discovery_complete"] != true || result["discovery_retryable"] != false {
				t.Fatalf("watcher sync result %#v, error %v", result, err)
			}
			if err := process.Signal(syscall.Signal(0)); err != nil {
				t.Fatalf("watcher sync stopped existing PID %d: %v", process.Pid, err)
			}
			rows, err := RuntimeProcesses(context.Background(), s)
			wantProcesses := 1
			if appRunning {
				wantProcesses++
			}
			if err != nil || len(rows) != wantProcesses {
				t.Fatalf("watcher changed the native process set: %#v, %v", rows, err)
			}
			for _, row := range rows {
				if row.PID != worker.Process.Pid && row.PID != process.Pid {
					t.Fatalf("watcher replaced an existing PID: %#v", rows)
				}
			}
		})
	}
}

func TestStatusRequiresExactNativeRosterWithDeclaredOmissions(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("native process enumeration")
	}
	c, s := controllerFixture(t)
	const owner = "profile-fixture-owner"
	const secondary = "profile-fixture-secondary"
	const other = "profile-other"
	handle := StableHandle("other", other)
	s.Dots[handle] = Dot{OwnerAlias: AccountAlias("other"), OwnerAccountID: "other", ProfileID: other, RootThreadID: "root-other", DisplayName: "Other"}
	if err := SaveJSON(filepath.Join(c.Root, "settings.json"), s); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		primary string
		missing []any
		valid   bool
	}{
		{"one unavailable", owner, []any{other}, true},
		{"missing primary", other, []any{other}, false},
		{"secondary claiming primary", secondary, []any{other}, false},
		{"wrong identity", owner, []any{"foreign"}, false},
		{"duplicate", owner, []any{secondary}, false},
		{"undeclared", owner, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := controllerReadyStatus()
			v["primary"] = tc.primary
			v["unavailable"] = tc.missing
			c.Native = nativeEvaluationFunc(func(context.Context, string) ([]any, error) { return []any{v}, nil })
			result, err := c.Status(context.Background())
			if !tc.valid {
				if err == nil {
					t.Fatal("accepted inconsistent catalogue")
				}
				return
			}
			if err != nil || result["profiles"] != 2 || result["native_catalog_ready"] != true || !reflect.DeepEqual(result["unavailable_dots"], []string{handle}) {
				t.Fatalf("status %v, err %v", result, err)
			}
		})
	}
}
