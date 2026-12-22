package proxy

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/jacobcxdev/cq/internal/fsutil"
	codex "github.com/jacobcxdev/cq/internal/provider/codex"
	"github.com/jacobcxdev/cq/internal/userdirs"
)

func proxyConfigTestPaths(t *testing.T) DefaultPaths {
	t.Helper()
	root := t.TempDir()
	protectProxyConfigTestRoot(t, root)
	return PathsForRoots(userdirs.Roots{
		Config: filepath.Join(root, "config"),
		State:  filepath.Join(root, "state"),
	})
}

func saveProxyTestConfig(t *testing.T, paths DefaultPaths, cfg *Config) error {
	t.Helper()
	fsys, err := fsutil.NewPrivateDestinationFileSystem(paths.RescueBootstrap)
	if err != nil {
		t.Fatal(err)
	}
	return SaveConfigForPaths(cfg, paths, fsys)
}

func TestPathsForRootsSeparatesCQOwnedData(t *testing.T) {
	roots := userdirs.Roots{
		Config:  "/cq/config",
		State:   "/cq/state",
		Cache:   "/cq/cache",
		Runtime: "/cq/runtime",
		Logs:    "/cq/logs",
	}
	want := DefaultPaths{
		ConfigFile:      filepath.Join("/cq/config", "proxy.json"),
		RescueBootstrap: filepath.Join("/cq/state", "proxy-rescue.json"),
		StateDir:        "/cq/state",
		CacheDir:        "/cq/cache",
		RuntimeDir:      "/cq/runtime",
		LogsDir:         "/cq/logs",
	}
	if got := PathsForRoots(roots); got != want {
		t.Fatalf("PathsForRoots() = %#v, want %#v", got, want)
	}
}

func TestSaveConfigSeparatesNormalAndRescueRoots(t *testing.T) {
	paths := proxyConfigTestPaths(t)
	resilienceRoot := filepath.Join(t.TempDir(), "resilience")
	if err := saveProxyTestConfig(t, paths, &Config{
		LocalToken:              "local-token",
		ClaudeUpstream:          DefaultUpstream,
		CodexUpstream:           DefaultCodexUpstream,
		CodexLeaseRetentionDays: 7,
		ProxyResilienceStateDir: resilienceRoot,
	}); err != nil {
		t.Fatal(err)
	}

	for _, path := range []string{paths.ConfigFile, paths.RescueBootstrap} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("expected %s: %v", path, err)
		}
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(paths.ConfigFile), "proxy-rescue.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("legacy rescue path exists: %v", err)
	}
}

func TestRescueBootstrapWithoutConfiguredRoot(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		want string
	}{
		{"unset", `{"local_token":"synthetic"}`, "cq proxy policy initialise --state-root DIR"},
		{"empty", `{"local_token":"synthetic","proxy_resilience_state_dir":""}`, "cq proxy policy initialise --state-root DIR"},
		{"relative", `{"local_token":"synthetic","proxy_resilience_state_dir":"relative"}`, "bootstrap state root invalid"},
		{"malformed", `{"local_token":"synthetic","proxy_resilience_state_dir":42}`, "parse proxy config"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			paths := proxyConfigTestPaths(t)
			if err := os.MkdirAll(filepath.Dir(paths.ConfigFile), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(paths.ConfigFile, []byte(tc.body), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := loadProxyRescueBootstrapConfig(paths); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected %q, got %v", tc.want, err)
			}
			if _, err := os.Stat(paths.RescueBootstrap); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("unexpected rescue bootstrap: %v", err)
			}
		})
	}
}

func TestLoadExistingConfigDoesNotCreateMissingState(t *testing.T) {
	paths := proxyConfigTestPaths(t)
	if _, err := LoadConfigFile(paths.ConfigFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("error = %v", err)
	}
	if _, err := os.Stat(filepath.Dir(paths.ConfigFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("config directory created: %v", err)
	}
}

func TestRescueBootstrapSurvivesInvalidNormalConfig(t *testing.T) {
	paths := proxyConfigTestPaths(t)
	stateRoot := filepath.Join(t.TempDir(), "resilience")
	if err := saveProxyTestConfig(t, paths, &Config{
		LocalToken:              "local-token",
		ClaudeUpstream:          DefaultUpstream,
		CodexUpstream:           DefaultCodexUpstream,
		CodexLeaseRetentionDays: 7,
		ProxyResilienceStateDir: stateRoot,
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths.ConfigFile, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfigFile(paths.ConfigFile); err == nil {
		t.Fatal("invalid normal config loaded")
	}
	bootstrap, err := loadProxyRescueBootstrapConfig(paths)
	if err != nil {
		t.Fatal(err)
	}
	if bootstrap.LocalToken != "local-token" || bootstrap.StateRoot != stateRoot || bootstrap.Port != DefaultPort {
		t.Fatalf("bootstrap = %#v", bootstrap)
	}
}

func TestRescueBootstrapMissingIsNonCreating(t *testing.T) {
	paths := proxyConfigTestPaths(t)
	if _, err := loadProxyRescueBootstrapConfig(paths); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("error = %v", err)
	}
	if _, err := os.Stat(paths.StateDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("bootstrap load created state: %v", err)
	}
}

func TestConfigDiagnosticsLogJSONRoundTrip(t *testing.T) {
	cfg := Config{
		Port:           DefaultPort,
		ClaudeUpstream: DefaultUpstream,
		CodexUpstream:  DefaultCodexUpstream,
		LocalToken:     "tok",
		DiagnosticsLog: "/tmp/cq-routes.jsonl",
	}
	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}

	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatal(err)
	}
	if string(raw["diagnostics_log"]) != `"/tmp/cq-routes.jsonl"` {
		t.Fatalf("diagnostics_log = %s, want configured path in %s", raw["diagnostics_log"], data)
	}

	var roundTrip Config
	if err := json.Unmarshal(data, &roundTrip); err != nil {
		t.Fatal(err)
	}
	if roundTrip.DiagnosticsLog != cfg.DiagnosticsLog {
		t.Fatalf("DiagnosticsLog = %q, want %q", roundTrip.DiagnosticsLog, cfg.DiagnosticsLog)
	}
}

func TestConfigCodexWindowPrimingDefaultsDisabled(t *testing.T) {
	var cfg Config
	if err := json.Unmarshal([]byte(`{"local_token":"tok"}`), &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.CodexWindowPriming.Enabled || len(cfg.CodexWindowPriming.ModelOverrides) != 0 {
		t.Fatalf("priming default = %+v", cfg.CodexWindowPriming)
	}
}

func TestConfigCodexWindowPrimingRoundTrip(t *testing.T) {
	cfg := Config{
		LocalToken: "tok", ClaudeUpstream: DefaultUpstream, CodexUpstream: DefaultCodexUpstream,
		CodexWindowPriming: CodexWindowPrimingConfig{
			Enabled: true, ModelOverrides: map[string]string{"codex_spark": "gpt-5.3-codex-spark"},
		},
	}
	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	var roundTrip Config
	if err := json.Unmarshal(data, &roundTrip); err != nil {
		t.Fatal(err)
	}
	if !roundTrip.CodexWindowPriming.Enabled || roundTrip.CodexWindowPriming.ModelOverrides["codex_spark"] != "gpt-5.3-codex-spark" {
		t.Fatalf("priming round trip = %+v in %s", roundTrip.CodexWindowPriming, data)
	}
}

func TestConfigCodexWindowPrimingRejectsEmptyOverride(t *testing.T) {
	cfg := &Config{
		LocalToken: "tok", ClaudeUpstream: DefaultUpstream, CodexUpstream: DefaultCodexUpstream,
		CodexLeaseRetentionDays: 7,
		CodexWindowPriming:      CodexWindowPrimingConfig{ModelOverrides: map[string]string{"codex_spark": ""}},
	}
	cfg.setDefaults()
	if err := cfg.validate(); err == nil || !strings.Contains(err.Error(), "model override") {
		t.Fatalf("validate error = %v", err)
	}
}

func TestConfigPreservesUnknownFieldsAcrossLoadSave(t *testing.T) {
	paths := proxyConfigTestPaths(t)
	if err := os.MkdirAll(filepath.Dir(paths.ConfigFile), 0o700); err != nil {
		t.Fatal(err)
	}
	original := []byte(`{
		"port": 19280,
		"local_token": "token",
		"codex_turn_routing": "observe",
		"codex_ws_turn_routing": "off",
		"codex_routing_default_account_key": "gen:opaque-default",
		"future_scalar": 7,
		"future_object": {"nested": [1, {"keep": true}]}
	}`)
	if err := os.WriteFile(paths.ConfigFile, original, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadOrGenerateConfig(paths.ConfigFile)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.CodexRoutingDefaultAccountKey != codex.AccountKey("gen:opaque-default") {
		t.Fatalf("routing default = %q, want opaque key", cfg.CodexRoutingDefaultAccountKey)
	}
	cfg.PinnedClaudeAccount = "person@example.test"
	if err := saveProxyTestConfig(t, paths, cfg); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(paths.ConfigFile)
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatal(err)
	}
	if string(raw["future_scalar"]) != "7" {
		t.Fatalf("future_scalar = %s, want 7", raw["future_scalar"])
	}
	var futureObject struct {
		Nested []any `json:"nested"`
	}
	if err := json.Unmarshal(raw["future_object"], &futureObject); err != nil || len(futureObject.Nested) != 2 {
		t.Fatalf("future_object = %s, want preserved object: %v", raw["future_object"], err)
	}
	if string(raw["codex_turn_routing"]) != `"observe"` || string(raw["codex_ws_turn_routing"]) != `"off"` {
		t.Fatalf("routing modes lost: %s", data)
	}
	if string(raw["codex_routing_default_account_key"]) != `"gen:opaque-default"` {
		t.Fatalf("routing default lost: %s", data)
	}
}

func TestGeneratedConfigDefaultsCodexRoutingEnforce(t *testing.T) {
	paths := proxyConfigTestPaths(t)
	cfg, err := LoadOrGenerateConfig(paths.ConfigFile)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.CodexTurnRouting != CodexRoutingEnforce || cfg.CodexWSTurnRouting != CodexRoutingEnforce {
		t.Fatalf("modes = %q/%q, want enforce/enforce", cfg.CodexTurnRouting, cfg.CodexWSTurnRouting)
	}
	if cfg.CodexLeaseRetentionDays != 7 {
		t.Fatalf("retention = %d, want 7", cfg.CodexLeaseRetentionDays)
	}
	if cfg.CodexRoutingDefaultAccountKey != "" {
		t.Fatalf("routing default = %q, want unconfigured", cfg.CodexRoutingDefaultAccountKey)
	}
	data, err := os.ReadFile(paths.ConfigFile)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"codex_turn_routing": "enforce"`) || !strings.Contains(string(data), `"codex_ws_turn_routing": "enforce"`) {
		t.Fatalf("generated config missing enforced modes: %s", data)
	}
	if strings.Contains(string(data), "codex_routing_default_account_key") {
		t.Fatalf("generated config persisted an unconfigured routing default: %s", data)
	}
}

func TestConfigCodexRoutingDefaultAccountKeySaveLoad(t *testing.T) {
	paths := proxyConfigTestPaths(t)
	want := codex.AccountKey("acct_opaque_default")
	if err := saveProxyTestConfig(t, paths, &Config{
		LocalToken:                    "token",
		ClaudeUpstream:                DefaultUpstream,
		CodexUpstream:                 DefaultCodexUpstream,
		CodexLeaseRetentionDays:       7,
		CodexRoutingDefaultAccountKey: want,
	}); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}
	got, err := LoadOrGenerateConfig(paths.ConfigFile)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if got.CodexRoutingDefaultAccountKey != want {
		t.Fatalf("routing default = %q, want %q", got.CodexRoutingDefaultAccountKey, want)
	}
}

func TestConfigRejectsInvalidCodexLeaseRetention(t *testing.T) {
	for _, days := range []int{-1, 366} {
		cfg := &Config{LocalToken: "token", ClaudeUpstream: DefaultUpstream, CodexUpstream: DefaultCodexUpstream, CodexLeaseRetentionDays: days}
		if err := cfg.validate(); err == nil {
			t.Fatalf("retention %d accepted", days)
		}
	}
}

func TestConfigResolvesCodexContinuityStateDirectory(t *testing.T) {
	var defaults Config
	if got := defaults.ResolvedCodexContinuityStateDir("/cq/state"); got != "/cq/state" {
		t.Fatalf("default continuity state directory = %q, want /cq/state", got)
	}

	configured := Config{CodexContinuityStateDir: "/private/candidate-cq"}
	if got := configured.ResolvedCodexContinuityStateDir("/cq/state"); got != "/private/candidate-cq" {
		t.Fatalf("configured continuity state directory = %q", got)
	}
}

func TestConfigProxyResilienceStateDirectoryRoundTripAndValidation(t *testing.T) {
	want := filepath.Join(t.TempDir(), "resilience")
	cfg := Config{LocalToken: "token", ClaudeUpstream: DefaultUpstream, CodexUpstream: DefaultCodexUpstream, CodexLeaseRetentionDays: 7, ProxyResilienceStateDir: want}
	body, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	var reopened Config
	if err := json.Unmarshal(body, &reopened); err != nil {
		t.Fatal(err)
	}
	reopened.setDefaults()
	if reopened.ProxyResilienceStateDir != want || reopened.ResolvedProxyResilienceStateDir() != want {
		t.Fatalf("resilience root = %q", reopened.ProxyResilienceStateDir)
	}
	if err := reopened.validate(); err != nil {
		t.Fatal(err)
	}
	for _, invalid := range []string{"relative", "/", want + "/../other"} {
		reopened.ProxyResilienceStateDir = invalid
		if err := reopened.validate(); err == nil {
			t.Fatalf("accepted unsafe resilience root %q", invalid)
		}
	}
}

func TestConfigRejectsUnsafeCodexContinuityStateDirectory(t *testing.T) {
	for _, path := range []string{"relative", "/", "/private/../tmp/cq"} {
		t.Run(path, func(t *testing.T) {
			cfg := Config{
				LocalToken:              "token",
				ClaudeUpstream:          DefaultUpstream,
				CodexUpstream:           DefaultCodexUpstream,
				CodexLeaseRetentionDays: 7,
				CodexContinuityStateDir: path,
			}
			if err := cfg.validate(); err == nil {
				t.Fatalf("validate accepted unsafe continuity state directory %q", path)
			}
		})
	}
}

func TestConfigRejectsInvalidCodexRoutingAccountKeys(t *testing.T) {
	for _, keys := range [][]codex.AccountKey{{""}, {"account-a", "account-a"}} {
		cfg := Config{
			LocalToken:              "token",
			ClaudeUpstream:          DefaultUpstream,
			CodexUpstream:           DefaultCodexUpstream,
			CodexLeaseRetentionDays: 7,
			CodexRoutingAccountKeys: keys,
		}
		if err := cfg.validate(); err == nil {
			t.Fatalf("validate accepted invalid routing account keys %#v", keys)
		}
	}
	cfg := Config{
		LocalToken:                    "token",
		ClaudeUpstream:                DefaultUpstream,
		CodexUpstream:                 DefaultCodexUpstream,
		CodexLeaseRetentionDays:       7,
		CodexRoutingDefaultAccountKey: "account-c",
		CodexRoutingAccountKeys:       []codex.AccountKey{"account-a", "account-b"},
	}
	if err := cfg.validate(); err == nil {
		t.Fatal("validate accepted routing default outside allowlist")
	}
}

func TestConfigCodexRoutingPinOverridesWithoutMutatingPolicy(t *testing.T) {
	paths := proxyConfigTestPaths(t)
	cfg, err := LoadOrGenerateConfig(paths.ConfigFile)
	if err != nil {
		t.Fatal(err)
	}
	cfg.CodexRoutingAccountKeys = []codex.AccountKey{"account-a", "account-b"}
	cfg.CodexRoutingDefaultAccountKey = "account-a"
	cfg.CodexRoutingPinnedAccountKey = "account-c"

	if err := saveProxyTestConfig(t, paths, cfg); err != nil {
		t.Fatal(err)
	}
	got, err := LoadOrGenerateConfig(paths.ConfigFile)
	if err != nil {
		t.Fatal(err)
	}
	if got.CodexRoutingPinnedAccountKey != "account-c" {
		t.Fatalf("Codex pin = %q, want account-c", got.CodexRoutingPinnedAccountKey)
	}
	if got.CodexRoutingDefaultAccountKey != "account-a" || !reflect.DeepEqual(got.CodexRoutingAccountKeys, []codex.AccountKey{"account-a", "account-b"}) {
		t.Fatalf("routing policy changed: default=%q accounts=%q", got.CodexRoutingDefaultAccountKey, got.CodexRoutingAccountKeys)
	}
}

func TestConfigRejectsInvalidCodexRoutingMode(t *testing.T) {
	for _, field := range []string{"codex_turn_routing", "codex_ws_turn_routing"} {
		t.Run(field, func(t *testing.T) {
			var cfg Config
			data := []byte(`{"local_token":"token","` + field + `":"automatic"}`)
			if err := json.Unmarshal(data, &cfg); err != nil {
				t.Fatal(err)
			}
			cfg.setDefaults()
			if err := cfg.validate(); err == nil || !strings.Contains(err.Error(), field) {
				t.Fatalf("validate error = %v, want %s error", err, field)
			}
		})
	}
}

func TestConfigDiagnosticsLogDefaultDisabled(t *testing.T) {
	var cfg Config
	if err := json.Unmarshal([]byte(`{"port":19280,"local_token":"tok"}`), &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.DiagnosticsLog != "" {
		t.Fatalf("DiagnosticsLog = %q, want empty", cfg.DiagnosticsLog)
	}

	data, err := json.Marshal(Config{Port: DefaultPort, LocalToken: "tok"})
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatal(err)
	}
	if _, ok := raw["diagnostics_log"]; ok {
		t.Fatalf("diagnostics_log should be omitted when empty: %s", data)
	}
}

func TestConfigPayloadDiagnosticsLogJSONRoundTrip(t *testing.T) {
	cfg := Config{
		Port:                  DefaultPort,
		ClaudeUpstream:        DefaultUpstream,
		CodexUpstream:         DefaultCodexUpstream,
		LocalToken:            "tok",
		PayloadDiagnosticsLog: "/tmp/cq-payloads.jsonl",
	}
	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}

	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatal(err)
	}
	if string(raw["payload_diagnostics_log"]) != `"/tmp/cq-payloads.jsonl"` {
		t.Fatalf("payload_diagnostics_log = %s, want configured path in %s", raw["payload_diagnostics_log"], data)
	}

	var roundTrip Config
	if err := json.Unmarshal(data, &roundTrip); err != nil {
		t.Fatal(err)
	}
	if roundTrip.PayloadDiagnosticsLog != cfg.PayloadDiagnosticsLog {
		t.Fatalf("PayloadDiagnosticsLog = %q, want %q", roundTrip.PayloadDiagnosticsLog, cfg.PayloadDiagnosticsLog)
	}
}

func TestConfigPayloadDiagnosticsLogDefaultDisabled(t *testing.T) {
	var cfg Config
	if err := json.Unmarshal([]byte(`{"port":19280,"local_token":"tok"}`), &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.PayloadDiagnosticsLog != "" {
		t.Fatalf("PayloadDiagnosticsLog = %q, want empty", cfg.PayloadDiagnosticsLog)
	}

	data, err := json.Marshal(Config{Port: DefaultPort, LocalToken: "tok"})
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatal(err)
	}
	if _, ok := raw["payload_diagnostics_log"]; ok {
		t.Fatalf("payload_diagnostics_log should be omitted when empty: %s", data)
	}
}

func TestConfigDiagnosticsLogPersisted(t *testing.T) {
	paths := proxyConfigTestPaths(t)
	path := filepath.Join(t.TempDir(), "routes.jsonl")

	if err := saveProxyTestConfig(t, paths, &Config{
		LocalToken:     "tok",
		DiagnosticsLog: path,
	}); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}

	data, err := os.ReadFile(paths.ConfigFile)
	if err != nil {
		t.Fatalf("read proxy.json: %v", err)
	}
	if !json.Valid(data) {
		t.Fatalf("proxy.json is not valid JSON: %s", data)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatal(err)
	}
	var persisted string
	if err := json.Unmarshal(raw["diagnostics_log"], &persisted); err != nil {
		t.Fatalf("unmarshal diagnostics_log: %v", err)
	}
	if persisted != path {
		t.Fatalf("persisted diagnostics_log = %q, want %q in %s", persisted, path, data)
	}

	cfg, err := LoadOrGenerateConfig(paths.ConfigFile)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.DiagnosticsLog != path {
		t.Fatalf("loaded DiagnosticsLog = %q, want %q", cfg.DiagnosticsLog, path)
	}
}
