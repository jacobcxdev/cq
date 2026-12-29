package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestValidateCodexReleaseIgnoresCodexHomeForSystemAuth(t *testing.T) {
	repositoryRoot := validateCodexReleaseRepositoryRoot(t)
	home := t.TempDir()
	want := filepath.Join(home, ".codex", "auth.json")
	writeValidateCodexReleaseAuth(t, want, 0o600)
	decoy := filepath.Join(t.TempDir(), "decoy-codex-home")
	writeValidateCodexReleaseAuth(t, filepath.Join(decoy, "auth.json"), 0o600)

	got, _, err := runValidateCodexReleaseShell(t, repositoryRoot, home, decoy, "")
	if err != nil {
		t.Fatalf("validate-codex-release: %v", err)
	}
	if got != shellPath(want) {
		t.Fatalf("CQ_CODEX_LIVE_AUTH_FILE = %q, want %q", got, want)
	}
}

func TestValidateCodexReleasePrefersExplicitSystemAuth(t *testing.T) {
	repositoryRoot := validateCodexReleaseRepositoryRoot(t)
	home := t.TempDir()
	writeValidateCodexReleaseAuth(t, filepath.Join(home, ".codex", "auth.json"), 0o600)
	decoy := filepath.Join(t.TempDir(), "decoy-codex-home")
	writeValidateCodexReleaseAuth(t, filepath.Join(decoy, "auth.json"), 0o600)
	want := filepath.Join(t.TempDir(), "system-auth.json")
	writeValidateCodexReleaseAuth(t, want, 0o600)

	got, _, err := runValidateCodexReleaseShell(t, repositoryRoot, home, decoy, want)
	if err != nil {
		t.Fatalf("validate-codex-release: %v", err)
	}
	if got != shellPath(want) {
		t.Fatalf("CQ_CODEX_LIVE_AUTH_FILE = %q, want %q", got, want)
	}
}

func TestValidateCodexReleaseSelectsDistinctManagedNormalClientAuth(t *testing.T) {
	repositoryRoot := validateCodexReleaseRepositoryRoot(t)
	home := t.TempDir()
	writeValidateCodexReleaseAuth(t, filepath.Join(home, ".codex", "auth.json"), 0o600)
	decoy := filepath.Join(t.TempDir(), "decoy-codex-home")
	writeValidateCodexReleaseAuth(t, filepath.Join(decoy, "auth.json"), 0o600)

	_, events, err := runValidateCodexReleaseShell(t, repositoryRoot, home, decoy, "")
	if err != nil {
		t.Fatalf("validate-codex-release: %v", err)
	}
	want := filepath.Join(home, "CodexBar", "managed-codex-homes", "fresh", "auth.json")
	if !strings.Contains(events, "normal-client-auth="+shellPath(want)+"\n") {
		t.Fatalf("normal client auth was not propagated exactly:\n%s", events)
	}
}

func TestValidateCodexReleaseSelectsDistinctAvailableRoutingAccount(t *testing.T) {
	repositoryRoot := validateCodexReleaseRepositoryRoot(t)
	home := t.TempDir()
	auth := filepath.Join(home, ".codex", "auth.json")
	if err := os.MkdirAll(filepath.Dir(auth), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(auth, []byte(`{"tokens":{"account_id":"caller-account"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	decoy := filepath.Join(t.TempDir(), "decoy-codex-home")
	writeValidateCodexReleaseAuth(t, filepath.Join(decoy, "auth.json"), 0o600)

	_, events, err := runValidateCodexReleaseShell(t, repositoryRoot, home, decoy, "")
	if err != nil {
		t.Fatalf("validate-codex-release: %v", err)
	}
	if !strings.Contains(events, "routing-account=caller-account\n") {
		t.Fatalf("healthy distinct routing account was not propagated:\n%s", events)
	}
}

func TestValidateCodexReleaseRejectsMissingDistinctClientBeforeBuild(t *testing.T) {
	repositoryRoot := validateCodexReleaseRepositoryRoot(t)
	home := t.TempDir()
	writeValidateCodexReleaseAuth(t, filepath.Join(home, ".codex", "auth.json"), 0o600)
	usage := `{"providers":[{"id":"codex","results":[{"account_id":"caller-account","status":"ok","cache_age_s":0,"windows":{"7d":{"remaining_pct":90}}},{"account_id":"exhausted-account","status":"exhausted","cache_age_s":0,"windows":{"7d":{"remaining_pct":0}}}]}]}`

	_, events, err := runValidateCodexReleaseShellOptions(t, repositoryRoot, home, t.TempDir(), "", "", "", "CQ_TEST_CODEX_USAGE_JSON="+usage)
	if err == nil || !strings.Contains(err.Error(), "cannot select a distinct non-exhausted Codex client account") {
		t.Fatalf("validate-codex-release = %v, want missing distinct client failure", err)
	}
	if events != "" {
		t.Fatalf("missing distinct client performed status or build work:\n%s", events)
	}
}

func TestValidateCodexReleaseRejectsUnavailableRoutingAccountBeforeBuild(t *testing.T) {
	repositoryRoot := validateCodexReleaseRepositoryRoot(t)
	home := t.TempDir()
	writeValidateCodexReleaseAuth(t, filepath.Join(home, ".codex", "auth.json"), 0o600)
	usage := `{"providers":[{"id":"codex","results":[{"account_id":"caller-account","status":"exhausted","cache_age_s":0,"windows":{"7d":{"remaining_pct":0}}},{"account_id":"missing-age-account","status":"ok","windows":{"7d":{"remaining_pct":72}}}]}]}`

	_, events, err := runValidateCodexReleaseShellOptions(t, repositoryRoot, home, t.TempDir(), "", "", "", "CQ_TEST_CODEX_USAGE_JSON="+usage)
	if err == nil || !strings.Contains(err.Error(), "live routing account has no fresh weekly quota") {
		t.Fatalf("validate-codex-release = %v, want unavailable routing account failure", err)
	}
	if events != "" {
		t.Fatalf("unavailable routing account performed status or build work:\n%s", events)
	}
}

func TestValidateCodexReleaseRejectsInvalidNormalClientAuthBeforeStatusOrBuild(t *testing.T) {
	repositoryRoot := validateCodexReleaseRepositoryRoot(t)
	home := t.TempDir()
	writeValidateCodexReleaseAuth(t, filepath.Join(home, ".codex", "auth.json"), 0o600)
	decoy := filepath.Join(t.TempDir(), "decoy-codex-home")

	_, events, err := runValidateCodexReleaseShellWithNormalAuth(t, repositoryRoot, home, decoy, "", "relative-auth.json")
	if err == nil || !strings.Contains(err.Error(), "normal client auth file must be absolute") {
		t.Fatalf("validate-codex-release = %v, want invalid normal client auth failure", err)
	}
	if events != "" {
		t.Fatalf("invalid normal client auth performed status or build work:\n%s", events)
	}
}

func TestValidateCodexReleaseHonoursExplicitAcceptanceExecutable(t *testing.T) {
	repositoryRoot := validateCodexReleaseRepositoryRoot(t)
	home := t.TempDir()
	writeValidateCodexReleaseAuth(t, filepath.Join(home, ".codex", "auth.json"), 0o600)
	decoy := filepath.Join(t.TempDir(), "decoy-codex-home")
	writeValidateCodexReleaseAuth(t, filepath.Join(decoy, "auth.json"), 0o600)

	_, events, err := runValidateCodexReleaseShell(t, repositoryRoot, home, decoy, "")
	if err != nil {
		t.Fatalf("validate-codex-release: %v", err)
	}
	if !strings.Contains(events, "acceptance-executable=/usr/bin/true\n") {
		t.Fatalf("acceptance executable was not propagated exactly:\n%s", events)
	}
}

func TestValidateCodexReleaseRetriesOnlyTransientFailedCheck(t *testing.T) {
	const probe = "TestCodexExactExecutableNormalPassesThroughLiveUpstream"
	for _, fixture := range []struct {
		name, errorText string
		persistent      bool
		wantAttempts    int
		wantSuccess     bool
	}{
		{"transient rate limit", "live Codex text turn: Codex app-server reported an error: responseTooManyFailedAttempts(status=429) will_retry=false message=unclassified", false, 2, true},
		{"transient installed gateway", "live Codex normal app-server continuity (websocket=false): Codex app-server reported an error: httpConnectionFailed(status=502) will_retry=false message=status_502", false, 2, true},
		{"persistent installed gateway", "live Codex normal app-server continuity (websocket=false): Codex app-server reported an error: httpConnectionFailed(status=502) will_retry=false message=status_502", true, 3, false},
		{"transient upstream gateway", "release executable normal continuity (websocket=false): Codex app-server reported an error: httpConnectionFailed(status=502) will_retry=false message=status_502; CQ diagnostics: cq: claude accounts: 0", false, 2, true},
		{"persistent upstream gateway", "release executable normal continuity (websocket=false): Codex app-server reported an error: httpConnectionFailed(status=502) will_retry=false message=status_502; CQ diagnostics: cq: claude accounts: 0", true, 3, false},
		{"persistent capacity", "live Codex text turn: Codex app-server reported an error: serverOverloaded will_retry=false message=unclassified", true, 3, false},
		{"mixed failure", "live Codex text turn: Codex app-server reported an error: serverOverloaded will_retry=false message=unclassified\n    fixture.go:43: live Codex app-server websocket traffic mismatch", false, 1, false},
		{"race during cleanup", "live Codex text turn: Codex app-server reported an error: serverOverloaded will_retry=false message=unclassified\nWARNING: DATA RACE", false, 1, false},
		{"routing regression", "live Codex app-server websocket traffic = 1 handshakes/2 HTTP responses/1 HTTP compactions, want 1/0/0", false, 1, false},
		{"hard quota", "usage_limit_reached: This account is exhausted (429 Too Many Requests)", true, 1, false},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			home := t.TempDir()
			writeValidateCodexReleaseAuth(t, filepath.Join(home, ".codex", "auth.json"), 0o600)
			environment := []string{"CQ_TEST_FLAKY_TEST=" + probe, "CQ_TEST_FAILURE=" + fixture.errorText}
			if fixture.persistent {
				environment = append(environment, "CQ_TEST_PERSIST_FAILURE=1")
			}
			_, events, err := runValidateCodexReleaseShellOptions(t, validateCodexReleaseRepositoryRoot(t),
				home, t.TempDir(), "", "", "", environment...)
			if got := strings.Count(events, "attempt="+probe+"\n"); got != fixture.wantAttempts {
				t.Fatalf("attempts = %d, want %d; error = %v", got, fixture.wantAttempts, err)
			}
			if (err == nil) != fixture.wantSuccess || strings.Contains(events, "status=success\n") != fixture.wantSuccess {
				t.Fatalf("release success = %t, status events = %q, want success = %t", err == nil, events, fixture.wantSuccess)
			}
			if fixture.wantSuccess && strings.Count(events, "attempt=TestCodexInstalledRescuePassesThroughLiveUpstream\n") != 1 {
				t.Fatal("passing rescue check was rerun")
			}
		})
	}
}

func TestValidateCodexReleaseRejectsMissingLiveGate(t *testing.T) {
	repositoryRoot := validateCodexReleaseRepositoryRoot(t)
	home := t.TempDir()
	writeValidateCodexReleaseAuth(t, filepath.Join(home, ".codex", "auth.json"), 0o600)
	decoy := filepath.Join(t.TempDir(), "decoy-codex-home")
	writeValidateCodexReleaseAuth(t, filepath.Join(decoy, "auth.json"), 0o600)
	const omitted = "TestCodexExactExecutableDegradedRescuePassesThroughLiveUpstream"

	_, _, err := runValidateCodexReleaseShellOmittingTest(t, repositoryRoot, home, decoy, "", omitted)
	if err == nil || !strings.Contains(err.Error(), omitted+" did not execute") {
		t.Fatalf("validate-codex-release = %v, want missing gate failure", err)
	}
}

func TestValidateCodexReleaseRejectsMissingHardLimitFailoverGate(t *testing.T) {
	repositoryRoot := validateCodexReleaseRepositoryRoot(t)
	home := t.TempDir()
	writeValidateCodexReleaseAuth(t, filepath.Join(home, ".codex", "auth.json"), 0o600)
	decoy := filepath.Join(t.TempDir(), "decoy-codex-home")
	writeValidateCodexReleaseAuth(t, filepath.Join(decoy, "auth.json"), 0o600)
	const omitted = "TestCodexInstalledTaskAffinityUsesHardLimitOnlyFailover"

	_, _, err := runValidateCodexReleaseShellOmittingTest(t, repositoryRoot, home, decoy, "", omitted)
	if err == nil || !strings.Contains(err.Error(), omitted+" did not execute") {
		t.Fatalf("validate-codex-release = %v, want missing hard-limit failover gate failure", err)
	}
}

func TestValidateCodexReleaseRejectsMissingLatencyGate(t *testing.T) {
	repositoryRoot := validateCodexReleaseRepositoryRoot(t)
	home := t.TempDir()
	writeValidateCodexReleaseAuth(t, filepath.Join(home, ".codex", "auth.json"), 0o600)
	decoy := filepath.Join(t.TempDir(), "decoy-codex-home")
	writeValidateCodexReleaseAuth(t, filepath.Join(decoy, "auth.json"), 0o600)
	const omitted = "TestCodexLiveProxyLatencyMatchesDirect"

	_, _, err := runValidateCodexReleaseShellOmittingTest(t, repositoryRoot, home, decoy, "", omitted)
	if err == nil || !strings.Contains(err.Error(), omitted+" did not execute") {
		t.Fatalf("validate-codex-release = %v, want missing latency gate failure", err)
	}
}

func TestCodexValidationWorkflowsRunHardLimitFailoverGate(t *testing.T) {
	repositoryRoot := validateCodexReleaseRepositoryRoot(t)
	const testName = "TestCodexInstalledTaskAffinityUsesHardLimitOnlyFailover"
	const optIn = `CQ_RUN_CODEX_TASK_AFFINITY_ACCEPTANCE: "1"`
	ci, err := os.ReadFile(filepath.Join(repositoryRoot, ".github/workflows/extended-ci.yml"))
	if err != nil {
		t.Fatal(err)
	}
	ciContents := string(ci)
	if strings.Count(ciContents, testName) != 2 || strings.Count(ciContents, optIn) != 1 ||
		!strings.Contains(ciContents, `grep -F -- "--- PASS: ${test_name} " "$test_log"`) {
		t.Fatalf("extended CI must opt in, select, and require PASS evidence for %s", testName)
	}

	release, err := os.ReadFile(filepath.Join(repositoryRoot, ".github/workflows/release.yml"))
	if err != nil {
		t.Fatal(err)
	}
	validator, err := os.ReadFile(filepath.Join(repositoryRoot, ".github/scripts/validate-release-qualification.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(release), "validate-release-qualification.sh") ||
		!strings.Contains(string(validator), "actions/workflows/ci.yml/runs?head_sha=$source_commit&event=push") {
		t.Fatal("release workflow must require exact-commit main CI evidence")
	}
	for name, contents := range map[string][]byte{"CI workflow": ci, "release workflow": release, "release qualification": validator} {
		for _, liveGate := range []string{"releasestatus --sha", "cq/live-normal-routing", "scripts/validate-codex-release"} {
			if strings.Contains(string(contents), liveGate) {
				t.Fatalf("%s must not require quota-consuming live validation", name)
			}
		}
	}
	for _, required := range []string{
		"test-homebrew-lifecycle.sh",
		"test-homebrew-install-status.sh",
		"TestHomebrew.*(Callback|Successor)",
		"TestRuntimeSupervisorDegradedRescueRelaysHTTPAndWebSocketOverTransport",
		"TestNormalProxyTransport(HTTP|WebSocket).*)$",
		"--- PASS: TestNormalProxyTransportWebSocketHardLimitMigratesBeforeLeak ",
	} {
		if !strings.Contains(ciContents, required) {
			t.Fatalf("main CI must preserve release qualification %q", required)
		}
	}
	if !strings.Contains(ciContents, "ci-${{ github.event_name }}-${{ github.ref }}-${{ inputs.windows_only }}") {
		t.Fatal("diagnostic dispatches must not cancel qualifying main push CI")
	}
}

func TestValidateCodexReleaseRejectsInvalidSystemAuthBeforeStatusOrBuild(t *testing.T) {
	repositoryRoot := validateCodexReleaseRepositoryRoot(t)
	home := t.TempDir()
	writeValidateCodexReleaseAuth(t, filepath.Join(home, ".codex", "auth.json"), 0o600)
	decoy := filepath.Join(t.TempDir(), "decoy-codex-home")

	malformed := filepath.Join(t.TempDir(), "malformed-auth.json")
	if err := os.WriteFile(malformed, []byte(`{"account_id":"fixture-private-value",`), 0o600); err != nil {
		t.Fatal(err)
	}
	unreadable := filepath.Join(t.TempDir(), "unreadable-auth.json")
	writeValidateCodexReleaseAuth(t, unreadable, 0o600)
	denyFixtureRead(t, unreadable)
	if file, err := os.Open(unreadable); err == nil {
		_ = file.Close()
		unreadable = ""
	}

	fixtures := []struct {
		name string
		path string
		want string
	}{
		{name: "relative", path: "relative-auth.json", want: "auth file must be absolute"},
		{name: "directory", path: t.TempDir(), want: "auth file must be a regular file"},
		{name: "malformed", path: malformed, want: "cannot decode routing account"},
	}
	if unreadable != "" {
		fixtures = append(fixtures, struct {
			name string
			path string
			want string
		}{name: "unreadable", path: unreadable, want: "auth file must be readable"})
	}

	check := func(t *testing.T, route, client, want string) {
		t.Helper()
		_, events, err := runValidateCodexReleaseShellWithNormalAuth(t, repositoryRoot, home, decoy, route, client)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("validate-codex-release = %v, want %q", err, want)
		}
		if strings.Contains(err.Error(), "jq:") || strings.Contains(err.Error(), "fixture-private-value") {
			t.Fatal("auth failure exposed reader diagnostics or file content")
		}
		if events != "" {
			t.Fatalf("invalid auth performed status or build work:\n%s", events)
		}
	}
	for _, fixture := range fixtures {
		t.Run(fixture.name, func(t *testing.T) {
			check(t, fixture.path, "", fixture.want)
		})
		t.Run("normal_client_"+fixture.name, func(t *testing.T) {
			want := "normal client " + fixture.want
			if fixture.name == "malformed" {
				want = "cannot decode normal client account"
			}
			check(t, "", fixture.path, want)
		})
	}
}

func validateCodexReleaseRepositoryRoot(t *testing.T) string {
	t.Helper()
	repositoryRoot, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	return repositoryRoot
}

func writeValidateCodexReleaseAuth(t *testing.T, path string, mode os.FileMode) {
	writeValidateCodexReleaseAuthForAccount(t, path, "caller-account", mode)
}

func writeValidateCodexReleaseAuthForAccount(t *testing.T, path, accountID string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf("{\"tokens\":{\"account_id\":%q}}\n", accountID)
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
}

func runValidateCodexReleaseShell(t *testing.T, repositoryRoot, home, codexHome, explicitAuth string) (string, string, error) {
	return runValidateCodexReleaseShellOmittingTest(t, repositoryRoot, home, codexHome, explicitAuth, "")
}

func runValidateCodexReleaseShellOmittingTest(t *testing.T, repositoryRoot, home, codexHome, explicitAuth, omittedTest string) (string, string, error) {
	return runValidateCodexReleaseShellOptions(t, repositoryRoot, home, codexHome, explicitAuth, "", omittedTest)
}

func runValidateCodexReleaseShellWithNormalAuth(t *testing.T, repositoryRoot, home, codexHome, explicitAuth, normalAuth string) (string, string, error) {
	return runValidateCodexReleaseShellOptions(t, repositoryRoot, home, codexHome, explicitAuth, normalAuth, "")
}

func runValidateCodexReleaseShellOptions(t *testing.T, repositoryRoot, home, codexHome, explicitAuth, normalAuth, omittedTest string, extraEnvironment ...string) (string, string, error) {
	t.Helper()
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	if err := os.Mkdir(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(home, ".config", "cq", "proxy.json")
	if _, err := os.Stat(configPath); errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(filepath.Dir(configPath), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(configPath, []byte("{}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeValidateCodexReleaseAuthForAccount(t,
		filepath.Join(home, "CodexBar", "managed-codex-homes", "fresh", "auth.json"),
		"missing-age-account", 0o600)
	jq, err := exec.LookPath("jq")
	if err != nil {
		t.Fatal("jq is required for release validation shell tests")
	}
	authCapture := filepath.Join(root, "auth-capture")
	eventsPath := filepath.Join(root, "events")

	commands := map[string]string{
		"jq":    "#!/bin/sh\nexec \"$CQ_TEST_JQ\" \"$@\"\n",
		"sleep": "#!/bin/sh\nexit 0\n",
		"uname": "#!/bin/sh\nprintf 'Darwin\\n'\n",
		"git": `#!/bin/sh
case "$*" in
  "rev-parse --show-toplevel") printf '%s\n' "$CQ_TEST_REPOSITORY_ROOT" ;;
  "status --porcelain=v1 --untracked-files=all") ;;
  "rev-parse HEAD") printf '1111111111111111111111111111111111111111\n' ;;
  "describe --tags --abbrev=0 --match v[0-9]*.[0-9]*.[0-9]*") printf 'v0.24.19\n' ;;
  *) printf 'unexpected git arguments: %s\n' "$*" >&2; exit 97 ;;
esac
`,
		"gh": `#!/bin/sh
case "$1" in
  repo) printf 'owner/repository\n' ;;
  api)
    for argument in "$@"; do
      case "$argument" in state=*) printf 'status=%s\n' "${argument#state=}" >>"$CQ_TEST_EVENTS" ;; esac
    done
    ;;
  *) printf 'unexpected gh arguments: %s\n' "$*" >&2; exit 97 ;;
esac
`,
		"go": `#!/bin/sh
case "$1" in
  run)
    printf 'go-run\n' >>"$CQ_TEST_EVENTS"
    printf 'provenance\n'
    ;;
  build) printf 'build\n' >>"$CQ_TEST_EVENTS" ;;
  test)
	printf 'acceptance-executable=%s\n' "$CQ_CODEX_ACCEPTANCE_EXECUTABLE" >>"$CQ_TEST_EVENTS"
	printf 'egress-port=%s\n' "$CQ_CODEX_LIVE_EGRESS_PORT" >>"$CQ_TEST_EVENTS"
	printf 'routing-account=%s\n' "$CQ_CODEX_LIVE_ROUTING_ACCOUNT_ID" >>"$CQ_TEST_EVENTS"
	[ "${CQ_RUN_CODEX_TASK_AFFINITY_ACCEPTANCE:-}" = 1 ] || {
	  printf 'hard-limit failover opt-in missing\n' >&2
	  exit 96
	}
	[ "${CQ_RUN_CODEX_LIVE_LATENCY_ACCEPTANCE:-}" = 1 ] || {
	  printf 'live latency opt-in missing\n' >&2
	  exit 96
	}
    printf 'test\n' >>"$CQ_TEST_EVENTS"
	printf 'normal-client-auth=%s\n' "$CQ_CODEX_RELEASE_NORMAL_CLIENT_AUTH_FILE" >>"$CQ_TEST_EVENTS"
    printf '%s\n' "$CQ_CODEX_LIVE_AUTH_FILE" >"$CQ_TEST_AUTH_CAPTURE"
	for release_test in \
		TestCodexInstalledNormalPassesThroughLiveUpstream \
		TestCodexInstalledNormalContinuesAfterLiveToolCall \
		TestCodexInstalledRescuePassesThroughLiveUpstream \
		TestCodexInstalledLiveRescueTaskResumesInNormal \
		TestCodexInstalledTaskAffinityUsesHardLimitOnlyFailover \
		TestCodexExactExecutableNormalPassesThroughLiveUpstream \
		TestCodexExactExecutableDegradedRescuePassesThroughLiveUpstream \
		TestCodexLiveProxyLatencyMatchesDirect
	do
		case "$*" in *"$release_test"*) ;; *) continue ;; esac
		printf 'attempt=%s\n' "$release_test" >>"$CQ_TEST_EVENTS"
		if [ "$release_test" = "${CQ_TEST_FLAKY_TEST:-}" ] &&
		   { [ "${CQ_TEST_PERSIST_FAILURE:-}" = 1 ] || [ ! -f "$CQ_TEST_AUTH_CAPTURE.failed" ]; }; then
			: >"$CQ_TEST_AUTH_CAPTURE.failed"
			printf '%s\n' "    fixture.go:42: $CQ_TEST_FAILURE" "--- FAIL: $release_test (0.01s)"
			exit 1
		fi
		[ "$release_test" = "$CQ_TEST_OMIT_RELEASE_TEST" ] || printf '%s\n' "--- PASS: $release_test (0.01s)"
	done
    ;;
  *) printf 'unexpected go arguments: %s\n' "$*" >&2; exit 97 ;;
esac
`,
		"lsof": `#!/bin/sh
if [ "${CQ_TEST_LIVE_LISTENER:-}" = 1 ]; then
 printf 'listener-args=%s\n' "$*" >>"$CQ_TEST_EVENTS"
 printf '12345\n'
fi
`,
		"cq": `#!/bin/sh
case "$*" in
 "--refresh check codex --json")
  if [ -n "${CQ_TEST_CODEX_USAGE_JSON:-}" ]; then
    printf '%s\n' "$CQ_TEST_CODEX_USAGE_JSON"
    exit 0
  fi
  cat <<'JSON'
{"providers":[{"id":"codex","results":[{"account_id":"caller-account","status":"ok","cache_age_s":0,"windows":{"7d":{"remaining_pct":90}}},{"account_id":"exhausted-account","status":"exhausted","cache_age_s":0,"windows":{"7d":{"remaining_pct":0}}},{"account_id":"missing-age-account","status":"ok","windows":{"7d":{"remaining_pct":100}}},{"account_id":"null-age-account","status":"ok","cache_age_s":null,"windows":{"7d":{"remaining_pct":100}}},{"account_id":"negative-age-account","status":"ok","cache_age_s":-1,"windows":{"7d":{"remaining_pct":100}}},{"account_id":"stale-account","status":"ok","cache_age_s":61,"windows":{"7d":{"remaining_pct":99}}},{"account_id":"healthy-routing-account","status":"ok","cache_age_s":0,"windows":{"7d":{"remaining_pct":72}}}]}]}
JSON
  ;;
 "proxy rescue status --port 4567")
  printf 'rescue-args=%s\n' "$*" >>"$CQ_TEST_EVENTS"
  printf '{"mode":"normal"}\n'
  ;;
 *) printf 'unexpected rescue status target\n' >&2; exit 97 ;;
esac
`,
	}
	if runtime.GOOS == "windows" {
		// Native jq otherwise writes CRLF into POSIX command substitutions.
		commands["jq"] = "#!/bin/sh\nexec \"$CQ_TEST_JQ\" --binary \"$@\"\n"
	}
	for name, body := range commands {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0o700); err != nil {
			t.Fatal(err)
		}
	}

	env := []string{
		"PATH=" + shellPath(bin) + ":/usr/bin:/bin",
		"HOME=" + shellPath(home),
		"CODEX_HOME=" + shellPath(codexHome),
		"CQ_TEST_REPOSITORY_ROOT=" + shellPath(repositoryRoot),
		"CQ_TEST_AUTH_CAPTURE=" + shellPath(authCapture),
		"CQ_TEST_EVENTS=" + shellPath(eventsPath),
		"CQ_TEST_JQ=" + shellPath(jq),
		"CQ_RELEASE_VALIDATION_VERSION=0.24.20",
		"CQ_CODEX_ACCEPTANCE_EXECUTABLE=/usr/bin/true",
		"CQ_CODEXBAR_LIVE_ROOT=" + shellPath(filepath.Join(home, "CodexBar")),
		"CQ_TEST_OMIT_RELEASE_TEST=" + omittedTest,
	}
	if explicitAuth != "" {
		env = append(env, "CQ_CODEX_LIVE_AUTH_FILE="+shellPath(explicitAuth))
	}
	if normalAuth != "" {
		env = append(env, "CQ_CODEX_RELEASE_NORMAL_CLIENT_AUTH_FILE="+shellPath(normalAuth))
	}

	env = append(env, extraEnvironment...)
	command := releaseScript(t, repositoryRoot, "validate-codex-release")
	command.Dir = repositoryRoot
	command.Env = env
	output, err := command.CombinedOutput()
	authBytes, authErr := os.ReadFile(authCapture)
	if authErr != nil && !errors.Is(authErr, os.ErrNotExist) {
		t.Fatal(authErr)
	}
	eventBytes, eventErr := os.ReadFile(eventsPath)
	if eventErr != nil && !errors.Is(eventErr, os.ErrNotExist) {
		t.Fatal(eventErr)
	}
	if err != nil {
		err = fmt.Errorf("%w: %s", err, output)
	}
	return strings.TrimSpace(string(authBytes)), string(eventBytes), err
}

func TestValidateCodexReleaseSelectedConfiguredEgressPort(t *testing.T) {
	repositoryRoot := validateCodexReleaseRepositoryRoot(t)
	for _, tt := range []struct {
		name, configuration, override, want string
		invalid                             bool
	}{
		{name: "missing", configuration: `{}`, want: "19280"},
		{name: "null", configuration: `{"port":null}`, want: "19280"},
		{name: "configured", configuration: `{"port":4567}`, want: "4567"},
		{name: "explicit", configuration: `{"port":4567}`, override: "5678", want: "5678"},
		{name: "boolean", configuration: `{"port":false}`, invalid: true},
		{name: "string", configuration: `{"port":"4567"}`, invalid: true},
		{name: "fraction", configuration: `{"port":4567.5}`, invalid: true},
		{name: "out of range", configuration: `{"port":65536}`, invalid: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			home := t.TempDir()
			writeValidateCodexReleaseAuth(t, filepath.Join(home, ".codex", "auth.json"), 0o600)
			configuration := filepath.Join(home, ".config", "cq", "proxy.json")
			writeValidateCodexReleaseAuth(t, configuration, 0o600)
			if err := os.WriteFile(configuration, []byte(tt.configuration), 0o600); err != nil {
				t.Fatal(err)
			}
			var extraEnvironment []string
			if tt.override != "" {
				extraEnvironment = append(extraEnvironment, "CQ_CODEX_LIVE_EGRESS_PORT="+tt.override)
			}
			_, events, err := runValidateCodexReleaseShellOptions(t, repositoryRoot, home, t.TempDir(), "", "", "", extraEnvironment...)
			if tt.invalid {
				if err == nil || events != "" {
					t.Fatal("invalid configured port reached validation")
				}
				return
			}
			if err != nil || !strings.Contains(events, "egress-port="+tt.want+"\n") {
				t.Fatalf("selected port=%q err=%v events=%q", tt.want, err, events)
			}
		})
	}
}

func TestValidateCodexReleaseSnapshotUsedSelectedLiveInstance(t *testing.T) {
	repositoryRoot := validateCodexReleaseRepositoryRoot(t)
	home := t.TempDir()
	writeValidateCodexReleaseAuth(t, filepath.Join(home, ".codex", "auth.json"), 0o600)
	_, events, err := runValidateCodexReleaseShellOptions(t, repositoryRoot, home, t.TempDir(), "", "", "",
		"CQ_CODEX_LIVE_EGRESS_PORT=4567", "CQ_TEST_LIVE_LISTENER=1")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(events, "rescue-args=proxy rescue status --port 4567\n") != 2 || strings.Count(events, "listener-args=-nP -tiTCP:4567 -sTCP:LISTEN\n") != 2 {
		t.Fatalf("snapshot did not preserve selected instance: %q", events)
	}
}
