package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jacobcxdev/cq/internal/auth"
	"github.com/jacobcxdev/cq/internal/cache"
	"github.com/jacobcxdev/cq/internal/desktopnotify"
	"github.com/jacobcxdev/cq/internal/fsutil"
	"github.com/jacobcxdev/cq/internal/history"
	"github.com/jacobcxdev/cq/internal/httputil"
	"github.com/jacobcxdev/cq/internal/keyring"
	"github.com/jacobcxdev/cq/internal/modelregistry"
	claudeprov "github.com/jacobcxdev/cq/internal/provider/claude"
	codexprov "github.com/jacobcxdev/cq/internal/provider/codex"
	zaiprov "github.com/jacobcxdev/cq/internal/provider/zai"
	"github.com/jacobcxdev/cq/internal/provider/zai/zcode"
	"github.com/jacobcxdev/cq/internal/proxy"
	"github.com/jacobcxdev/cq/internal/quota"
	"github.com/jacobcxdev/cq/internal/userdirs"
)

// The proxy polls independently of CLI checks. Keep the snapshot private
// so polling cannot overwrite the richer report cache.
type zaiRoutingSnapshot struct {
	at      time.Time
	results []quota.Result
}

func (p *zaiRoutingSnapshot) quota(c *cache.Cache, now time.Time) []quota.Result {
	cached := zaiRoutingQuota(c, now)
	if p == nil || now.Before(p.at) || now.Sub(p.at) > 5*time.Minute {
		return cached
	}
	if c != nil {
		if age, ok := c.Age(context.Background(), "zai"); ok && age <= time.Since(p.at) {
			return cached
		}
	}
	// A failed account fetch must not erase another source's exhaustion evidence.
	for _, r := range p.results {
		if !zaiprov.IsCodingPlanQuota(r) || r.AccountID == "" {
			continue
		}
		replaced := false
		for i := range cached {
			if cached[i].AccountID == r.AccountID {
				cached[i] = r
				replaced = true
				break
			}
		}
		if !replaced {
			cached = append(cached, r)
		}
	}
	return cached
}

func zaiRoutingQuota(c *cache.Cache, now time.Time) []quota.Result {
	if c == nil {
		return nil
	}
	results, fresh, err := c.GetLast("zai")
	if err != nil {
		return nil
	}
	// A cached observation must never extend the burn history preview.
	age, _ := c.Age(context.Background(), "zai")
	for i := range results {
		results[i].CacheAge = max(1, results[i].CacheAge, int64(age.Seconds()))
	}
	if fresh {
		return results
	}
	// A reported reset bounds stale quota evidence. Undated quota and auth
	// errors lose their routing effect when the ordinary snapshot expires.
	bounded := results[:0]
	nowUnix := now.Unix()
	for _, result := range results {
		if !result.IsUsable() {
			continue
		}
		for name, window := range result.Windows {
			if window.ResetAtUnix <= nowUnix {
				delete(result.Windows, name)
			}
		}
		if len(result.Windows) != 0 {
			bounded = append(bounded, result)
		}
	}
	return bounded
}

func normalCallerCredentials(ctx context.Context, cfg *proxy.Config, claudeAccounts []keyring.ClaudeOAuth, codexInventory codexprov.Inventory, codexSecrets codexprov.ExactSecretResolver) ([]proxy.NormalCallerCredentialV1, error) {
	return normalCallerCredentialsFromInventory(ctx, cfg, claudeAccounts, codexInventory, nil, codexSecrets)
}

func normalCallerCredentialsFromInventory(ctx context.Context, cfg *proxy.Config, claudeAccounts []keyring.ClaudeOAuth, codexInventory codexprov.Inventory, codexInventorySource codexprov.CredentialInventory, codexSecrets codexprov.ExactSecretResolver) ([]proxy.NormalCallerCredentialV1, error) {
	if cfg == nil || cfg.LocalToken == "" {
		return nil, proxy.ErrNormalCallerAuthUnavailable
	}
	credentials := make([]proxy.NormalCallerCredentialV1, 0, 1+len(claudeAccounts)+len(codexInventory.Accounts))
	appendCredential := func(domain proxy.NormalCallerDomain, bearer, identity string, expires time.Time) error {
		if bearer == "" || identity == "" {
			return nil
		}
		credentials = append(credentials, proxy.NormalCallerCredentialV1{Domain: domain, Bearer: bearer, SubjectID: identity, ValidUntil: expires})
		return nil
	}
	if err := appendCredential(proxy.NormalCallerLocal, cfg.LocalToken, "local-owner", time.Time{}); err != nil {
		return nil, err
	}
	for index, account := range claudeAccounts {
		identity := account.AccountUUID
		if identity == "" && account.TokenAccount != nil {
			identity = account.TokenAccount.UUID
		}
		if identity == "" {
			identity = account.Email
		}
		if identity == "" {
			identity = fmt.Sprintf("anonymous-%d", index)
		}
		var expires time.Time
		if account.ExpiresAt > 0 {
			expires = time.UnixMilli(account.ExpiresAt)
		}
		if err := appendCredential(proxy.NormalCallerClaude, account.AccessToken, identity, expires); err != nil {
			return nil, err
		}
	}
	for _, account := range codexInventory.Accounts {
		seenBearers := make(map[string]struct{}, len(account.Candidates))
		for _, candidate := range account.Candidates {
			// Pending operations prohibit exact resolution. Exclude these
			// callers before resolving credentials for the shared index.
			if candidate.DispatchBlocked {
				continue
			}
			accessToken := candidate.Credential.AccessToken
			resolvedRevision := candidate.Revision
			if accessToken == "" && candidate.Routable {
				if codexSecrets == nil {
					return nil, errors.New("Codex caller credential resolver unavailable")
				}
				planned := codexprov.PlanCandidate(account, candidate)
				var material codexprov.CredentialMaterial
				resolved := planned
				var resolveErr error
				if codexInventorySource == nil {
					material, resolveErr = codexSecrets.ResolveExact(ctx, planned)
				} else {
					material, resolved, resolveErr = codexprov.ResolvePlannedCandidate(ctx, codexInventorySource, codexSecrets, planned)
				}
				if resolveErr != nil {
					return nil, fmt.Errorf("resolve Codex caller credential: %w", resolveErr)
				}
				accessToken = material.AccessToken
				resolvedRevision = resolved.Revision
			}
			if _, duplicate := seenBearers[accessToken]; duplicate {
				continue
			}
			seenBearers[accessToken] = struct{}{}
			identity := string(account.Key) + "\x00" + string(candidate.Ref.CandidateID) + "\x00" + string(resolvedRevision)
			if err := appendCredential(proxy.NormalCallerCodex, accessToken, identity, codexCallerBearerExpiry(accessToken)); err != nil {
				return nil, err
			}
		}
	}
	return credentials, nil
}

func codexCallerBearerExpiry(accessToken string) time.Time {
	expiresAt := auth.DecodeCodexClaims(accessToken).ExpiresAt
	if expiresAt <= 0 {
		return time.Time{}
	}
	return time.Unix(expiresAt, 0)
}

var runProxyRuntimeRoleFn = runProxyRuntimeRole

var watchWindowsMSIDrain func(ctx context.Context, pid int, pause func(context.Context) error, resume func())
var runPlatformRuntimeUpgradeEntry = func([]string) (bool, error) { return false, nil }
var configurePlatformRuntimeUpgrade = func(context.Context, *proxy.RuntimeSupervisor, *os.File, proxy.LifecycleHolderProof) error {
	return nil
}
var newProxyRuntimeWorkerLauncherFn = func(proxy.RuntimeRoleManifestV1, proxy.LifecycleHolderProof) (proxy.RuntimeWorkerLauncher, error) {
	return nil, proxy.ErrRuntimeRoleUnavailable
}
var runProxyAdoptedRuntimeFn = func(context.Context, net.Listener, func(context.Context, net.Listener, http.Handler) error) error {
	return proxy.ErrRuntimeRoleUnavailable
}
var runProxyOwnedRuntimeFn = func(context.Context, int, func(context.Context, net.Listener, http.Handler) error) (bool, error) {
	return false, nil
}
var runProxyValidationCandidateFn = func(context.Context, proxyCommandOptions, string) (bool, error) {
	return false, nil
}
var runProxyValidationCandidateWorkerFn = func(context.Context, proxy.RuntimeRoleManifestV1, proxy.RuntimeRoleFiles) (bool, error) {
	return false, nil
}
var activateProxyValidationCandidateFn = func(fd, port int) error {
	if fd != 0 || port != 0 {
		return errors.New("proxy validation candidate is unavailable")
	}
	return nil
}

var adoptProxyListenerFn = func() (net.Listener, error) { return nil, nil }

func runProxyRuntimeRole(ctx context.Context, manifest proxy.RuntimeRoleManifestV1) error {
	files := proxy.RuntimeRoleFiles{
		Lifecycle: os.NewFile(uintptr(manifest.LifecycleFD), "runtime-lifecycle"),
		Control:   os.NewFile(uintptr(manifest.ControlFD), "runtime-control"),
		Secret:    os.NewFile(uintptr(manifest.SecretFD), "runtime-secret"),
	}
	if manifest.Role == proxy.RuntimeRoleSupervisor {
		_ = files.Close()
		return proxy.ErrRuntimeRoleUnavailable
	}
	if manifest.Role != proxy.RuntimeRoleWorker {
		_ = files.Close()
		return proxy.ErrRuntimeRoleManifest
	}
	// ExtraFiles is sequential; the worker's reserved descriptor 3 is a sealed
	// non-socket placeholder and is closed before role-local validation.
	if reserved := os.NewFile(uintptr(proxy.RuntimeListenerFD), "runtime-reserved"); reserved != nil {
		_ = reserved.Close()
	}
	return proxy.RunRuntimeWorkerRole(ctx, manifest, files)
}

func runProxy(args []string) error {
	if len(args) > 0 && isHelpToken(args[0]) {
		path := []string{"proxy"}
		if len(args) > 1 && args[0] == "help" {
			path = append(path, args[1:]...)
		}
		return writeManualHelp(os.Stdout, path)
	}
	if len(args) == 0 {
		_ = writeManualHelp(os.Stderr, []string{"proxy"})
		return fmt.Errorf("missing subcommand")
	}
	switch args[0] {
	case "reserve":
		return runProxyReserve(args[1:], os.Stdout)
	case "start":
		if helpRequested(args[1:]) {
			return writeManualHelp(os.Stdout, []string{"proxy", "start"})
		}
		opts, err := parseProxyCommandOptions(args[1:])
		if err != nil {
			return err
		}
		return runProxyStart(opts)
	case "install":
		if helpRequested(args[1:]) {
			return writeManualHelp(os.Stdout, []string{"proxy", "install"})
		}
		return installProxyAgent()
	case "uninstall":
		if helpRequested(args[1:]) {
			return writeManualHelp(os.Stdout, []string{"proxy", "uninstall"})
		}
		return uninstallProxyAgent()
	case "restart":
		if helpRequested(args[1:]) {
			return writeManualHelp(os.Stdout, []string{"proxy", "restart"})
		}
		return restartProxyAgent()
	case "validate-http":
		if helpRequested(args[1:]) {
			return writeManualHelp(os.Stdout, []string{"proxy", "validate-http"})
		}
		return runDefaultProxyValidateHTTP(args[1:], version)
	case "status":
		if helpRequested(args[1:]) {
			return writeManualHelp(os.Stdout, []string{"proxy", "status"})
		}
		opts, err := parseProxyCommandOptionsFor("proxy status", args[1:])
		if err != nil {
			return err
		}
		return runProxyStatus(opts)
	case "pin":
		return runProxyPin(args[1:])
	case "default":
		return runProxyDefault(args[1:])
	case "prime":
		return runProxyPrime(args[1:], proxy.LoadConfig, proxy.SaveConfig)
	case "endpoint":
		return runProxyEndpoint(args[1:])
	case "policy":
		if helpRequested(args[1:]) {
			return writeManualHelp(os.Stdout, []string{"proxy", "policy"})
		}
		return runProxyPolicy(args[1:], os.Stdout)
	case "rescue":
		if helpRequested(args[1:]) {
			return writeManualHelp(os.Stdout, []string{"proxy", "rescue"})
		}
		return runProxyRescue(args[1:], os.Stdout)
	case "leases":
		if helpRequested(args[1:]) {
			path := []string{"proxy", "leases"}
			if len(args) > 1 && args[1] == "invalidate" {
				path = append(path, "invalidate")
			}
			return writeManualHelp(os.Stdout, path)
		}
		return runProxyLeases(args[1:], os.Stdout)
	case "trace":
		if helpRequested(args[1:]) {
			return writeManualHelp(os.Stdout, []string{"proxy", "trace"})
		}
		return runProxyTrace(args[1:], os.Stdout)
	case "cache":
		if helpRequested(args[1:]) {
			return writeManualHelp(os.Stdout, []string{"proxy", "cache"})
		}
		return runProxyCache(args[1:], os.Stdout)
	case "hook":
		return runProxyHook(args[1:], os.Stdin, os.Stdout)
	case "candidate":
		authority, err := ClassifyProxyCommand(append([]string{"proxy"}, args...))
		if err != nil {
			return err
		}
		if authority.Terminating {
			if authority.Row == "ordinary_help" {
				path, ok := proxyHelpInspectionPath(args)
				if ok {
					return writeManualHelp(os.Stdout, path)
				}
			}
			return errors.New("proxy candidate usage")
		}
		ctx, cancel := context.WithTimeout(context.Background(), authority.Deadline.Total)
		defer cancel()
		_, err = runProxyCandidateCommand(ctx, os.Stdout, authority, defaultCandidateCommandDependencies())
		return err
	default:
		return fmt.Errorf("unknown proxy command: %s", args[0])
	}
}

func runProxyDefault(args []string) error {
	if len(args) > 0 && isHelpToken(args[0]) {
		path := []string{"proxy", "default"}
		if len(args) > 1 && args[0] == "help" {
			path = append(path, args[1:]...)
		}
		return writeManualHelp(os.Stdout, path)
	}
	if len(args) == 2 && args[0] == "codex" && helpRequested(args[1:]) {
		return writeManualHelp(os.Stdout, []string{"proxy", "default", "codex"})
	}
	if len(args) == 0 || args[0] != "codex" {
		return fmt.Errorf("usage: cq proxy default <provider>")
	}
	return runProxyCodexDefault(args[1:])
}

func runProxyPrime(args []string, load func() (*proxy.Config, error), save func(*proxy.Config) error) error {
	if len(args) > 0 && isHelpToken(args[0]) {
		path := []string{"proxy", "prime"}
		if len(args) > 1 && args[0] == "help" {
			path = append(path, args[1:]...)
		}
		return writeManualHelp(os.Stdout, path)
	}
	if len(args) == 2 && helpRequested(args[1:]) {
		return writeManualHelp(os.Stdout, []string{"proxy", "prime", args[0]})
	}
	if len(args) != 1 {
		return fmt.Errorf("usage: cq proxy prime <status|enable|disable>")
	}
	cfg, err := load()
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	switch args[0] {
	case "status":
		state := "disabled"
		if cfg.CodexWindowPriming.Enabled {
			state = "enabled"
		}
		fmt.Printf("Codex window priming: %s\n", state)
		fmt.Printf("Model overrides: %d\n", len(cfg.CodexWindowPriming.ModelOverrides))
		return nil
	case "enable":
		cfg.CodexWindowPriming.Enabled = true
	case "disable":
		cfg.CodexWindowPriming.Enabled = false
	default:
		return fmt.Errorf("unknown proxy prime command: %s", args[0])
	}
	if err := save(cfg); err != nil {
		return fmt.Errorf("save config: %w", err)
	}
	fmt.Printf("Codex window priming %s.\n", args[0]+"d")
	fmt.Println("Restart proxy to apply change.")
	return nil
}

func runProxyPin(args []string) error {
	fsys := fsutil.OSFileSystem{}
	var home string
	return runProxyPinWithDependencies(context.Background(), args, proxyCodexDefaultDependencies{
		ListInventory: func(ctx context.Context) (codexprov.Inventory, error) {
			inventory, resolvedHome, err := listProxyCodexDefaultInventory(ctx, fsys)
			home = resolvedHome
			return inventory, err
		},
		LoadAliasIndex: func() (codexprov.AccountAliasIndex, error) {
			return (codexprov.Registry{FS: fsys, Home: home}).AccountAliasIndex()
		},
		LoadConfig: proxy.LoadConfig,
		SaveConfig: proxy.SaveConfig,
		Stdout:     os.Stdout,
	})
}

func runProxyPinWithDependencies(ctx context.Context, args []string, deps proxyCodexDefaultDependencies) error {
	if helpRequested(args) {
		return writeManualHelp(os.Stdout, []string{"proxy", "pin"})
	}
	if len(args) == 0 {
		cfg, err := deps.LoadConfig()
		if err != nil {
			return fmt.Errorf("load config: %w", err)
		}
		if cfg.PinnedClaudeAccount == "" {
			fmt.Fprintln(deps.Stdout, "Claude proxy pin: not configured.")
		} else {
			fmt.Fprintf(deps.Stdout, "Claude proxy pin: %q\n", cfg.PinnedClaudeAccount)
		}
		if cfg.CodexRoutingPinnedAccountKey == "" {
			fmt.Fprintln(deps.Stdout, "Codex proxy pin: not configured.")
		} else {
			fmt.Fprintf(deps.Stdout, "Codex proxy pin: %q\n", cfg.CodexRoutingPinnedAccountKey)
		}
		return nil
	}

	switch args[0] {
	case "claude":
		return runProxyClaudePin(args[1:], deps)
	case "codex":
		return runProxyCodexPin(ctx, args[1:], deps)
	default:
		return errors.New("proxy pin provider required: use claude or codex")
	}
}

func runProxyClaudePin(args []string, deps proxyCodexDefaultDependencies) error {
	cfg, err := deps.LoadConfig()
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}

	// cq proxy pin claude — show current pin
	if len(args) == 0 {
		if cfg.PinnedClaudeAccount == "" {
			fmt.Fprintln(deps.Stdout, "Claude proxy pin: not configured.")
		} else {
			fmt.Fprintf(deps.Stdout, "Claude proxy pin: %q\n", cfg.PinnedClaudeAccount)
		}
		return nil
	}

	// cq proxy pin claude --clear
	if len(args) == 1 && args[0] == "--clear" {
		cfg.PinnedClaudeAccount = ""
		if err := deps.SaveConfig(cfg); err != nil {
			return fmt.Errorf("save config: %w", err)
		}
		fmt.Fprintln(deps.Stdout, "Claude proxy pin cleared.")
		fmt.Fprintln(deps.Stdout, "A running proxy will pick up the change shortly.")
		return nil
	}

	// cq proxy pin claude <email-or-uuid>
	if len(args) == 1 {
		arg := args[0]
		lower := strings.ToLower(arg)

		// Reject reserved words that look like commands but aren't flags.
		if lower == "clear" || lower == "remove" {
			fmt.Fprintf(os.Stderr, "Usage: cq proxy pin claude [--clear | <email-or-account-uuid>]\n")
			return fmt.Errorf("reserved word %q is not valid; did you mean --clear?", arg)
		}

		// Reject any argument that looks like an unknown flag.
		if strings.HasPrefix(arg, "-") {
			fmt.Fprintf(os.Stderr, "Usage: cq proxy pin claude [--clear | <email-or-account-uuid>]\n")
			return fmt.Errorf("unknown flag %q", arg)
		}

		cfg.PinnedClaudeAccount = arg
		if err := deps.SaveConfig(cfg); err != nil {
			return fmt.Errorf("save config: %w", err)
		}
		fmt.Fprintf(deps.Stdout, "Claude proxy pin: %q\n", arg)
		fmt.Fprintln(deps.Stdout, "A running proxy will pick up the change shortly.")
		return nil
	}

	fmt.Fprintf(os.Stderr, "Usage: cq proxy pin claude [--clear | <email-or-account-uuid>]\n")
	return fmt.Errorf("unexpected arguments")
}

func runProxyCodexPin(ctx context.Context, args []string, deps proxyCodexDefaultDependencies) error {
	if len(args) > 1 || (len(args) == 1 && args[0] != "--clear" && strings.HasPrefix(args[0], "-")) {
		return errors.New("usage: cq proxy pin codex [--clear | <account-reference>]")
	}
	if len(args) == 0 || args[0] == "--clear" {
		cfg, err := deps.LoadConfig()
		if err != nil {
			return fmt.Errorf("load config: %w", err)
		}
		if len(args) == 0 {
			if cfg.CodexRoutingPinnedAccountKey == "" {
				fmt.Fprintln(deps.Stdout, "Codex proxy pin: not configured.")
			} else {
				fmt.Fprintf(deps.Stdout, "Codex proxy pin: %q\n", cfg.CodexRoutingPinnedAccountKey)
			}
			return nil
		}
		cfg.CodexRoutingPinnedAccountKey = ""
		if err := deps.SaveConfig(cfg); err != nil {
			return fmt.Errorf("save config: %w", err)
		}
		fmt.Fprintln(deps.Stdout, "Codex proxy pin cleared.")
		fmt.Fprintln(deps.Stdout, "Restart proxy to apply change.")
		return nil
	}

	inventory, err := deps.ListInventory(ctx)
	if err != nil || proxyCodexDefaultInventoryIncomplete(inventory) {
		return errors.New("list Codex account inventory: unavailable")
	}
	aliases, err := deps.LoadAliasIndex()
	if err != nil {
		return errors.New("load Codex account aliases: unavailable")
	}
	accountKey, err := codexprov.ResolveAccountReference(inventory, aliases, args[0])
	if err != nil {
		return err
	}
	cfg, err := deps.LoadConfig()
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	cfg.CodexRoutingPinnedAccountKey = accountKey
	if err := deps.SaveConfig(cfg); err != nil {
		return fmt.Errorf("save config: %w", err)
	}
	fmt.Fprintf(deps.Stdout, "Codex proxy pin: %q\n", string(accountKey))
	fmt.Fprintln(deps.Stdout, "Restart proxy to apply change.")
	return nil
}

type proxyCommandOptions struct {
	Port                       int
	MigrateLegacyManaged       bool
	JSON                       bool
	RuntimeRole                *proxy.RuntimeRoleManifestV1
	LinuxValidationCandidateFD int
}

type proxyRegistryDependencies struct {
	FS                        fsutil.FileSystem
	HomeDir                   string
	Roots                     userdirs.Roots
	HTTPClient                httputil.Doer
	CodexHTTPClient           httputil.Doer
	CodexClientVersion        string
	ResolveCodexClientVersion func() string
	ClaudeToken               func() (string, error)
	CredentialAuthority       codexRegistryCredentialAuthority
	Env                       func(string) string
	Stderr                    io.Writer
}

func newProxyRegistryPipeline(cfg *proxy.Config, deps proxyRegistryDependencies) (*registryPipeline, error) {
	if cfg == nil {
		return nil, fmt.Errorf("registry pipeline: missing proxy config")
	}
	codexClient := deps.CodexHTTPClient
	if cfg.CodexWireGuardProfile != "" && codexClient == nil {
		return nil, errors.New("registry pipeline: WireGuard requires the runtime-owned Codex egress client")
	}
	if cfg.CodexEgressProxy != "" && codexClient == nil {
		egress, err := proxy.NewCodexEgress(cfg.CodexEgressProxy)
		if err != nil {
			return nil, err
		}
		codexClient = httputil.NewClientWithTransport(30*time.Second, version, egress.HTTP)
	}
	return newRegistryPipelineWithCodexAuthority(registryPipelineOptions{
		FS:                        deps.FS,
		HomeDir:                   deps.HomeDir,
		Roots:                     deps.Roots,
		ClaudeUpstream:            cfg.ClaudeUpstream,
		CodexUpstream:             cfg.CodexUpstream,
		HTTPClient:                deps.HTTPClient,
		CodexHTTPClient:           codexClient,
		CodexClientVersion:        deps.CodexClientVersion,
		ResolveCodexClientVersion: deps.ResolveCodexClientVersion,
		ClaudeToken:               deps.ClaudeToken,
		Env:                       deps.Env,
		Stderr:                    deps.Stderr,
	}, deps.CredentialAuthority)
}

func codexHealthFromInventory(inventory codexprov.Inventory) proxy.CodexHealth {
	health := proxy.CodexHealth{
		AccountCount:      len(inventory.Accounts),
		AccountCountKnown: true,
		HealthCode:        "ok",
		ExternalSources:   make([]proxy.CodexSourceHealth, len(inventory.ExternalSources)),
	}
	if len(inventory.Accounts) > 0 && codexDispatchableAccountCount(inventory) == 0 {
		health.HealthCode = "unroutable"
	}
	for i, source := range inventory.ExternalSources {
		health.ExternalSources[i] = proxy.CodexSourceHealth{
			Name: source.Name, CandidateCount: source.CandidateCount,
			HealthCode: codexSourceHealthCode(source.ErrorCode, source.OptionalAbsent),
		}
	}
	return health
}

func codexDispatchableAccountCount(inventory codexprov.Inventory) int {
	count := 0
	for _, account := range inventory.Accounts {
		if !account.Routable || account.Unstable || account.Identity.AccountID == "" || account.Identity.UserID == "" {
			continue
		}
		for _, candidate := range account.Candidates {
			if candidate.Routable && !candidate.DispatchBlocked && candidate.Ref.AccountKey == account.Key && candidate.Ref.CandidateID != "" && candidate.Revision != "" {
				count++
				break
			}
		}
	}
	return count
}

func codexSourceHealthCode(code string, optionalAbsent bool) string {
	if optionalAbsent {
		return "ok"
	}
	switch code {
	case "":
		return "ok"
	case "unavailable", "invalid", "invalid_manifest", "unsafe_path", "stale_revision", "identity_mismatch", "fingerprint_mismatch", "fetch_error":
		return code
	default:
		return "unknown"
	}
}

func writeCodexHealthDiagnostics(w io.Writer, health proxy.CodexHealth) {
	if health.AccountCountKnown {
		fmt.Fprintf(w, "cq: codex accounts: %d\n", health.AccountCount)
	} else {
		fmt.Fprintf(w, "cq: codex accounts: unknown health=%s\n", health.HealthCode)
	}
	for _, source := range health.ExternalSources {
		fmt.Fprintf(w, "cq: codex source: name=%s candidates=%d health=%s\n", source.Name, source.CandidateCount, source.HealthCode)
	}
}

func parseProxyCommandOptions(args []string) (proxyCommandOptions, error) {
	return parseProxyCommandOptionsFor("proxy start", args)
}

func parseProxyCommandOptionsFor(command string, args []string) (proxyCommandOptions, error) {
	var opts proxyCommandOptions
	if command == "proxy start" && len(args) > 0 && args[0] == "--runtime-role" {
		manifest, port, err := proxy.ParseRuntimeRoleCommandArguments(args)
		if err != nil {
			return opts, err
		}
		opts.Port = port
		opts.RuntimeRole = &manifest
		return opts, nil
	}
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--port":
			if i+1 >= len(args) {
				return opts, fmt.Errorf("%s: --port requires a value", command)
			}
			port, err := strconv.Atoi(args[i+1])
			if err != nil || port <= 0 || port > 65535 {
				return opts, fmt.Errorf("%s: invalid port %q", command, args[i+1])
			}
			opts.Port = port
			i++
		case "--migrate-legacy-managed":
			if command != "proxy start" {
				return opts, fmt.Errorf("%s: unknown argument %s", command, args[i])
			}
			opts.MigrateLegacyManaged = true
		case "--linux-validation-candidate-fd":
			if command != "proxy start" || i+1 >= len(args) || opts.LinuxValidationCandidateFD != 0 {
				return opts, fmt.Errorf("%s: invalid Linux validation candidate controller", command)
			}
			fd, err := strconv.Atoi(args[i+1])
			if err != nil || fd != 3 {
				return opts, fmt.Errorf("%s: invalid Linux validation candidate controller", command)
			}
			opts.LinuxValidationCandidateFD = fd
			i++
		case "--json":
			if command != "proxy status" {
				return opts, fmt.Errorf("%s: unknown argument", command)
			}
			opts.JSON = true
		default:
			return opts, fmt.Errorf("%s: unknown argument %s", command, args[i])
		}
	}
	return opts, nil
}

func listProxyCodexStartupInventory(ctx context.Context, inventory codexprov.CredentialInventory) (codexprov.Inventory, error) {
	return inventory.List(ctx)
}

func runProxyStart(opts proxyCommandOptions) (returnErr error) {
	if opts.LinuxValidationCandidateFD != 0 {
		handled, err := runProxyValidationCandidateFn(context.Background(), opts, version)
		if handled {
			return err
		}
		return errors.New("proxy validation candidate is unavailable")
	}
	var supervisorRole *proxy.RuntimeRoleManifestV1
	var workerRole *proxy.RuntimeRoleManifestV1
	var workerFiles proxy.RuntimeRoleFiles
	var supervisorFiles proxy.RuntimeRoleFiles
	var supervisorHolder proxy.LifecycleHolderProof
	var supervisorLauncher proxy.RuntimeWorkerLauncher
	if opts.RuntimeRole != nil {
		if opts.RuntimeRole.Role == proxy.RuntimeRoleWorker {
			workerRole = opts.RuntimeRole
			if reserved := os.NewFile(uintptr(proxy.RuntimeListenerFD), "runtime-reserved"); reserved != nil {
				_ = reserved.Close()
			}
			workerFiles = proxy.RuntimeRoleFiles{
				Lifecycle: os.NewFile(uintptr(workerRole.LifecycleFD), "runtime-lifecycle"),
				Control:   os.NewFile(uintptr(workerRole.ControlFD), "runtime-control"),
				Secret:    os.NewFile(uintptr(workerRole.SecretFD), "runtime-secret"),
				Work:      os.NewFile(uintptr(workerRole.WorkFD), "runtime-work"),
			}
			if err := proxy.ValidateRuntimeRoleFiles(*workerRole, workerFiles); err != nil {
				_ = workerFiles.Close()
				return err
			}
			defer func() { returnErr = errors.Join(returnErr, workerFiles.Close()) }()
		}
		if opts.RuntimeRole.Role != proxy.RuntimeRoleSupervisor && opts.RuntimeRole.Role != proxy.RuntimeRoleWorker {
			return proxy.ErrRuntimeRoleManifest
		}
		if opts.RuntimeRole.Role == proxy.RuntimeRoleSupervisor {
			supervisorRole = opts.RuntimeRole
			supervisorFiles = proxy.RuntimeRoleFiles{
				Listener:  os.NewFile(uintptr(supervisorRole.ListenerFD), "runtime-listener"),
				Lifecycle: os.NewFile(uintptr(supervisorRole.LifecycleFD), "runtime-lifecycle"),
				Control:   os.NewFile(uintptr(supervisorRole.ControlFD), "runtime-control"),
				Secret:    os.NewFile(uintptr(supervisorRole.SecretFD), "runtime-secret"),
			}
			if err := proxy.ValidateRuntimeRoleFiles(*supervisorRole, supervisorFiles); err != nil {
				_ = supervisorFiles.Close()
				return err
			}
			secret, err := proxy.ReadRuntimeSecret(supervisorFiles.Secret)
			supervisorFiles.Secret = nil
			if err != nil {
				_ = supervisorFiles.Close()
				return err
			}
			secret.Destroy()
			var holderErr error
			supervisorHolder, holderErr = proxy.RuntimeLifecycleHolder(supervisorFiles.Lifecycle, hex.EncodeToString(supervisorRole.LifecycleHolderIdentityDigest[:]))
			if holderErr != nil {
				_ = supervisorFiles.Close()
				return holderErr
			}
			var launcherErr error
			supervisorLauncher, launcherErr = newProxyRuntimeWorkerLauncherFn(*supervisorRole, supervisorHolder)
			if launcherErr != nil {
				_ = supervisorFiles.Close()
				return launcherErr
			}
			defer func() { returnErr = errors.Join(returnErr, supervisorFiles.Close()) }()
		}
	}
	if workerRole != nil {
		handled, err := runProxyValidationCandidateWorkerFn(context.Background(), *workerRole, workerFiles)
		if handled {
			workerFiles = proxy.RuntimeRoleFiles{}
			return err
		}
	}
	roots, err := userdirs.Default()
	if err != nil {
		return fmt.Errorf("resolve CQ directories: %w", err)
	}
	stopStderrRetention, stderrRetentionErr := startProxyServiceStderrRetention(roots.Logs)
	if stderrRetentionErr != nil {
		fmt.Fprintf(os.Stderr, "cq: service stderr retention unavailable: %v\n", stderrRetentionErr)
	}
	defer func() {
		if err := stopStderrRetention(); err != nil {
			returnErr = errors.Join(returnErr, fmt.Errorf("service stderr shutdown: %w", err))
		}
	}()
	var adoptedListener net.Listener
	if supervisorRole == nil && workerRole == nil {
		adoptedListener, err = adoptProxyListenerFn()
	}
	if err != nil {
		return err
	}
	if adoptedListener != nil {
		defer func() {
			if adoptedListener != nil {
				returnErr = errors.Join(returnErr, adoptedListener.Close())
			}
		}()
		err = runProxyAdoptedRuntimeFn(context.Background(), adoptedListener, serveRuntimeSupervisor)
		adoptedListener = nil
		return err
	}
	if supervisorRole != nil {
		// The validated supervisor must publish the shared owner before its
		// first worker launches, just like the adopted-listener supervisor.
		listener, listenerErr := net.FileListener(supervisorFiles.Listener)
		if listenerErr != nil {
			return listenerErr
		}
		egressCfg, cfgErr := loadRuntimeEgressConfig(listener)
		_ = listener.Close()
		if cfgErr != nil {
			return cfgErr
		}
		owner, ownerErr := proxy.StartRuntimeEgress(context.Background(), egressCfg, fsutil.OSFileSystem{})
		if ownerErr != nil {
			return ownerErr
		}
		defer func() { returnErr = errors.Join(returnErr, owner.Close()) }()
		setRuntimeWorkerPort(supervisorLauncher, egressCfg.Port)
		store, err := proxy.OpenNormalCallerAdmissionStore(fsutil.OSFileSystem{}, proxy.NormalCallerAdmissionPath(roots.State))
		if err != nil {
			return err
		}
		defer store.Close()
		configure, closeRescue, rescueErr := runtimeRescueConfiguration(context.Background(), store, owner)
		if rescueErr != nil {
			return rescueErr
		}
		defer func() { returnErr = errors.Join(returnErr, closeRescue()) }()
		err = proxy.RunValidatedRuntimeSupervisorRole(context.Background(), *supervisorRole, proxy.RuntimeSupervisorRoleDependencies{
			Files: supervisorFiles, SupervisorHolder: supervisorHolder, Launcher: supervisorLauncher,
			Checkpoints: &proxy.RuntimeHashCheckpointStore{}, CallerAdmissions: store,
			WorkerManifest: proxy.WorkerManifestV1{SchemaVersion: 1, WorkerArtifactDigest: hex.EncodeToString(supervisorRole.ManifestDigest[:])},
			Serve:          serveRuntimeSupervisor, Configure: configure,
		})
		supervisorFiles = proxy.RuntimeRoleFiles{}
		return err
	}
	intent, err := claimInstalledHTTPValidationStartupRequest(
		version,
		consumeInstalledHTTPValidationStartupRequestFn,
		invalidateInstalledHTTPValidationMarkerFn,
	)
	if err != nil {
		return err
	}
	cfg, err := loadProxyStartConfigFn()
	if err != nil {
		return err
	}
	configuredPort := cfg.Port
	if opts.Port != 0 {
		cfg.Port = opts.Port
	}
	if err := proxy.ValidateCodexEgressSettings(cfg.CodexEgressProxy, cfg.CodexWireGuardProfile); err != nil {
		return err
	}
	if intent != nil {
		return runInstalledHTTPValidationStartupFn(context.Background(), cfg, version, intent)
	}
	useAuthoritativeCodexRouting(cfg)
	if workerRole == nil && opts.LinuxValidationCandidateFD == 0 {
		handled, err := runProxyOwnedRuntimeFn(context.Background(), cfg.Port, serveRuntimeSupervisor)
		if handled {
			return err
		}
	}
	codexClientBuild := defaultCodexRoutingClientBuild()
	fsys := fsutil.OSFileSystem{}
	var codexEgress *proxy.CodexEgress
	var standaloneListener *net.TCPListener
	switch {
	case workerRole != nil:
		codexEgress, err = proxy.OpenRuntimeEgressClient(cfg.Port, fsys)
	case runtime.GOOS == "windows":
		// Claim this runtime's port before publishing its egress descriptor.
		standaloneListener, err = net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: cfg.Port})
		if err != nil {
			return err
		}
		defer standaloneListener.Close()
		codexEgress, err = proxy.StartRuntimeEgress(context.Background(), cfg, fsys)
	default:
		codexEgress, err = proxy.OpenReloadingCodexEgress(context.Background(), cfg, fsys)
	}
	if err != nil {
		return err
	}
	defer func() { returnErr = errors.Join(returnErr, codexEgress.Close()) }()
	var resilienceState *proxy.ProxyResilienceState
	if stateDir := cfg.ResolvedProxyResilienceStateDir(); stateDir != "" {
		resilienceState, err = proxy.OpenProxyResilienceState(context.Background(), proxy.ProxyResilienceStateOptions{
			FS: fsys, Root: stateDir, Random: rand.Reader, Now: time.Now, SkipRuntimeMode: workerRole != nil,
		})
		if err != nil {
			return fmt.Errorf("proxy resilience state: %w", err)
		}
		defer func() { returnErr = errors.Join(returnErr, resilienceState.Close()) }()
	}
	refreshClient := newHTTPClientFn(30*time.Second, version)
	cacheProfiler, profileErr := openDefaultCacheProfiler(cfg, roots)
	if profileErr != nil {
		fmt.Fprintln(os.Stderr, "cq: cache profiling unavailable; routing continues without cache evidence")
	} else if cacheProfiler != nil {
		defer func() {
			if err := cacheProfiler.Close(); err != nil {
				returnErr = errors.Join(returnErr, fmt.Errorf("cache profiling shutdown: %w", err))
			}
		}()
	}
	codexHTTPClient := httputil.NewClientWithTransport(30*time.Second, version, codexEgress.HTTP)
	if cacheProfiler != nil {
		codexHTTPClient = cacheProfiler.WrapClient(codexHTTPClient)
	}
	servingAttestor := proxy.NewServingAttestor()
	httpRequirements, _ := proxy.DefaultCodexRoutingRequirements(version, codexClientBuild)
	activeCanary, err := openProxyCodexCanary(
		fsys,
		proxy.CodexCanaryPath(roots.State),
		roots.Config,
		roots.State,
		httpRequirements,
	)
	if err != nil {
		return fmt.Errorf("Codex canary startup: %w", err)
	}
	if activeCanary != nil {
		if err := validateCodexCanaryStartConfig(cfg); err != nil {
			_ = activeCanary.Close()
			return err
		}
		defer func() {
			returnErr = errors.Join(returnErr, activeCanary.Close())
		}()
	}
	legacyFinaliseVerifier := newProxyLegacyMaintenanceFinaliseVerifier(version, codexClientBuild, cfg.Port, servingAttestor)
	openCredentialControl := func(ctx context.Context) (*codexprov.CredentialControl, error) {
		return codexprov.OpenDefaultRecoveringCredentialRefreshControlWithLegacyMaintenanceVerifierAndRecoveryRecorder(
			ctx, fsys, codexHTTPClient, legacyFinaliseVerifier,
			codexprov.CredentialEndpointRecoveryRecorderFunc(codexCanaryEndpointRecoveryRecorder(activeCanary)),
			proxy.OpenCodexRefreshAuthority,
		)
	}
	credentialControl, err := openProxyCredentialAuthority(workerRole != nil, configuredPort, opts.Port, openCredentialControl)
	if err != nil {
		return fmt.Errorf("Codex credential coordinator: %w", err)
	}
	defer func() {
		if closeErr := credentialControl.Close(); closeErr != nil {
			returnErr = errors.Join(returnErr, fmt.Errorf("close Codex credential coordinator: %w", closeErr))
		}
	}()
	if opts.MigrateLegacyManaged {
		migration, migrateErr := credentialControl.MigrateLegacyManaged(context.Background())
		if migrateErr != nil {
			return fmt.Errorf("migrate legacy Codex managed records: %w", migrateErr)
		}
		fmt.Fprintf(os.Stderr, "cq: migrated legacy Codex managed records: %d\n", migration.Migrated)
	}
	codexRouting, err := proxy.OpenCodexRoutingRuntime(cfg, version, codexClientBuild)
	if err != nil {
		return fmt.Errorf("Codex routing modes: %w", err)
	}
	if err := validateProxyCodexCanaryRuntime(activeCanary, codexRouting); err != nil {
		return err
	}
	codexContinuity, err := openProxyCodexContinuity(proxyCodexContinuityDependencies{
		FS:        fsys,
		StateDir:  cfg.ResolvedCodexContinuityStateDir(roots.State),
		Routing:   codexRouting,
		Retention: time.Duration(cfg.CodexLeaseRetentionDays) * 24 * time.Hour,
		Now:       time.Now,
		Authority: credentialControl,
		Canary:    activeCanary,
	})
	if err != nil {
		return fmt.Errorf("Codex continuity: %w", err)
	}
	if codexContinuity != nil {
		defer func() {
			returnErr = errors.Join(returnErr, proxyCodexContinuityCloseError(codexContinuity.Close()))
		}()
	}
	accounts := discoverClaudeAccountsFn()
	var emails []string
	for _, a := range accounts {
		if a.Email != "" {
			emails = append(emails, a.Email)
		}
	}
	fmt.Fprintf(os.Stderr, "cq: claude accounts: %d", len(accounts))
	if len(emails) > 0 {
		fmt.Fprintf(os.Stderr, " (%s)", strings.Join(emails, ", "))
	}
	fmt.Fprintln(os.Stderr)

	discover := proxy.ClaudeDiscoverer(discoverClaudeAccountsFn)
	activeEmail := proxy.ActiveEmailFunc(activeClaudeEmailFn)
	claudeProvider := claudeprov.New(refreshClient)
	quotaCache := proxy.NewQuotaCache(claudeProvider.FetchAccountUsage, roots.Cache)
	baseSelector := proxy.NewAccountSelector(discover, activeEmail, quotaCache)
	affinitySelector := proxy.NewSessionAffinitySelector(baseSelector, discover, quotaCache)
	selector := proxy.NewPinnedClaudeSelector(affinitySelector, discover, cfg.PinnedClaudeAccount, quotaCache)
	selector.SetPinExpireFunc(clearPersistedClaudePin)
	if cfg.PinnedClaudeAccount != "" {
		fmt.Fprintf(os.Stderr, "cq: pinned claude account: %s\n", cfg.PinnedClaudeAccount)
	}
	proxyCtx, proxyCancel := context.WithCancel(context.Background())
	defer proxyCancel()
	notificationPublisher := desktopnotify.NewPublisher(fsys, roots.State, cfg.DisabledNotifications)
	publishNotification, stopNotificationDispatcher := startCQNotificationDispatcher(proxyCtx, notificationPublisher)
	defer stopNotificationDispatcher()
	var quotaNotifications cqQuotaNotificationTracker
	quotaAlertsEnabled := notificationPublisher.Enabled(desktopnotify.AccountExhausted) || notificationPublisher.Enabled(desktopnotify.FreeResetApplied)
	peakHold := proxy.NewZAIPeakHold(cfg)
	startProxyConfigReload(proxyCtx, selector, peakHold)

	accountsMgr := &claudeprov.Accounts{HTTP: refreshClient}
	switcher := proxy.AccountSwitcher(func(ctx context.Context, email string) error {
		_, err := accountsMgr.Switch(ctx, email)
		return err
	})

	transport := &proxy.TokenTransport{
		Selector:    selector,
		Refresher:   claudeprov.RefreshToken,
		Persister:   proxy.DefaultPersister,
		Switcher:    switcher,
		RefreshHTTP: refreshClient,
		Quota:       quotaCache,
		Inner:       http.DefaultTransport,
	}

	// Codex account discovery is owned by the credential coordinator.
	codexInventory, err := listProxyCodexStartupInventory(context.Background(), credentialControl)
	if err != nil {
		return fmt.Errorf("Codex credential inventory: %w", err)
	}
	codexRoutingInventory, codexContinuityInventory := newProxyCodexRoutingInventories(
		credentialControl,
		cfg.CodexRoutingAccountKeys,
		cfg.CodexRoutingPinnedAccountKey,
	)
	codexInventory, err = codexRoutingInventory.List(context.Background())
	if err != nil {
		return fmt.Errorf("Codex routing inventory: %w", err)
	}
	codexCallerInventory, err := codexContinuityInventory.List(context.Background())
	if err != nil {
		return fmt.Errorf("Codex caller inventory: %w", err)
	}
	buildCallerCredentials := normalCallerCredentialsFromInventory
	if standaloneListener != nil {
		buildCallerCredentials = standaloneSystemCallerCredentials
	}
	runtimeCallerCredentials, err := buildCallerCredentials(context.Background(), cfg, accounts, codexCallerInventory, codexContinuityInventory, credentialControl)
	if err != nil {
		return fmt.Errorf("normal caller index: %w", err)
	}
	codexQuotaCache := proxy.NewCodexQuotaCache(roots.Cache)
	codexCapacity := codexQuotaCache.CodexCapacityLedger()
	codexReserve, err := proxy.OpenCodexReserve(fsys, filepath.Join(roots.State, "codex-reserve.json"), codexCapacity, credentialControl, time.Now)
	if err != nil {
		return fmt.Errorf("Codex reserve: %w", err)
	}
	codexCapacity.Reserve = codexReserve
	// Bind reserve forecasting before the capacity refresher starts using it.
	resetService, resetServiceErr := newCodexResetService(fsys, credentialControl, codexHTTPClient, roots)
	if resetServiceErr != nil {
		return fmt.Errorf("Codex reset scheduler: %w", resetServiceErr)
	}
	resetService.Notify = publishNotification
	resetService.ObservePlan = startResetShadow(proxyCtx, fsys, roots.Cache)
	if notificationPublisher.Enabled(desktopnotify.ResetAvailable) {
		defer startCQNotificationPoll(proxyCtx, 5*time.Minute, func(ctx context.Context, _ time.Time) error {
			return resetService.ObserveResetCredits(ctx)
		})()
	}
	if notificationPublisher.Enabled(desktopnotify.ResetAnnounced) || notificationPublisher.Enabled(desktopnotify.FreeResetApplied) {
		readEvents := localCodexResetNotificationSource(fsys, roots.Cache)
		defer startCQNotificationPoll(proxyCtx, time.Minute, func(ctx context.Context, now time.Time) error {
			for _, event := range readEvents(ctx, now) {
				publishNotification(ctx, event)
			}
			return nil
		})()
	}
	reserveHistory, err := history.New(fsys, roots.Cache)
	if err != nil {
		return fmt.Errorf("Codex reserve history: %w", err)
	}
	reserveForecast := newCodexReserveForecast(reserveHistory.ReadEstimates, time.Now)
	withResetAnnouncement := func(state codexprov.ResetAutomationState) codexprov.ResetAutomationState {
		announcement := readCodexResetAnnouncement(fsys, roots.Cache).ResetAt
		if state.SharedPlan != nil && announcement.IsZero() {
			announcement = state.AnnouncedResetAt
		}
		return state.WithAnnouncedReset(time.Now(), announcement)
	}
	codexReserve.Schedule = func() (codexprov.ResetAutomationState, error) {
		state, err := readCodexReserveSchedule(resetService.Schedule.Load, resetService.Attempts.Pending)
		if err != nil {
			return state, err
		}
		return withResetAnnouncement(state), nil
	}
	resetScheduler := proxy.NewCodexResetScheduler(resetService.StepSchedule, time.Now)
	resetScheduler.LoadSchedule = codexReserve.Schedule
	resetScheduler.LoadRefillSchedule = func() (codexprov.ResetAutomationState, error) {
		state, err := resetService.Schedule.Load()
		if err != nil {
			return state, err
		}
		state = withResetAnnouncement(state)
		if resetService.SharedReset == nil {
			// The authoritative store is local. Any shared preview is advisory.
			state.SharedPlan = nil
		}
		return state, nil
	}
	codexCapacity.ResetCreditExpiry = resetScheduler.CreditExpiry
	codexCapacity.WeeklyRoutePriority = resetScheduler.WeeklyRoutePriority
	codexReserve.DrainRate = reserveForecast.DrainRate
	resetService.Reserve = func(context.Context, codexprov.ResetAccountSnapshot, []quota.Result, time.Time) (quota.ReservePolicy, error) {
		return codexReserve.Policy(), nil
	}
	codexObserver, codexWebSocketObserver, err := newProxyCodexV2Observers(proxyCodexV2ObserverDependencies{
		Routing:    codexRouting,
		Continuity: codexContinuity,
		Capacity:   codexCapacity,
	})
	if err != nil {
		return fmt.Errorf("Codex turn observer: %w", err)
	}
	codexObserver.SetCanary(activeCanary)

	writeCodexHealthDiagnostics(os.Stderr, codexHealthFromInventory(codexInventory))
	codexHealthTracker := newCodexHealthTrackerWithRoutingDefaultInventory(
		codexRoutingInventory,
		codexContinuityInventory,
		cfg.CodexRoutingDefaultAccountKey,
		codexHealthFromInventory(codexInventory),
	)

	codexRequestScope := &proxy.CodexRequestScope{
		Inventory: codexRoutingInventory,
	}
	codexAttemptExecutor := &proxy.CodexAttemptExecutor{
		Reserve:   codexReserve,
		Inventory: credentialControl,
		Secrets:   credentialControl,
		Transport: &proxy.CodexTokenTransport{
			Inner: codexEgress.HTTP,
		},
	}
	codexRequestRouter := &proxy.CodexRequestRouter{
		Scope:     codexRequestScope,
		Executor:  codexAttemptExecutor,
		Refresher: credentialControl,
		Capacity:  codexCapacity,
	}
	// Usage refresh covers the full inventory, independent of routing allowlists.
	codexUsageRouter := *codexRequestRouter
	codexUsageRouter.Scope = &proxy.CodexRequestScope{Inventory: credentialControl}
	codexCapacityRefresher, err := newProxyCodexRoutingCapacityRefresher(cfg.CodexUpstream, &codexUsageRouter, codexCapacity)
	if err != nil {
		return err
	}
	codexCapacityRefresher.IntervalForAccount = codexReserve.RefreshInterval
	codexReserve.Refresher = codexCapacityRefresher
	codexCapacityRefresher.OnInventory = func(inventory codexprov.Inventory) {
		reserveForecast.ObserveInventory(inventory)
		codexReserve.ObserveInventory(inventory)
	}
	codexCapacityRefresher.OnUsage = reserveForecast.ObserveUsage
	if quotaAlertsEnabled {
		codexCapacityRefresher.OnUsage = func(account codexprov.AccountKey, result quota.Result, observed time.Time) {
			reserveForecast.ObserveUsage(account, result, observed)
			for _, event := range quotaNotifications.observe("Codex", string(account), result, observed) {
				publishNotification(proxyCtx, event)
			}
		}
	}
	if codexContinuity != nil {
		codexCapacity.OnReset = func(event proxy.CodexQuotaResetEvent) error {
			_, err := codexContinuity.Coordinator.RedistributeTaskAffinitiesForReset(proxyCtx, event.AccountKey, event.EventID)
			if err != nil {
				fmt.Fprintln(os.Stderr, "cq: Codex reset redistribution unavailable; retry pending")
			}
			return err
		}
	}
	codexRefreshDone := make(chan struct{})
	go func() {
		defer close(codexRefreshDone)
		defer func() {
			if recover() != nil {
				fmt.Fprintln(os.Stderr, "cq: Codex usage refresh stopped after panic")
			}
		}()
		codexCapacityRefresher.Run(proxyCtx, credentialControl)
	}()
	defer func() { proxyCancel(); <-codexRefreshDone }()
	codexSelector := proxy.NewCodexInventorySelector(codexRoutingInventory, codexQuotaCache, codexCapacityRefresher)
	codexRequestScope.Chooser = codexSelector
	codexWebSocketExecutor := proxy.NewCodexWebSocketAttemptExecutor(credentialControl, credentialControl)
	codexWebSocketExecutor.Reserve = codexReserve
	codexWebSocketExecutor.Dialer = codexEgress.WebSocket
	extraCreditPolicy, err := codexprov.DefaultExtraCreditsPolicy()
	if err != nil {
		return fmt.Errorf("Codex extra credits policy: %w", err)
	}
	extraCreditUsageURL, err := proxy.CodexPrimerUsageURL(cfg.CodexUpstream)
	if err != nil {
		return err
	}
	extraCreditGuard := &proxy.CodexExtraCreditsGuard{
		Policy:    extraCreditPolicy,
		Inventory: credentialControl,
		Usage:     &proxy.CodexPrimerUsageReader{Router: &codexUsageRouter, UsageURL: extraCreditUsageURL},
	}
	codexAttemptExecutor.ExtraCredits = extraCreditGuard
	codexWebSocketExecutor.ExtraCredits = extraCreditGuard
	codexCapacity.ExtraCredits = extraCreditGuard

	if err := proxy.WriteClaudeCodeModelCapabilitiesCache(); err != nil {
		fmt.Fprintf(os.Stderr, "cq: model capabilities cache: %v (continuing without cache write)\n", err)
	}

	homeDir, homeErr := fsys.UserHomeDir()
	if homeErr != nil {
		fmt.Fprintf(os.Stderr, "cq: registry: resolve home dir: %v (registry disabled)\n", homeErr)
	}
	var pipeline *registryPipeline
	if homeErr == nil {
		pipeline, err = newProxyRegistryPipeline(cfg, proxyRegistryDependencies{
			FS:                        fsys,
			HomeDir:                   homeDir,
			Roots:                     roots,
			HTTPClient:                refreshClient,
			CodexHTTPClient:           codexHTTPClient,
			CodexClientVersion:        codexClientBuild,
			ResolveCodexClientVersion: defaultCodexRoutingClientBuild,
			ClaudeToken:               firstClaudeAccessToken,
			CredentialAuthority:       newCodexRegistryControlAdapter(credentialControl),
			Env:                       os.Getenv,
			Stderr:                    os.Stderr,
		})
		if err != nil {
			fmt.Fprintf(os.Stderr, "cq: registry: configure: %v (registry disabled)\n", err)
			pipeline = nil
		}
	}

	var catalog *modelregistry.Catalog
	var registryRefresher *modelregistry.Refresher
	publishRegistry := func() {}
	if pipeline != nil {
		catalog = pipeline.Catalog
		registryRefresher = pipeline.Refresher
		publishRegistry = pipeline.Publish
	}

	var proxyRefresher proxy.RegistryRefresher
	if registryRefresher != nil {
		refreshRegistry := func(ctx context.Context) (modelregistry.RefreshDiagnostics, error) {
			diag, err := registryRefresher.Refresh(ctx)
			writeRegistrySourceDiagnostics(os.Stderr, diag)
			if err == nil || diag.Replaced {
				publishRegistry()
			}
			return diag, err
		}
		proxyRefresher = proxy.RegistryRefresherFunc(refreshRegistry)
		initialRefreshCtx, initialRefreshCancel := context.WithTimeout(context.Background(), 30*time.Second)
		_, err := refreshRegistry(initialRefreshCtx)
		if err != nil {
			fmt.Fprintf(os.Stderr, "cq: registry: initial refresh failed: %v\n", err)
		}
		initialRefreshCancel()
		if pipeline.StartReconciler != nil {
			registryDone := pipeline.StartReconciler(proxyCtx)
			defer func() { proxyCancel(); <-registryDone }()
		}
	}

	codexPrimer, err := buildCodexPrimer(cfg, credentialControl.Owner(), codexRequestRouter, credentialControl, catalog, fsys)
	if err != nil {
		return err
	}
	var codexPrimerDone chan struct{}
	if cfg.CodexWindowPriming.Enabled && codexPrimer == nil {
		fmt.Fprintln(os.Stderr, "cq: Codex window priming configured; credential-coordinator delegate remains read-only")
	}
	if codexPrimer != nil {
		codexPrimer.OnError = func(err error) {
			fmt.Fprintf(os.Stderr, "cq: Codex window primer: %v\n", err)
		}
		codexPrimerDone = make(chan struct{})
		go func() {
			defer close(codexPrimerDone)
			defer func() {
				if recovered := recover(); recovered != nil {
					fmt.Fprintf(os.Stderr, "cq: Codex window primer panic: %v\n", recovered)
				}
			}()
			_ = codexPrimer.Run(proxyCtx)
		}()
		fmt.Fprintln(os.Stderr, "cq: Codex window priming enabled")
	}
	zcodeHTTP := zaiHTTPClient(0)
	if cacheProfiler != nil {
		zcodeHTTP = cacheProfiler.WrapClient(zcodeHTTP)
	}
	zcodeDevice, _ := zcodeDeviceMid()
	zcodeTokens := &zcode.ProjectTokenClient{HTTP: zcodeHTTP, Version: zcodeClientVersion}
	zcodeGateway := &zcode.Gateway{HTTP: zcodeHTTP, Signer: &zcode.Signer{HTTP: zcodeHTTP, Version: zcodeClientVersion}, Version: zcodeClientVersion, DeviceMid: zcodeDevice, Catalogue: &zcode.ModelCatalogue{HTTP: zcodeHTTP, Version: zcodeClientVersion}}
	zaiPrimer, err := buildZAIPrimer(cfg, roots, fsys, zaiHTTPClient(30*time.Second), catalog)
	if err != nil {
		fmt.Fprintln(os.Stderr, "cq: Z.ai window primer unavailable; automatic priming disabled")
		zaiPrimer = nil
	}
	if zaiPrimer != nil {
		zaiPrimer.Gateway = zcodeGateway
		zaiPrimer.ProjectTokens = zcodeTokens
		zaiPrimer.PeakHold = peakHold
		zaiPrimer.OnError = func(error) { fmt.Fprintln(os.Stderr, "cq: Z.ai window priming failed; inspect cq zai prime status") }
		zaiPrimerDone := make(chan struct{})
		go func() {
			defer close(zaiPrimerDone)
			defer func() {
				if recover() != nil {
					fmt.Fprintln(os.Stderr, "cq: Z.ai window primer panic")
				}
			}()
			_ = zaiPrimer.Run(proxyCtx)
		}()
		defer func() { proxyCancel(); <-zaiPrimerDone }()
	}
	zaiResetDeps := defaultZAIResetsDependencies()
	if notificationPublisher.Enabled(desktopnotify.ZCodeOffer) {
		offers := zcodeOfferNotifications{
			accounts: func() ([]zaiprov.Account, error) { return zaiprov.ReadSavedZCodeAccounts(fsys, roots.Config) },
			client:   zcode.Client{HTTP: zaiHTTPClient(15 * time.Second)},
			publish:  notificationPublisher.Publish,
		}
		defer startCQNotificationPoll(proxyCtx, time.Minute, func(ctx context.Context, _ time.Time) error {
			return offers.poll(ctx)
		})()
	}
	var latestZAI atomic.Pointer[zaiRoutingSnapshot]
	{
		zaiQuota := zaiprov.NewAccounts(zaiHTTPClient(15*time.Second), zaiResetDeps.Accounts)
		defer startCQNotificationPoll(proxyCtx, 2*time.Minute, func(ctx context.Context, now time.Time) error {
			previous := latestZAI.Load()
			results, err := zaiQuota.Fetch(ctx, now)
			if err == nil {
				latestZAI.CompareAndSwap(previous, &zaiRoutingSnapshot{at: now, results: results})
			}
			if !quotaAlertsEnabled {
				return err
			}
			for _, result := range results {
				for _, event := range quotaNotifications.observe("Z.ai", result.AccountID, result, now) {
					publishNotification(ctx, event)
				}
			}
			return err
		})()
	}
	if notificationPublisher.Enabled(desktopnotify.ResetAvailable) {
		defer startCQNotificationPoll(proxyCtx, 5*time.Minute, func(ctx context.Context, now time.Time) error {
			events, err := proxy.ZAIResetAvailabilityEvents(ctx, zaiResetDeps.Accounts, zaiResetDeps.Client, now)
			for _, event := range events {
				publishNotification(ctx, event)
			}
			return err
		})()
	}
	zaiResetScheduler, err := proxy.NewZAIResetScheduler(fsys, roots.State, zaiResetDeps.Accounts, zaiprov.ResetExecutor{
		Client: zaiResetDeps.Client, FS: fsys, StateDir: filepath.Join(roots.State, "zai-reset-attempts"), Now: time.Now, RequestID: zaiResetDeps.RequestID,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "cq: Z.ai reset schedule unavailable; scheduled resets disabled")
		zaiResetScheduler = nil
	}
	if zaiResetScheduler != nil {
		zaiResetScheduler.Notify = publishNotification
		zaiResetScheduler.Invalidate = func() {
			latestZAI.Store(&zaiRoutingSnapshot{})
			zaiResetDeps.Invalidate()
		}
		zaiResetScheduler.PeakHold = peakHold
		zaiResetScheduler.ReadUsageEstimates = reserveHistory.ReadUsageEstimates
		zaiResetDone := make(chan struct{})
		go func() {
			defer close(zaiResetDone)
			defer func() {
				if recover() != nil {
					fmt.Fprintln(os.Stderr, "cq: Z.ai reset scheduler panic")
				}
			}()
			_ = zaiResetScheduler.Run(proxyCtx)
		}()
		defer func() { proxyCancel(); <-zaiResetDone }()
	}

	// Start headroom compression bridge if configured.
	// HeadroomEnabled() returns true when either the legacy headroom bool is set
	// OR when an explicit headroom_mode is configured (e.g. "cache" without "headroom: true").
	var headroom *proxy.HeadroomBridge
	resolvedMode := cfg.ResolvedHeadroomMode()
	if cfg.HeadroomEnabled() {
		var err error
		headroom, err = proxy.StartHeadroomBridge()
		if err != nil {
			fmt.Fprintf(os.Stderr, "cq: headroom: %v (continuing without compression)\n", err)
		} else {
			headroom.Catalog = catalog
			fmt.Fprintf(os.Stderr, "cq: headroom compression enabled (mode: %s)\n", resolvedMode)
		}
	}
	var codexRoutes proxy.CodexHTTPRequestRouteSnapshotter
	var codexPlanRuntime proxy.CodexHTTPRequestPlanRuntime
	var codexLeaseInvalidator proxy.CodexLeaseInvalidator
	var codexLeaseRedistributor proxy.CodexLeaseRedistributor
	var sessionPolicy *proxy.SessionPolicyResolver
	var cyberRouting *proxy.RoutingPolicyStore
	var daybreakState proxy.CodexDaybreakState
	var dispatchPermits proxy.CallerDispatchPermitAuthority
	if codexContinuity != nil {
		codexRoutes = codexContinuity.Coordinator
		codexPlanRuntime = codexContinuity.Runtime
		codexLeaseInvalidator = codexContinuity.Coordinator
		codexLeaseRedistributor = codexContinuity.Coordinator
	}
	if resilienceState != nil {
		daybreakState, err = proxy.NewCodexDaybreakState()
		if err != nil {
			return fmt.Errorf("Codex Daybreak state: %w", err)
		}
		cyberRouting = resilienceState.Routing
		sessionPolicy = cyberRouting.Resolver()
		dispatchPermits = resilienceState.DispatchPermits
	}
	var cyberEligibility *proxy.CyberEligibilityStore
	if codexContinuity != nil || cyberRouting != nil {
		cyberEligibility = proxy.NewCyberEligibilityStore(cyberRouting)
		cyberDiscoveryDone := make(chan struct{})
		go func() {
			defer close(cyberDiscoveryDone)
			defer func() {
				if recover() != nil {
					fmt.Fprintln(os.Stderr, "cq: Cyber pool discovery stopped after panic")
				}
			}()
			runCyberPoolDiscovery(proxyCtx, newCodexRegistryControlAdapter(credentialControl), codexHTTPClient, cfg.CodexUpstream, codexClientBuild, cyberRouting, cyberEligibility, sessionPolicy)
		}()
		defer func() { proxyCancel(); <-cyberDiscoveryDone }()
	}
	codexTurnReceipts, err := proxy.NewCodexTurnReceiptStore(rand.Reader, time.Now)
	if err != nil {
		return fmt.Errorf("Codex turn receipts: %w", err)
	}
	recoverScheduledQuota := func(ctx context.Context, accounts []codexprov.AccountKey) bool {
		account, err := resetService.RedeemScheduledReset(ctx, accounts)
		return err == nil && account != "" && codexCapacity.Capacity(account, proxy.CapacityBucketBase).State == proxy.CapacityPositive
	}
	codexNativeHTTP, err := newProxyCodexNativeHTTP(proxyCodexNativeHTTPDependencies{
		Status:            codexRouting.HTTP,
		PeerStatus:        codexRouting.WebSocket,
		Inventory:         codexContinuityInventory,
		Capacity:          codexCapacity,
		Routes:            codexRoutes,
		Runtime:           codexPlanRuntime,
		DefaultAccountKey: cfg.CodexRoutingDefaultAccountKey,
		PinnedAccountKey:  cfg.CodexRoutingPinnedAccountKey,
		Executor:          codexAttemptExecutor,
		Refresher:         credentialControl,
		SessionPolicy:     sessionPolicy,
		CyberEligibility:  cyberEligibility,
		DaybreakState:     daybreakState,
		DispatchPermits:   dispatchPermits,
		TurnReceipts:      codexTurnReceipts,
		Headroom:          proxy.NewCodexRequestHeadroomAdapter(headroom),
		HeadroomMode:      resolvedMode,
		Upstream:          cfg.CodexUpstream,
		Now:               time.Now,

		RecoverScheduledQuota: recoverScheduledQuota,
		ResetScheduler:        resetScheduler,
	})
	if err != nil {
		return fmt.Errorf("Codex native HTTP routing: %w", err)
	}
	codexWebSocketBroker, err := newProxyCodexWebSocket(proxyCodexWebSocketDependencies{
		Status:            codexRouting.WebSocket,
		PeerStatus:        codexRouting.HTTP,
		Inventory:         codexContinuityInventory,
		Capacity:          codexCapacity,
		Routes:            codexRoutes,
		Runtime:           codexPlanRuntime,
		DefaultAccountKey: cfg.CodexRoutingDefaultAccountKey,
		PinnedAccountKey:  cfg.CodexRoutingPinnedAccountKey,
		Executor:          codexWebSocketExecutor,
		Refresher:         credentialControl,
		SessionPolicy:     sessionPolicy,
		CyberEligibility:  cyberEligibility,
		DaybreakState:     daybreakState,
		DispatchPermits:   dispatchPermits,
		TurnReceipts:      codexTurnReceipts,
		Upstream:          cfg.CodexUpstream,
		Now:               time.Now,

		RecoverScheduledQuota: recoverScheduledQuota,
		ResetScheduler:        resetScheduler,
	})
	if err != nil {
		return fmt.Errorf("Codex WebSocket routing: %w", err)
	}
	codexCanaryStop, err := newProxyCodexCanaryStop(activeCanary, codexContinuity, codexNativeHTTP)
	if err != nil {
		return err
	}

	var diagnostics *proxy.DiagnosticsWriter
	if cfg.DiagnosticsLog != "" {
		diagnostics, err = proxy.OpenDiagnosticsWriter(cfg.DiagnosticsLog)
		if err != nil {
			fmt.Fprintf(os.Stderr, "cq: diagnostics: %v (continuing without diagnostics)\n", err)
		} else {
			fmt.Fprintf(os.Stderr, "cq: diagnostics enabled\n")
			defer func() {
				if err := diagnostics.Close(); err != nil {
					returnErr = errors.Join(returnErr, fmt.Errorf("diagnostics shutdown: %w", err))
				}
			}()
		}
	}
	if diagnostics != nil {
		diagnostics.SetCodexCanary(activeCanary)
	}

	var payloadDiag *proxy.PayloadWriter
	if cfg.PayloadDiagnosticsLog != "" {
		payloadDiag, err = proxy.OpenPayloadWriter(cfg.PayloadDiagnosticsLog)
		if err != nil {
			fmt.Fprintf(os.Stderr, "cq: payload diagnostics: %v (continuing without payload diagnostics)\n", err)
		} else {
			fmt.Fprintf(os.Stderr, "cq: payload diagnostics enabled — WARNING: log contains raw request/response bodies and WebSocket frames\n")
			defer func() {
				if err := payloadDiag.Close(); err != nil {
					returnErr = errors.Join(returnErr, fmt.Errorf("payload diagnostics shutdown: %w", err))
				}
			}()
		}
	}

	routingQuotaCache, routingQuotaCacheErr := cache.New(fsys, roots.Cache, 5*time.Minute)
	if routingQuotaCacheErr != nil {
		fmt.Fprintln(os.Stderr, "cq: routing quota cache unavailable; using account fallback")
	}
	harnessObserver, stopHarness := startHarnessController(proxyCtx, fsys, roots)
	defer stopHarness()
	grokClient := grokHTTPClient(0)
	var zaiTransport http.RoundTripper
	if cacheProfiler != nil {
		transport.Inner = cacheProfiler.WrapTransport(transport.Inner)
		grokClient = cacheProfiler.WrapClient(grokClient)
		zaiTransport = cacheProfiler.WrapTransport(nil)
	}
	grokAuthority := grokReadAuthority(fsys, roots.Config, grokClient, os.Getenv, homeDir)
	grokPrimer, err := buildGrokPrimer(cfg, roots, fsys, grokAuthority)
	if err != nil {
		fmt.Fprintln(os.Stderr, "cq: Grok window primer unavailable; automatic priming disabled")
	}
	if grokPrimer != nil {
		grokPrimer.OnError = func(error) { fmt.Fprintln(os.Stderr, "cq: Grok window priming failed; inspect cq grok prime status") }
		grokPrimerDone := make(chan struct{})
		go func() {
			defer close(grokPrimerDone)
			defer func() {
				if recover() != nil {
					fmt.Fprintln(os.Stderr, "cq: Grok window primer panic")
				}
			}()
			_ = grokPrimer.Run(proxyCtx)
		}()
		defer func() { proxyCancel(); <-grokPrimerDone }()
	}
	workload := reserveHistory.NewWorkloadRecorder(time.Now())
	workloadDone := make(chan struct{})
	go func() {
		defer close(workloadDone)
		defer func() {
			if recover() != nil {
				fmt.Fprintln(os.Stderr, "cq: workload observation stopped after panic")
			}
		}()
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		var failed bool
		for {
			err := workload.Flush(time.Now())
			if err != nil && !failed {
				fmt.Fprintf(os.Stderr, "cq: workload observation: %v\n", err)
			}
			failed = err != nil
			select {
			case <-proxyCtx.Done():
				if err := workload.Flush(time.Now()); err != nil && !failed {
					fmt.Fprintf(os.Stderr, "cq: final workload observation: %v\n", err)
				}
				return
			case <-ticker.C:
			}
		}
	}()
	defer func() { proxyCancel(); <-workloadDone }()
	srv := &proxy.Server{
		Workload:        workload,
		HarnessObserver: harnessObserver,
		GrokAuthority:   grokAuthority,
		GrokQuota: func() []quota.Result {
			if routingQuotaCache == nil {
				return nil
			}
			results, fresh, err := routingQuotaCache.GetLast("grok")
			if err != nil || !fresh {
				return nil
			}
			return results
		},
		SharedBudgetRoutes: sharedBudgetProxyRoutesWithQuota(fsys, os.Getenv, roots.Config, routingQuotaCache),
		OpenAIAPIFallback:  loadOpenAIAPIFallback(fsys, roots, version),
		GrokPrimer:         grokPrimer,
		Config:             cfg,
		Selector:           selector,
		Discover:           discover,
		Transport:          transport,
		ZAIAccounts: func() ([]zaiprov.Account, error) {
			return zaiprov.ReadAccounts(fsys, os.Getenv, roots.Config)
		},
		ZAIQuota: func() []quota.Result {
			return latestZAI.Load().quota(routingQuotaCache, time.Now())
		},
		ZAIPeakHold:       peakHold,
		ZAIPrimer:         zaiPrimer,
		ZAIGateway:        zcodeGateway,
		ZAIProjectTokens:  zcodeTokens,
		ZAITransport:      zaiTransport,
		ZAIResetScheduler: zaiResetScheduler,
		CodexHealth: func() proxy.CodexHealth {
			return codexHealthTracker.Health(context.Background())
		},
		CodexRequests:                    codexRequestRouter,
		CodexModelsTransport:             codexEgress.HTTP,
		CodexWebSocketExecutor:           codexWebSocketExecutor,
		CodexWebSocketBroker:             codexWebSocketBroker,
		Headroom:                         headroom,
		Diag:                             diagnostics,
		CacheProfiler:                    cacheProfiler,
		PayloadDiag:                      payloadDiag,
		ServingAttestor:                  servingAttestor,
		CodexRouting:                     codexRouting,
		CodexNativeHTTP:                  codexNativeHTTP,
		CodexObserver:                    codexObserver,
		CodexWebSocketObserver:           codexWebSocketObserver,
		CodexWebSocketObserverConfigured: true,
		CodexPrimer:                      codexPrimer,
		CodexCanary:                      activeCanary,
		CodexCanaryStop:                  codexCanaryStop,
		HeadroomMode:                     resolvedMode,
		Catalog:                          catalog,
		Refresher:                        proxyRefresher,
		RuntimeCallerCredentials:         runtimeCallerCredentials,
		Reserve:                          codexReserve,
		SessionPolicy:                    sessionPolicy,
		CodexTurnReceipts:                codexTurnReceipts,
		CodexLeaseInvalidator:            codexLeaseInvalidator,
		CodexLeaseRedistributor:          codexLeaseRedistributor,
		RefreshPlatformCreditDisplay:     newPlatformCreditProfiles(fsys, roots.State).refreshDisplayObservations,
		CodexResetCapacityRefresh: func(ctx context.Context, account codexprov.AccountKey) error {
			if !codexCapacityRefresher.ForceRefresh(ctx, []codexprov.AccountKey{account}) || codexCapacity.Capacity(account, proxy.CapacityBucketBase).State != proxy.CapacityPositive {
				return errors.New("fresh included quota unavailable")
			}
			return nil
		},
	}
	resetService.AfterReset = func(ctx context.Context, account codexprov.AccountKey, eventID string) error {
		if err := srv.CodexResetCapacityRefresh(ctx, account); err != nil {
			return err
		}
		if srv.CodexLeaseRedistributor == nil {
			return errors.New("Codex reset redistribution unavailable")
		}
		_, err := srv.CodexLeaseRedistributor.RedistributeTaskAffinitiesForReset(ctx, account, eventID)
		return err
	}
	srv.CodexResetScheduler = resetScheduler
	resetService.ScheduleClaim = srv.CodexResetScheduler.Claim
	defer srv.CodexResetScheduler.Stop()

	if resilienceState != nil {
		srv.RoutingPolicy = resilienceState.Routing
	}
	if err := legacyFinaliseVerifier.bind(codexRouting, headroom, resolvedMode); err != nil {
		return fmt.Errorf("legacy credential endpoint finalise verifier: %w", err)
	}

	if reconcileDesktopUpgradeFn != nil && (workerRole != nil || standaloneListener != nil) && cfg.Port == configuredPort && activeCanary == nil {
		defer startDesktopReconciliation(proxyCtx, reconcileDesktopUpgradeFn)()
	}

	credentialSource := proxy.NormalCallerCredentialSource(func(ctx context.Context) ([]proxy.NormalCallerCredentialV1, error) {
		current, listErr := codexContinuityInventory.List(ctx)
		if listErr != nil {
			return nil, listErr
		}
		return buildCallerCredentials(ctx, cfg, accounts, current, codexContinuityInventory, credentialControl)
	})
	if workerRole != nil {
		handler, handlerErr := srv.RuntimeHandler()
		if handlerErr != nil {
			return handlerErr
		}
		err = proxy.RunRuntimeWorkerRoleWithHandlerAndCallerCredentialSource(proxyCtx, *workerRole, workerFiles, handler, credentialSource)
		workerFiles = proxy.RuntimeRoleFiles{}
	} else if standaloneListener != nil {
		admissions, openErr := proxy.OpenNormalCallerAdmissionStore(fsys, proxy.NormalCallerAdmissionPath(roots.State))
		if openErr != nil {
			return openErr
		}
		defer func() { returnErr = errors.Join(returnErr, admissions.Close()) }()
		var mode proxy.RuntimeModeEvidenceStore
		if resilienceState != nil {
			mode = resilienceState.RuntimeMode
		}
		if cfg.Port == configuredPort && activeCanary == nil && intent == nil {
			srv.WatchUpgrade = watchWindowsMSIDrain
		}
		err = srv.ServeAdoptedListenerWithCallerAuthority(proxyCtx, standaloneListener, admissions, credentialSource, mode)
	} else {
		err = srv.ListenAndServe(proxyCtx)
	}
	proxyCancel()
	if codexPrimerDone != nil {
		<-codexPrimerDone
	}
	if headroom != nil {
		headroom.Stop()
	}
	return err
}

func serveRuntimeSupervisor(ctx context.Context, listener net.Listener, handler http.Handler) error {
	if ctx == nil || listener == nil || handler == nil {
		return proxy.ErrRuntimeSupervisorUnavailable
	}
	server := &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second}
	if tcp, ok := listener.(*net.TCPListener); ok {
		paused := proxy.NewRuntimeUpgradeListener(tcp)
		connections := proxy.NewRuntimeUpgradeConnections()
		paused.SetConnectionTracker(connections)
		server.ConnState = connections.ConnState
		listener = paused
		if supervisor, ok := handler.(*proxy.RuntimeSupervisor); ok {
			if err := supervisor.SetUpgradeIngress(paused, connections, server.SetKeepAlivesEnabled); err != nil {
				return err
			}
		}
	}

	serveResult := make(chan error, 1)
	go func() {
		serveResult <- server.Serve(listener)
	}()
	select {
	case err := <-serveResult:
		return err
	case <-ctx.Done():
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	shutdownErr := server.Shutdown(shutdown)
	cancel()
	if shutdownErr != nil {
		shutdownErr = errors.Join(shutdownErr, server.Close())
	}
	serveErr := <-serveResult
	if errors.Is(serveErr, http.ErrServerClosed) {
		serveErr = nil
	}
	return errors.Join(shutdownErr, serveErr)
}

func newProxyCodexRoutingCapacityRefresher(
	codexUpstream string,
	router *proxy.CodexRequestRouter,
	capacity *proxy.CodexCapacityLedger,
) (*proxy.CodexRoutingCapacityRefresher, error) {
	if router == nil || capacity == nil {
		return nil, errors.New("Codex routing capacity refresh unavailable")
	}
	usageURL, err := proxy.CodexPrimerUsageURL(codexUpstream)
	if err != nil {
		return nil, fmt.Errorf("Codex routing capacity refresh: %w", err)
	}
	return &proxy.CodexRoutingCapacityRefresher{
		Usage: &proxy.CodexPrimerUsageReader{
			Router:   router,
			UsageURL: usageURL,
			Timeout:  5 * time.Second,
		},
		Capacity: capacity,
	}, nil
}

func buildCodexPrimer(cfg *proxy.Config, owner bool, router *proxy.CodexRequestRouter, inventory codexprov.CredentialInventory, catalog *modelregistry.Catalog, fsys fsutil.DurableFileSystem) (*proxy.CodexPrimer, error) {
	if cfg == nil || !cfg.CodexWindowPriming.Enabled || !owner {
		return nil, nil
	}
	if router == nil || inventory == nil || catalog == nil {
		return nil, fmt.Errorf("Codex window priming dependencies unavailable")
	}
	entries := catalog.Snapshot().Entries
	if err := proxy.ValidateCodexPrimerRegistry(entries); err != nil {
		return nil, fmt.Errorf("Codex window priming registry: %w", err)
	}
	if err := proxy.ValidateCodexPrimerOverrides(cfg.CodexWindowPriming.ModelOverrides, entries); err != nil {
		return nil, err
	}
	usageURL, err := proxy.CodexPrimerUsageURL(cfg.CodexUpstream)
	if err != nil {
		return nil, err
	}
	store, err := proxy.OpenDefaultCodexPrimerStore(fsys)
	if err != nil {
		return nil, fmt.Errorf("Codex window primer journal: %w", err)
	}
	primerRouter := *router
	primerRouter.Scope = &proxy.CodexRequestScope{Inventory: inventory}
	return &proxy.CodexPrimer{
		Accounts: primerRouter.AccountKeys,
		Usage:    &proxy.CodexPrimerUsageReader{Router: &primerRouter, UsageURL: usageURL},
		Requester: &proxy.CodexPrimerRequester{
			Router: &primerRouter, ResponsesURL: strings.TrimRight(cfg.CodexUpstream, "/") + "/responses",
		},
		Store:          store,
		Models:         func() []modelregistry.Entry { return catalog.Snapshot().Entries },
		ModelOverrides: cfg.CodexWindowPriming.ModelOverrides,
	}, nil
}

func clearPersistedClaudePin(pin string) {
	cfg, err := proxy.LoadConfig()
	if err != nil {
		fmt.Fprintf(os.Stderr, "cq: clear expired claude pin %q: %v\n", pin, err)
		return
	}
	if cfg.PinnedClaudeAccount != pin {
		return
	}
	cfg.PinnedClaudeAccount = ""
	if err := proxy.SaveConfig(cfg); err != nil {
		fmt.Fprintf(os.Stderr, "cq: clear expired claude pin %q: %v\n", pin, err)
		return
	}
	fmt.Fprintf(os.Stderr, "cq: cleared expired claude pin: %s\n", pin)
}

// Older configuration files can contain off or observe. Installed traffic
// always uses the account-bound router on both transports.
func useAuthoritativeCodexRouting(cfg *proxy.Config) {
	cfg.CodexTurnRouting = proxy.CodexRoutingEnforce
	cfg.CodexWSTurnRouting = proxy.CodexRoutingEnforce
}

func startProxyConfigReload(ctx context.Context, selector *proxy.PinnedClaudeSelector, hold *proxy.ZAIPeakHold) {
	go func() {
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				reloadProxyConfig(selector, hold, proxy.LoadExistingConfig)
			}
		}
	}()
}

func reloadProxyConfig(selector *proxy.PinnedClaudeSelector, hold *proxy.ZAIPeakHold, loadConfig func() (*proxy.Config, error)) {
	defer func() {
		if r := recover(); r != nil {
			fmt.Fprintf(os.Stderr, "cq: proxy config reload panic: %v\n", r)
		}
	}()

	cfg, err := loadConfig()
	if err != nil {
		fmt.Fprintf(os.Stderr, "cq: proxy config reload: %v\n", err)
		return
	}
	selector.SetPin(cfg.PinnedClaudeAccount)
	hold.Update(cfg)
}

func runProxyStatus(opts proxyCommandOptions) error {
	port, err := loadProxyStatusPort(opts)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}

	addr := fmt.Sprintf("http://127.0.0.1:%d/health", port)
	resp, err := proxyStatusGet(addr)
	if err != nil {
		return fmt.Errorf("proxy not running: %w", err)
	}
	defer resp.Body.Close()

	var health map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&health); err != nil {
		return fmt.Errorf("parse health response: %w", err)
	}

	data, _ := json.MarshalIndent(health, "", "  ")
	fmt.Println(string(data))
	return nil
}

var proxyStatusGet = func(addr string) (*http.Response, error) {
	return (&http.Client{Timeout: 5 * time.Second}).Get(addr)
}

var proxyStatusPaths = proxy.ResolveDefaultPaths

func loadProxyStatusPort(opts proxyCommandOptions) (int, error) {
	if opts.Port != 0 {
		return opts.Port, nil
	}
	paths, err := proxyStatusPaths()
	if err != nil {
		return 0, err
	}
	data, err := os.ReadFile(paths.ConfigFile)
	if os.IsNotExist(err) {
		return proxy.DefaultPort, nil
	}
	if err != nil {
		return 0, fmt.Errorf("read proxy config: %w", err)
	}
	var cfg proxy.Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		return 0, fmt.Errorf("parse proxy config: %w", err)
	}
	setProxyStatusConfigDefaults(&cfg)
	if err := validateProxyStatusConfig(&cfg); err != nil {
		return 0, err
	}
	return cfg.Port, nil
}

func setProxyStatusConfigDefaults(cfg *proxy.Config) {
	if cfg.Port == 0 {
		cfg.Port = proxy.DefaultPort
	}
	if cfg.ClaudeUpstream == "" {
		cfg.ClaudeUpstream = proxy.DefaultUpstream
	}
	if cfg.CodexUpstream == "" {
		cfg.CodexUpstream = proxy.DefaultCodexUpstream
	}
	if cfg.CodexTurnRouting == "" {
		cfg.CodexTurnRouting = proxy.CodexRoutingEnforce
	}
	if cfg.CodexWSTurnRouting == "" {
		cfg.CodexWSTurnRouting = proxy.CodexRoutingEnforce
	}
	if cfg.CodexLeaseRetentionDays == 0 {
		cfg.CodexLeaseRetentionDays = 7
	}
}

func validateProxyStatusConfig(cfg *proxy.Config) error {
	if err := proxy.ValidateCodexEgressSettings(cfg.CodexEgressProxy, cfg.CodexWireGuardProfile); err != nil {
		return err
	}
	if cfg.LocalToken == "" {
		return errors.New("local_token is required")
	}
	if _, err := url.Parse(cfg.ClaudeUpstream); err != nil {
		return fmt.Errorf("invalid claude_upstream URL: %w", err)
	}
	if _, err := url.Parse(cfg.CodexUpstream); err != nil {
		return fmt.Errorf("invalid codex_upstream URL: %w", err)
	}
	if cfg.HeadroomMode != "" && cfg.HeadroomMode != "token" && cfg.HeadroomMode != "cache" {
		return fmt.Errorf("invalid headroom_mode %q: must be \"token\" or \"cache\"", cfg.HeadroomMode)
	}
	if err := validateProxyStatusRoutingMode("codex_turn_routing", cfg.CodexTurnRouting); err != nil {
		return err
	}
	if err := validateProxyStatusRoutingMode("codex_ws_turn_routing", cfg.CodexWSTurnRouting); err != nil {
		return err
	}
	if cfg.CodexLeaseRetentionDays < 1 || cfg.CodexLeaseRetentionDays > 365 {
		return fmt.Errorf("invalid codex_lease_retention_days %d: must be between 1 and 365", cfg.CodexLeaseRetentionDays)
	}
	if cfg.CodexContinuityStateDir != "" {
		if !fsutil.IsCleanAbsoluteNonRootPath(cfg.CodexContinuityStateDir) {
			return fmt.Errorf("invalid codex_continuity_state_dir %q: must be a clean absolute non-root path", cfg.CodexContinuityStateDir)
		}
	}
	seenRoutingAccounts := make(map[string]bool, len(cfg.CodexRoutingAccountKeys))
	for _, accountKey := range cfg.CodexRoutingAccountKeys {
		key := string(accountKey)
		if key == "" || seenRoutingAccounts[key] {
			return errors.New("invalid codex_routing_account_keys: keys must be non-empty and unique")
		}
		seenRoutingAccounts[key] = true
	}
	if len(seenRoutingAccounts) != 0 && cfg.CodexRoutingDefaultAccountKey != "" && !seenRoutingAccounts[string(cfg.CodexRoutingDefaultAccountKey)] {
		return errors.New("invalid codex_routing_default_account_key: account is not allowed for routing")
	}
	for scope, modelID := range cfg.CodexWindowPriming.ModelOverrides {
		if strings.TrimSpace(scope) == "" || strings.TrimSpace(modelID) == "" {
			return fmt.Errorf("invalid Codex window priming model override %q", scope)
		}
	}
	return nil
}

func validateProxyStatusRoutingMode(field string, mode proxy.CodexRoutingMode) error {
	switch mode {
	case proxy.CodexRoutingOff, proxy.CodexRoutingObserve, proxy.CodexRoutingEnforce:
		return nil
	default:
		return fmt.Errorf("invalid %s %q: must be \"off\", \"observe\", or \"enforce\"", field, mode)
	}
}

func loadRuntimeEgressConfig(listener net.Listener) (*proxy.Config, error) {
	cfg, err := proxy.LoadCodexEgressConfig()
	if err != nil {
		bootstrap, bootstrapErr := proxy.LoadProxyRescueBootstrapConfig()
		if bootstrapErr != nil {
			return nil, errors.New("runtime egress configuration unavailable")
		}
		cfg = &proxy.Config{}
		if bootstrap != nil {
			cfg.CodexEgressProxy = bootstrap.CodexEgressProxy
			cfg.CodexWireGuardProfile = bootstrap.CodexWireGuardProfile
			cfg.CodexEgressInterface = bootstrap.CodexEgressInterface
		}
	}
	_, portText, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		return nil, errors.New("runtime listener port unavailable")
	}
	cfg.Port, err = strconv.Atoi(portText)
	if err != nil {
		return nil, errors.New("runtime listener port unavailable")
	}
	return cfg, nil
}

func setRuntimeWorkerPort(launcher proxy.RuntimeWorkerLauncher, port int) {
	if process, ok := launcher.(*proxy.RuntimeProcessWorkerLauncher); ok {
		command := process.Command
		if command == nil {
			command = exec.CommandContext
		}
		process.Command = func(ctx context.Context, executable string, args ...string) *exec.Cmd {
			return command(ctx, executable, append(args, "--port", strconv.Itoa(port))...)
		}
	}
}

func runtimeRescueConfiguration(ctx context.Context, admissions proxy.NormalCallerAdmissionConsumer, egress *proxy.CodexEgress) (func(*proxy.RuntimeSupervisor) error, func() error, error) {
	bootstrap, err := proxy.LoadProxyRescueBootstrapConfig()
	if errors.Is(err, os.ErrNotExist) {
		return nil, func() error { return nil }, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("load rescue bootstrap: %w", err)
	}
	state, err := proxy.OpenProxyRescueState(ctx, proxy.ProxyResilienceStateOptions{FS: fsutil.OSFileSystem{}, Root: bootstrap.StateRoot, Random: rand.Reader, Now: time.Now})
	if err != nil {
		return nil, nil, fmt.Errorf("open rescue state: %w", err)
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		state.Close()
		return nil, nil, errors.New("create caller authority key failed")
	}
	authority, err := proxy.NewNormalCallerAuthority(key, 1, []proxy.NormalCallerCredentialV1{{Domain: proxy.NormalCallerLocal, Bearer: bootstrap.LocalToken, SubjectID: "local-control"}}, admissions, time.Now, rand.Reader)
	clear(key)
	if err != nil {
		state.Close()
		return nil, nil, err
	}
	origin, err := url.Parse(proxy.DefaultCodexUpstream)
	if err != nil {
		state.Close()
		return nil, nil, err
	}
	configure := func(supervisor *proxy.RuntimeSupervisor) error {
		if err := supervisor.SetCallerAuthority(authority); err != nil {
			return err
		}
		return supervisor.ConfigureRescue(ctx, &proxy.RescueRelay{Origin: origin, Transport: egress.HTTP, LocalToken: bootstrap.LocalToken}, state.RuntimeMode)
	}
	return configure, state.Close, nil
}
