package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/fsutil"
	"github.com/jacobcxdev/cq/internal/platformcredits"
	"github.com/jacobcxdev/cq/internal/proxy"
	"github.com/jacobcxdev/cq/internal/resetcoord"
	"github.com/jacobcxdev/cq/internal/userdirs"
)

type fallbackTestHTTP func(*http.Request) (*http.Response, error)

func (fn fallbackTestHTTP) Do(req *http.Request) (*http.Response, error) { return fn(req) }

type fallbackTestLedger struct {
	reserve func(resetcoord.APICreditReserveRequest) error
	settle  func(resetcoord.APICreditSettleRequest) error
}

func (l fallbackTestLedger) ReserveAPICredit(_ context.Context, request resetcoord.APICreditReserveRequest) error {
	return l.reserve(request)
}

func (l fallbackTestLedger) SettleAPICredit(_ context.Context, request resetcoord.APICreditSettleRequest) error {
	return l.settle(request)
}

func TestOpenAIAPIFallbackReservesBeforeDispatch(t *testing.T) {
	now := time.Unix(1_795_000_000, 0)
	for _, test := range []struct {
		name                        string
		balance                     int64
		age                         time.Duration
		reject, badCount, ambiguous bool
		want                        string
		status                      int
	}{
		{name: "success", balance: 1000, want: "count,reserve,dispatch,settle", status: 200},
		{name: "shared credit unavailable", balance: 1000, reject: true, want: "count,reserve"},
		{name: "input count unavailable", balance: 1000, badCount: true, want: "count"},
		{name: "credit insufficient", balance: 100, want: "count"},
		{name: "no credit"},
		{name: "balance stale", balance: 1000, age: time.Minute + time.Second},
		{name: "ambiguous charge", balance: 1000, ambiguous: true, want: "count,reserve,dispatch", status: 502},
	} {
		t.Run(test.name, func(t *testing.T) {
			var calls []string
			var reservation resetcoord.APICreditReserveRequest
			const instance = "instance-test"
			fallback := openAIAPIFallback{
				accounts: []openAIAPIFallbackAccount{{Profile: "personal", ProjectID: "proj_a"}},
				readKey:  func(string) (string, error) { return "sk-proj-test", nil },
				readBalance: func(context.Context, string) (platformcredits.Reading, error) {
					return platformcredits.Reading{
						Organization: "org-test", AvailableMicros: test.balance, ObservedAt: now.Add(-test.age), ExpiresAt: now.Add(time.Hour),
					}, nil
				},
				now: func() time.Time { return now },
				authority: func() (openAIAPICreditLedger, string, error) {
					return fallbackTestLedger{
						reserve: func(request resetcoord.APICreditReserveRequest) error {
							calls = append(calls, "reserve")
							reservation = request
							if request.Organisation != resetcoord.APICreditOrganisation(instance, "org-test") || request.CostMicros != 410 || request.AvailableMicros != test.balance || len(request.RequestID) != 32 || !strings.HasPrefix(request.RequestID, fmt.Sprintf("%012x", now.Unix())) || request.ObservedAt != now.Unix() || request.ExpiresAt != now.Add(time.Hour).Unix() {
								t.Fatalf("reservation = %+v", request)
							}
							if test.reject {
								return errors.New("concurrent reservation")
							}
							return nil
						},
						settle: func(request resetcoord.APICreditSettleRequest) error {
							calls = append(calls, "settle")
							if request.RequestID != reservation.RequestID || request.Organisation != reservation.Organisation || request.CostMicros != 130 {
								t.Fatalf("settlement = %+v", request)
							}
							return nil
						},
					}, instance, nil
				},
				client: fallbackTestHTTP(func(req *http.Request) (*http.Response, error) {
					if req.Method != "POST" || req.URL.Host != "api.openai.com" || req.Header.Get("Authorization") != "Bearer sk-proj-test" || req.Header.Get("OpenAI-Organization") != "org-test" || req.Header.Get("OpenAI-Project") != "proj_a" || req.GetBody != nil {
						t.Fatal("unscoped public API request")
					}
					var body string
					switch req.URL.Path {
					case "/v1/responses/input_tokens":
						calls = append(calls, "count")
						body = `{"object":"response.input_tokens","input_tokens":100}`
						if test.badCount {
							body = `{"input_tokens":100}`
						}
					case "/v1/responses":
						calls = append(calls, "dispatch")
						if test.ambiguous {
							return nil, errors.New("upstream disconnected")
						}
						body = `{"status":"completed","model":"gpt-6.2-sol","service_tier":"default","usage":{"input_tokens":40,"output_tokens":3}}`
					default:
						t.Fatalf("unexpected public path %s", req.URL.Path)
					}
					return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
				}),
			}
			response, err := fallback.send(context.Background(), []byte(`{"model":"gpt-6.2-sol","input":"hello","max_output_tokens":16}`))
			if test.status == 0 {
				if response != nil || err == nil {
					t.Fatal("uncertain credit must decline paid fallback")
				}
			} else {
				if response == nil || response.StatusCode != test.status || err != nil {
					t.Fatalf("response=%v err=%v", response, err)
				}
				if _, err := io.Copy(io.Discard, response.Body); err != nil {
					t.Fatal(err)
				}
				if err := response.Body.Close(); err != nil {
					t.Fatal(err)
				}
			}
			if got := strings.Join(calls, ","); got != test.want {
				t.Fatalf("calls = %q, want %q", got, test.want)
			}
		})
	}
}

func TestOpenAIAPIFallbackStreamingSettlement(t *testing.T) {
	completed := `{"type":"response.completed","response":{"status":"completed","model":"gpt-6.2-sol","service_tier":"default","usage":{"input_tokens":40,"output_tokens":3}}}`
	for _, test := range []struct {
		name, stream string
		settle       bool
	}{
		{"completed", "data: " + completed + "\n\n", true},
		{"truncated", "data: " + completed + "\n", false},
		{"duplicate", "data: " + completed + "\n\ndata: " + completed + "\n\n", false},
		{"errored", "data: {\"type\":\"error\",\"code\":\"server_error\"}\n\n", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			settled := 0
			body := &openAIAPIFallbackBody{
				source: io.NopCloser(strings.NewReader(test.stream)),
				model:  "gpt-6.2-sol",
				parser: proxy.NewCodexSSEParser(0),
				onUsage: func(input, output int64) {
					settled++
					if input != 40 || output != 3 {
						t.Fatalf("usage = %d input and %d output", input, output)
					}
				},
			}
			if _, err := io.Copy(io.Discard, body); err != nil {
				t.Fatal(err)
			}
			if err := body.Close(); err != nil {
				t.Fatal(err)
			}
			if err := body.Close(); err != nil {
				t.Fatal(err)
			}
			if (settled == 1) != test.settle || settled > 1 {
				t.Fatalf("settled %d times, expected settlement %v", settled, test.settle)
			}
		})
	}
}

func TestOpenAIAPIFallbackConfiguration(t *testing.T) {
	for _, test := range []struct {
		name, settings      string
		configured, invalid bool
	}{
		{name: "absent"},
		{name: "disabled", settings: `{"accounts":[]}`},
		{name: "configured", settings: `{"accounts":[{"profile":"personal","project_id":"proj_personal"},{"profile":"other","project_id":"proj_other"}]}`, configured: true},
		{name: "traversal", settings: `{"accounts":[{"profile":"../key","project_id":"proj_personal"}]}`, invalid: true},
		{name: "duplicate", settings: `{"accounts":[{"profile":"personal","project_id":"proj_personal"},{"profile":"personal","project_id":"proj_other"}]}`, invalid: true},
		{name: "inline key", settings: `{"accounts":[{"profile":"personal","project_id":"proj_personal","key":"placeholder"}]}`, invalid: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			config := filepath.Join(t.TempDir(), "config")
			fsys := testPlatformCreditFS(t, config)
			if err := fsutil.EnsureSecureDirectory(fsys, config); err != nil {
				t.Fatal(err)
			}
			if test.settings != "" {
				if err := fsutil.SecureAtomicWrite(fsys, filepath.Join(config, "openai-api-fallback.json"), []byte(test.settings)); err != nil {
					t.Fatal(err)
				}
			}
			fallback, err := configuredOpenAIAPIFallback(fsys, userdirs.Roots{Config: config}, "test", "darwin")
			if (fallback != nil) != test.configured || (err != nil) != test.invalid {
				t.Fatalf("configured=%v err=%v", fallback != nil, err)
			}
		})
	}
}

func TestOpenAIAPIFallbackCredentialDirectory(t *testing.T) {
	const (
		valid     = `{"accounts":[{"profile":"personal","project_id":"proj_personal"}]}`
		legacyKey = "sk-proj-legacy_fixture"
		stateKey  = "sk-proj-state_fixture"
		disabled  = `{"accounts":[]}`
		invalid   = `{"accounts":`
	)
	for _, test := range []struct {
		name, goos                    string
		configSettings, stateSettings string
		configKey, stateKey, wantKey  string
		unsafeState, unsafeConfig     bool
		disabled, invalid             bool
	}{
		{name: "Windows state takes priority", goos: "windows", configSettings: valid, stateSettings: valid, configKey: legacyKey, stateKey: stateKey, wantKey: stateKey},
		{name: "Windows legacy pair if state settings are missing", goos: "windows", configSettings: valid, configKey: legacyKey, stateKey: stateKey, wantKey: legacyKey},
		{name: "Windows state settings never use a legacy key", goos: "windows", configSettings: valid, stateSettings: valid, configKey: legacyKey},
		{name: "Windows disabled state shadows legacy", goos: "windows", configSettings: valid, stateSettings: disabled, disabled: true},
		{name: "Windows malformed state shadows legacy", goos: "windows", configSettings: valid, stateSettings: invalid, invalid: true},
		{name: "Windows unsafe state must not enable legacy", goos: "windows", configSettings: valid, stateSettings: valid, unsafeState: true, invalid: true},
		{name: "Windows state independent of unsafe roaming config", goos: "windows", configSettings: valid, stateSettings: valid, unsafeConfig: true, stateKey: stateKey, wantKey: stateKey},
		{name: "Linux keeps the config location", goos: "linux", configSettings: valid, stateSettings: valid, configKey: legacyKey, stateKey: stateKey, wantKey: legacyKey},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			roots := userdirs.Roots{Config: filepath.Join(root, "config"), State: filepath.Join(root, "state")}
			fsys := testPlatformCreditFS(t, roots.Config)
			writeInputs := func(dir, settings, key string) {
				if err := fsutil.EnsureSecureDirectory(fsys, dir); err != nil {
					t.Fatal(err)
				}
				for name, value := range map[string]string{"openai-api-fallback.json": settings, "openai-api-personal.key": key} {
					if value != "" {
						if err := fsutil.SecureAtomicWrite(fsys, filepath.Join(dir, name), []byte(value)); err != nil {
							t.Fatal(err)
						}
					}
				}
			}
			writeInputs(roots.Config, test.configSettings, test.configKey)
			writeInputs(roots.State, test.stateSettings, test.stateKey)
			if test.unsafeState {
				if err := fsys.Chmod(filepath.Join(roots.State, "openai-api-fallback.json"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if test.unsafeConfig {
				if err := fsys.Chmod(roots.Config, 0o755); err != nil {
					t.Fatal(err)
				}
			}

			fallback, err := configuredOpenAIAPIFallback(fsys, roots, "test", test.goos)
			if (err != nil) != test.invalid || (fallback == nil) != (test.invalid || test.disabled) {
				t.Fatalf("configured=%v err=%v", fallback != nil, err)
			}
			if fallback == nil {
				return
			}
			key, err := fallback.readKey("personal")
			if key != test.wantKey || (err == nil) != (test.wantKey != "") {
				t.Fatalf("got fixture key from the wrong directory or unexpected secure-read error: %v", err)
			}
		})
	}
}

func TestOpenAIAPIFallbackDiscoversConnectedPlatformProfiles(t *testing.T) {
	root := t.TempDir()
	roots := userdirs.Roots{Config: filepath.Join(root, "config"), State: filepath.Join(root, "state")}
	fsys := testPlatformCreditFS(t, roots.Config)
	if err := fsutil.EnsureSecureDirectory(fsys, roots.Config); err != nil {
		t.Fatal(err)
	}
	profileDir := filepath.Join(roots.State, "platform-credits", "profile-icloud")
	if err := fsutil.EnsureSecureDirectory(fsys, profileDir); err != nil {
		t.Fatal(err)
	}
	if err := fsutil.SecureAtomicWrite(fsys, filepath.Join(profileDir, "account.json"), []byte(`{"organization":"org-icloud","project_id":"proj_icloud"}`)); err != nil {
		t.Fatal(err)
	}

	fallback, err := configuredOpenAIAPIFallback(fsys, roots, "test", "darwin")
	if err != nil || fallback == nil {
		t.Fatalf("expected connected platform profile to enable fallback, got fallback=%v err=%v", fallback, err)
	}
	if len(fallback.accounts) != 1 || fallback.accounts[0].Profile != "icloud" || fallback.accounts[0].ProjectID != "proj_icloud" {
		t.Fatalf("unexpected discovered accounts: %+v", fallback.accounts)
	}

	// Explicit empty openai-api-fallback.json still disables fallback.
	if err := fsutil.SecureAtomicWrite(fsys, filepath.Join(roots.Config, "openai-api-fallback.json"), []byte(`{"accounts":[]}`)); err != nil {
		t.Fatal(err)
	}
	disabled, err := configuredOpenAIAPIFallback(fsys, roots, "test", "darwin")
	if err != nil || disabled != nil {
		t.Fatalf("expected explicit empty config to disable fallback, got fallback=%v err=%v", disabled, err)
	}
}

func TestOpenAIAPIFallbackLazilyProvisionsLegacyProfile(t *testing.T) {
	root := t.TempDir()
	roots := userdirs.Roots{Config: filepath.Join(root, "config"), State: filepath.Join(root, "state")}
	fsys := testPlatformCreditFS(t, roots.Config)
	profileDir := filepath.Join(roots.State, "platform-credits", "profile-icloud")
	if err := fsutil.EnsureSecureDirectory(fsys, profileDir); err != nil {
		t.Fatal(err)
	}
	if err := fsutil.SecureAtomicWrite(fsys, filepath.Join(profileDir, "account.json"), []byte(`{"organization":"org-icloud"}`)); err != nil {
		t.Fatal(err)
	}

	var storedKey string
	var provisionCalls int
	profiles := platformCreditProfiles{
		fs:   fsys,
		root: filepath.Join(roots.State, "platform-credits"),
		loadSession: func(scope string) (string, error) {
			if scope != "icloud/org-icloud" {
				t.Fatalf("unexpected session scope %q", scope)
			}
			return `{"version":1,"billing":"sess-valid-1234567890"}`, nil
		},
		loadAPIKey: func(scope string) (string, error) {
			if storedKey == "" {
				return "", errors.New("not found")
			}
			return storedKey, nil
		},
		storeAPIKey: func(scope, key string) error {
			if scope != "icloud/org-icloud" {
				t.Fatalf("unexpected api key scope %q", scope)
			}
			storedKey = key
			return nil
		},
		provisionKey: func(_ context.Context, org, session, _ string, _ []platformcredits.PlatformProject) (platformcredits.ProvisionedAPIKey, error) {
			provisionCalls++
			if org != "org-icloud" || session != "sess-valid-1234567890" {
				t.Fatalf("unexpected provision args org=%q session=%q", org, session)
			}
			return platformcredits.ProvisionedAPIKey{ProjectID: "proj_auto123", Key: "sk-proj-provisioned123"}, nil
		},
	}

	accounts := discoverConnectedPlatformFallbackAccounts(profiles)
	if len(accounts) != 1 || accounts[0].Profile != "icloud" || accounts[0].ProjectID != "" {
		t.Fatalf("expected legacy profile to be discovered, got %+v", accounts)
	}
	fallback := newKeychainOpenAIAPIFallback(accounts, profiles, roots, "test")
	resolved, key, err := fallback.resolveAccount(context.Background(), accounts[0])
	if err != nil || resolved.ProjectID != "proj_auto123" || key != "sk-proj-provisioned123" || provisionCalls != 1 {
		t.Fatalf("resolveAccount = (%+v, %q, %v), provisionCalls=%d", resolved, key, err, provisionCalls)
	}
	// Second call reuses the cached project ID and stored Keychain key without re-provisioning.
	resolved2, key2, err := fallback.resolveAccount(context.Background(), accounts[0])
	if err != nil || resolved2.ProjectID != "proj_auto123" || key2 != "sk-proj-provisioned123" || provisionCalls != 1 {
		t.Fatalf("second resolveAccount = (%+v, %q, %v), provisionCalls=%d", resolved2, key2, err, provisionCalls)
	}
	persisted, err := loadPlatformCreditAccount(fsys, filepath.Join(profileDir, "account.json"))
	if err != nil || persisted.ProjectID != "proj_auto123" {
		t.Fatalf("expected persisted project_id, got %+v err=%v", persisted, err)
	}
}
