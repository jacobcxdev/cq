package proxy

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/jacobcxdev/cq/internal/fsutil"
	codex "github.com/jacobcxdev/cq/internal/provider/codex"
	"github.com/jacobcxdev/cq/internal/userdirs"
)

type CodexWindowPrimingConfig struct {
	Enabled        bool              `json:"enabled"`
	ModelOverrides map[string]string `json:"model_overrides,omitempty"`
}

type GrokWindowPrimingConfig struct {
	Enabled bool `json:"enabled"`
}

type ZAIWindowPrimingConfig struct {
	Enabled bool `json:"enabled"`
}

const (
	// DefaultPort is the default proxy listen port.
	DefaultPort = 19280
	// DefaultUpstream is the default Claude API upstream.
	DefaultUpstream = "https://api.anthropic.com"
	// DefaultCodexUpstream is the default ChatGPT backend API upstream for Codex models.
	// ChatGPT OAuth tokens authenticate against this endpoint (not api.openai.com,
	// which requires the api.responses.write scope unavailable to OAuth clients).
	DefaultCodexUpstream     = "https://chatgpt.com/backend-api/codex"
	proxyRescueBootstrapName = "proxy-rescue.json"
	proxyRescueBootstrapMax  = 64 << 10
)

type ProxyRescueBootstrapConfig struct {
	SchemaVersion         int    `json:"schema_version"`
	LocalToken            string `json:"local_token"`
	StateRoot             string `json:"state_root"`
	Port                  int    `json:"port"`
	CodexEgressProxy      string `json:"codex_egress_proxy,omitempty"`
	CodexWireGuardProfile string `json:"codex_wireguard_profile,omitempty"`
	CodexEgressInterface  string `json:"codex_egress_interface,omitempty"`
}

type DefaultPaths struct {
	ConfigFile      string
	RescueBootstrap string
	StateDir        string
	CacheDir        string
	RuntimeDir      string
	LogsDir         string
}

func PathsForRoots(roots userdirs.Roots) DefaultPaths {
	return DefaultPaths{
		ConfigFile:      filepath.Join(roots.Config, "proxy.json"),
		RescueBootstrap: filepath.Join(roots.State, proxyRescueBootstrapName),
		StateDir:        roots.State,
		CacheDir:        roots.Cache,
		RuntimeDir:      roots.Runtime,
		LogsDir:         roots.Logs,
	}
}

func ResolveDefaultPaths() (DefaultPaths, error) {
	roots, err := userdirs.Default()
	if err != nil {
		return DefaultPaths{}, fmt.Errorf("resolve CQ proxy paths: %w", err)
	}
	return PathsForRoots(roots), nil
}

// Config holds proxy configuration persisted to disk.
type Config struct {
	Port           int    `json:"port"`
	ClaudeUpstream string `json:"claude_upstream"`
	CodexUpstream  string `json:"codex_upstream"`
	// CodexEgressProxy applies to Codex upstream HTTP and WebSocket traffic.
	// Empty preserves ambient proxy settings; direct disables them.
	CodexEgressProxy      string `json:"codex_egress_proxy,omitempty"`
	CodexWireGuardProfile string `json:"codex_wireguard_profile,omitempty"`
	CodexEgressInterface  string `json:"codex_egress_interface,omitempty"`
	LocalToken            string `json:"local_token"`
	Headroom              bool   `json:"headroom,omitempty"`
	// HeadroomMode controls the compression strategy: "token" or "cache".
	// Omitted when empty so legacy configs without the field remain valid.
	// When omitted, cq defaults to cache mode. Explicit "token" preserves the
	// legacy token-optimised behaviour.
	HeadroomMode string `json:"headroom_mode,omitempty"`
	// PinnedClaudeAccount forces the proxy to route all Claude requests through
	// a specific account identified by email or AccountUUID. Omitted when empty.
	PinnedClaudeAccount string `json:"pinned_claude_account,omitempty"`
	DiagnosticsLog      string `json:"diagnostics_log,omitempty"`
	// CodexWSStallProbe permits an active Ping during an upstream read stall.
	CodexWSStallProbe bool `json:"codex_ws_stall_probe,omitempty"`
	// Cache profiles contain only keyed fingerprints and usage counters. They
	// are enabled by default; this explicit opt-out leaves routing unchanged.
	CacheProfilingDisabled bool `json:"cache_profiling_disabled,omitempty"`
	// PayloadDiagnosticsLog is the optional path to a JSONL file for payload
	// diagnostics. When set, the proxy logs exact HTTP request/response bodies
	// and WebSocket frames with causal trace metadata. Disabled by default.
	// WARNING: this log contains prompts, tool inputs, system prompts, compact
	// summaries, messages, and provider responses. Credential-bearing headers
	// are excluded. Do not share without review. Requires restart.
	PayloadDiagnosticsLog string `json:"payload_diagnostics_log,omitempty"`
	// CodexTurnRouting and CodexWSTurnRouting apply only after proxy restart.
	CodexTurnRouting              CodexRoutingMode         `json:"codex_turn_routing"`
	CodexWSTurnRouting            CodexRoutingMode         `json:"codex_ws_turn_routing"`
	CodexRoutingDefaultAccountKey codex.AccountKey         `json:"codex_routing_default_account_key,omitempty"`
	CodexRoutingPinnedAccountKey  codex.AccountKey         `json:"codex_routing_pinned_account_key,omitempty"`
	CodexRoutingAccountKeys       []codex.AccountKey       `json:"codex_routing_account_keys,omitempty"`
	CodexLeaseRetentionDays       int                      `json:"codex_lease_retention_days"`
	CodexContinuityStateDir       string                   `json:"codex_continuity_state_dir,omitempty"`
	ProxyResilienceStateDir       string                   `json:"proxy_resilience_state_dir,omitempty"`
	CodexWindowPriming            CodexWindowPrimingConfig `json:"codex_window_priming,omitempty"`
	ZAIWindowPriming              ZAIWindowPrimingConfig   `json:"zai_window_priming,omitempty"`
	ZAIHoldDuringPeak             bool                     `json:"zai_peak_hold,omitempty"`
	ZAIPeakHoldSkipUntil          int64                    `json:"zai_peak_hold_skip_until,omitempty"`
	DisabledNotifications         []string                 `json:"disabled_notifications,omitempty"`
	GrokWindowPriming             GrokWindowPrimingConfig  `json:"grok_window_priming,omitempty"`

	unknownFields map[string]json.RawMessage
}

var configKnownFields = map[string]bool{
	"port": true, "claude_upstream": true, "codex_upstream": true,
	"codex_egress_proxy":      true,
	"codex_wireguard_profile": true,
	"codex_egress_interface":  true,
	"local_token":             true, "headroom": true, "headroom_mode": true,
	"pinned_claude_account": true, "diagnostics_log": true,
	"payload_diagnostics_log": true, "codex_turn_routing": true,
	"codex_ws_turn_routing": true, "codex_lease_retention_days": true,
	"codex_routing_default_account_key": true,
	"codex_routing_pinned_account_key":  true,
	"codex_routing_account_keys":        true,
	"codex_continuity_state_dir":        true,
	"proxy_resilience_state_dir":        true,
	"codex_window_priming":              true,
	"zai_window_priming":                true,
	"zai_peak_hold":                     true,
	"zai_peak_hold_skip_until":          true,
	"disabled_notifications":            true,
	"grok_window_priming":               true,
}

// UnmarshalJSON retains fields unknown to this build for N/N-1 safe writes.
func (c *Config) UnmarshalJSON(data []byte) error {
	type wireConfig Config
	var known wireConfig
	if err := json.Unmarshal(data, &known); err != nil {
		return err
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	unknown := make(map[string]json.RawMessage)
	for key, value := range raw {
		if !configKnownFields[key] {
			unknown[key] = append(json.RawMessage(nil), value...)
		}
	}
	*c = Config(known)
	c.unknownFields = unknown
	return nil
}

// MarshalJSON merges preserved future fields with fields known to this build.
func (c Config) MarshalJSON() ([]byte, error) {
	if err := validateCodexEgressInterface(c.CodexWireGuardProfile, c.CodexEgressInterface); err != nil {
		return nil, err
	}
	if err := ValidateCodexEgressSettings(c.CodexEgressProxy, c.CodexWireGuardProfile); err != nil {
		return nil, err
	}
	type wireConfig Config
	knownData, err := json.Marshal(wireConfig(c))
	if err != nil {
		return nil, err
	}
	var merged map[string]json.RawMessage
	if err := json.Unmarshal(knownData, &merged); err != nil {
		return nil, err
	}
	for key, value := range c.unknownFields {
		if !configKnownFields[key] {
			merged[key] = append(json.RawMessage(nil), value...)
		}
	}
	return json.Marshal(merged)
}

// ResolvedHeadroomMode returns the effective HeadroomMode for this config.
// Explicit "token" maps to HeadroomModeToken; everything else (including an
// omitted headroom_mode and explicit "cache") maps to HeadroomModeCache.
func (c *Config) ResolvedHeadroomMode() HeadroomMode {
	if c.HeadroomMode == "token" {
		return HeadroomModeToken
	}
	return HeadroomModeCache
}

// HeadroomEnabled reports whether headroom compression should be started.
// It returns true when the legacy bool is set OR when an explicit headroom_mode
// is configured (non-empty), so that headroom_mode: "cache" alone is sufficient
// to enable compression without also requiring headroom: true.
func (c *Config) HeadroomEnabled() bool {
	return c.Headroom || c.HeadroomMode != ""
}

// ResolvedCodexContinuityStateDir returns the process-owned continuity state directory.
func (c *Config) ResolvedCodexContinuityStateDir(defaultStateDir string) string {
	if c != nil && c.CodexContinuityStateDir != "" {
		return c.CodexContinuityStateDir
	}
	return defaultStateDir
}

// ResolvedProxyResilienceStateDir returns configured durable policy/runtime
// authority root. Empty keeps resilience features inactive and non-creating.
func (c *Config) ResolvedProxyResilienceStateDir() string {
	if c == nil {
		return ""
	}
	return c.ProxyResilienceStateDir
}

func (c *Config) setDefaults() {
	if c.Port == 0 {
		c.Port = DefaultPort
	}
	if c.ClaudeUpstream == "" {
		c.ClaudeUpstream = DefaultUpstream
	}
	if c.CodexUpstream == "" {
		c.CodexUpstream = DefaultCodexUpstream
	}
	if c.CodexTurnRouting == "" {
		c.CodexTurnRouting = CodexRoutingEnforce
	}
	if c.CodexWSTurnRouting == "" {
		c.CodexWSTurnRouting = CodexRoutingEnforce
	}
	if c.CodexLeaseRetentionDays == 0 {
		c.CodexLeaseRetentionDays = 7
	}
}

func (c *Config) validate() error {
	if err := validateCodexEgressInterface(c.CodexWireGuardProfile, c.CodexEgressInterface); err != nil {
		return err
	}
	if err := ValidateCodexEgressSettings(c.CodexEgressProxy, c.CodexWireGuardProfile); err != nil {
		return err
	}
	if c.LocalToken == "" {
		return fmt.Errorf("local_token is required")
	}
	if _, err := url.Parse(c.ClaudeUpstream); err != nil {
		return fmt.Errorf("invalid claude_upstream URL: %w", err)
	}
	if _, err := url.Parse(c.CodexUpstream); err != nil {
		return fmt.Errorf("invalid codex_upstream URL: %w", err)
	}
	switch c.HeadroomMode {
	case "", "token", "cache":
		// valid
	default:
		return fmt.Errorf("invalid headroom_mode %q: must be \"token\" or \"cache\"", c.HeadroomMode)
	}
	if err := c.CodexTurnRouting.validate("codex_turn_routing"); err != nil {
		return err
	}
	if err := c.CodexWSTurnRouting.validate("codex_ws_turn_routing"); err != nil {
		return err
	}
	if c.CodexLeaseRetentionDays < 1 || c.CodexLeaseRetentionDays > 365 {
		return fmt.Errorf("invalid codex_lease_retention_days %d: must be between 1 and 365", c.CodexLeaseRetentionDays)
	}
	if c.CodexContinuityStateDir != "" {
		if !fsutil.IsCleanAbsoluteNonRootPath(c.CodexContinuityStateDir) {
			return fmt.Errorf("invalid codex_continuity_state_dir %q: must be a clean absolute non-root path", c.CodexContinuityStateDir)
		}
	}
	if c.ProxyResilienceStateDir != "" {
		if !fsutil.IsCleanAbsoluteNonRootPath(c.ProxyResilienceStateDir) {
			return fmt.Errorf("invalid proxy_resilience_state_dir %q: must be a clean absolute non-root path", c.ProxyResilienceStateDir)
		}
	}
	seenRoutingAccounts := make(map[codex.AccountKey]bool, len(c.CodexRoutingAccountKeys))
	for _, accountKey := range c.CodexRoutingAccountKeys {
		if accountKey == "" || seenRoutingAccounts[accountKey] {
			return errors.New("invalid codex_routing_account_keys: keys must be non-empty and unique")
		}
		seenRoutingAccounts[accountKey] = true
	}
	if len(seenRoutingAccounts) != 0 && c.CodexRoutingDefaultAccountKey != "" && !seenRoutingAccounts[c.CodexRoutingDefaultAccountKey] {
		return errors.New("invalid codex_routing_default_account_key: account is not allowed for routing")
	}
	for scope, modelID := range c.CodexWindowPriming.ModelOverrides {
		if strings.TrimSpace(scope) == "" || strings.TrimSpace(modelID) == "" {
			return fmt.Errorf("invalid Codex window priming model override %q", scope)
		}
	}
	return nil
}

// LoadConfig reads proxy config from disk, generating defaults on first run.
func LoadConfig() (*Config, error) {
	paths, err := ResolveDefaultPaths()
	if err != nil {
		return nil, err
	}
	return LoadOrGenerateConfig(paths.ConfigFile)
}

// LoadOrGenerateConfig loads or creates the config at the supplied path.
func LoadOrGenerateConfig(path string) (*Config, error) {
	cfg, err := LoadConfigFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return generateDefaultConfig(path)
	}
	return cfg, err
}

// LoadExistingConfig reads proxy config without creating state when absent.
func LoadExistingConfig() (*Config, error) {
	paths, err := ResolveDefaultPaths()
	if err != nil {
		return nil, err
	}
	return LoadConfigFile(paths.ConfigFile)
}

// LoadProxyRescueBootstrapConfig reads only authority needed to keep rescue
// control available when normal proxy configuration cannot be loaded.
func LoadProxyRescueBootstrapConfig() (*ProxyRescueBootstrapConfig, error) {
	paths, err := ResolveDefaultPaths()
	if err != nil {
		return nil, err
	}
	return loadProxyRescueBootstrapConfig(paths)
}

func loadProxyRescueBootstrapConfig(paths DefaultPaths) (*ProxyRescueBootstrapConfig, error) {
	data, err := os.ReadFile(paths.RescueBootstrap)
	if errors.Is(err, os.ErrNotExist) {
		return loadProxyRescueBootstrapFromNormalConfig(paths.ConfigFile)
	}
	if err != nil {
		return nil, fmt.Errorf("read proxy rescue bootstrap: %w", err)
	}
	bootstrap, decodeErr := decodeProxyRescueBootstrap(data)
	if decodeErr == nil {
		// Respect manual egress edits on restart, without depending on the rest
		// of normal configuration being semantically valid during recovery.
		if normal, err := os.ReadFile(paths.ConfigFile); err == nil {
			if trimmed := bytes.TrimSpace(normal); len(trimmed) == 0 || trimmed[0] != '{' {
				return nil, errors.New("invalid Codex egress configuration: expected an object")
			}
			var fields struct {
				CodexEgressProxy      json.RawMessage `json:"codex_egress_proxy"`
				CodexWireGuardProfile json.RawMessage `json:"codex_wireguard_profile"`
				CodexEgressInterface  json.RawMessage `json:"codex_egress_interface"`
			}
			if json.Unmarshal(normal, &fields) == nil {
				var egress string
				if raw := fields.CodexEgressProxy; raw != nil {
					if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) || json.Unmarshal(raw, &egress) != nil {
						return nil, errors.New("invalid codex_egress_proxy: expected a string")
					}
				}
				if err := ValidateCodexEgressProxy(egress); err != nil {
					return nil, err
				}
				bootstrap.CodexEgressProxy = egress
				var profile string
				if raw := fields.CodexWireGuardProfile; raw != nil {
					if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) || json.Unmarshal(raw, &profile) != nil {
						return nil, errors.New("invalid codex_wireguard_profile: expected a string")
					}
				}
				if err := ValidateCodexEgressSettings(egress, profile); err != nil {
					return nil, err
				}
				bootstrap.CodexWireGuardProfile = profile
				var selectedInterface string
				if raw := fields.CodexEgressInterface; raw != nil {
					if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) || json.Unmarshal(raw, &selectedInterface) != nil {
						return nil, errors.New("invalid codex_egress_interface")
					}
				}
				bootstrap.CodexEgressInterface = selectedInterface
				if err := validateCodexEgressInterface(profile, selectedInterface); err != nil {
					return nil, err
				}
			}
		}
		return bootstrap, nil
	}
	fallback, fallbackErr := loadProxyRescueBootstrapFromNormalConfig(paths.ConfigFile)
	if fallbackErr == nil {
		return fallback, nil
	}
	return nil, errors.Join(decodeErr, fallbackErr)
}

func loadProxyRescueBootstrapFromNormalConfig(configPath string) (*ProxyRescueBootstrapConfig, error) {
	data, err := os.ReadFile(configPath)
	if err != nil {
		return nil, fmt.Errorf("read proxy config: %w", err)
	}
	var minimal struct {
		LocalToken              string `json:"local_token"`
		ProxyResilienceStateDir string `json:"proxy_resilience_state_dir"`
		Port                    int    `json:"port"`
		CodexEgressProxy        string `json:"codex_egress_proxy"`
		CodexWireGuardProfile   string `json:"codex_wireguard_profile"`
		CodexEgressInterface    string `json:"codex_egress_interface"`
	}
	if err := json.Unmarshal(data, &minimal); err != nil {
		return nil, fmt.Errorf("parse proxy config: %w", err)
	}
	if minimal.ProxyResilienceStateDir == "" {
		return nil, errors.New("proxy rescue is not configured. Run cq proxy policy initialise --state-root DIR with an absolute directory, then restart the CQ proxy")
	}
	if minimal.Port == 0 {
		minimal.Port = DefaultPort
	}
	return validateProxyRescueBootstrap(&ProxyRescueBootstrapConfig{
		SchemaVersion:         1,
		LocalToken:            minimal.LocalToken,
		StateRoot:             minimal.ProxyResilienceStateDir,
		Port:                  minimal.Port,
		CodexEgressProxy:      minimal.CodexEgressProxy,
		CodexWireGuardProfile: minimal.CodexWireGuardProfile,
		CodexEgressInterface:  minimal.CodexEgressInterface,
	})
}

func decodeProxyRescueBootstrap(data []byte) (*ProxyRescueBootstrapConfig, error) {
	if len(data) > proxyRescueBootstrapMax {
		return nil, errors.New("proxy rescue bootstrap exceeds size limit")
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var bootstrap ProxyRescueBootstrapConfig
	if err := decoder.Decode(&bootstrap); err != nil {
		return nil, fmt.Errorf("parse proxy rescue bootstrap: %w", err)
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, errors.New("parse proxy rescue bootstrap: trailing value")
	}
	return validateProxyRescueBootstrap(&bootstrap)
}

func validateProxyRescueBootstrap(bootstrap *ProxyRescueBootstrapConfig) (*ProxyRescueBootstrapConfig, error) {
	if bootstrap == nil || bootstrap.SchemaVersion != 1 || bootstrap.LocalToken == "" || bootstrap.Port < 1 || bootstrap.Port > 65535 {
		return nil, errors.New("proxy rescue bootstrap invalid")
	}
	if err := ValidateCodexEgressSettings(bootstrap.CodexEgressProxy, bootstrap.CodexWireGuardProfile); err != nil {
		return nil, err
	}
	if err := validateCodexEgressInterface(bootstrap.CodexWireGuardProfile, bootstrap.CodexEgressInterface); err != nil {
		return nil, err
	}
	clean := filepath.Clean(bootstrap.StateRoot)
	if bootstrap.StateRoot == "" || !filepath.IsAbs(bootstrap.StateRoot) || clean != bootstrap.StateRoot || clean == string(filepath.Separator) {
		return nil, errors.New("proxy rescue bootstrap state root invalid")
	}
	return bootstrap, nil
}

// LoadConfigFile reads an existing config without creating it.
func LoadConfigFile(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read proxy config: %w", err)
	}
	var cfg Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parse proxy config: %w", err)
	}
	cfg.setDefaults()
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

func generateDefaultConfig(path string) (*Config, error) {
	token, err := generateToken()
	if err != nil {
		return nil, err
	}
	cfg := &Config{
		Port:                    DefaultPort,
		ClaudeUpstream:          DefaultUpstream,
		CodexUpstream:           DefaultCodexUpstream,
		LocalToken:              token,
		CodexTurnRouting:        CodexRoutingEnforce,
		CodexWSTurnRouting:      CodexRoutingEnforce,
		CodexLeaseRetentionDays: 7,
	}
	if err := saveConfig(path, cfg); err != nil {
		return nil, err
	}
	return cfg, nil
}

func generateToken() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate proxy token: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

// SaveConfig writes cfg to the standard proxy config path atomically.
func SaveConfig(cfg *Config) error {
	if cfg == nil {
		return fmt.Errorf("proxy config is nil")
	}
	paths, err := ResolveDefaultPaths()
	if err != nil {
		return err
	}
	return SaveConfigForPaths(cfg, paths, fsutil.OSFileSystem{})
}

// SaveConfigForPaths writes a config and its rescue bootstrap under the supplied roots.
func SaveConfigForPaths(cfg *Config, paths DefaultPaths, fsys fsutil.FileSystem) error {
	if cfg == nil {
		return fmt.Errorf("proxy config is nil")
	}
	saved := *cfg
	saved.setDefaults()
	if err := saved.validate(); err != nil {
		return err
	}
	if err := saveConfig(paths.ConfigFile, &saved); err != nil {
		return err
	}
	bootstrapPath := paths.RescueBootstrap
	if saved.ProxyResilienceStateDir == "" {
		if err := os.Remove(bootstrapPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove proxy rescue bootstrap: %w", err)
		}
		return nil
	}
	bootstrap, err := json.Marshal(ProxyRescueBootstrapConfig{
		SchemaVersion:         1,
		LocalToken:            saved.LocalToken,
		StateRoot:             saved.ProxyResilienceStateDir,
		Port:                  saved.Port,
		CodexEgressProxy:      saved.CodexEgressProxy,
		CodexWireGuardProfile: saved.CodexWireGuardProfile,
		CodexEgressInterface:  saved.CodexEgressInterface,
	})
	if err != nil {
		return fmt.Errorf("marshal proxy rescue bootstrap: %w", err)
	}
	if err := fsutil.SecureAtomicWrite(fsys, bootstrapPath, bootstrap); err != nil {
		return fmt.Errorf("write proxy rescue bootstrap: %w", err)
	}
	return nil
}

func saveConfig(path string, cfg *Config) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create config dir: %w", err)
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal config: %w", err)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return fmt.Errorf("write config: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("rename config: %w", err)
	}
	return nil
}
