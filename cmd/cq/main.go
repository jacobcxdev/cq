package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/alecthomas/kong"
	"github.com/jacobcxdev/cq/internal/antigravity"
	"github.com/jacobcxdev/cq/internal/app"
	"github.com/jacobcxdev/cq/internal/cache"
	"github.com/jacobcxdev/cq/internal/compat"
	"github.com/jacobcxdev/cq/internal/fsutil"
	"github.com/jacobcxdev/cq/internal/history"
	"github.com/jacobcxdev/cq/internal/httputil"
	"github.com/jacobcxdev/cq/internal/output"
	"github.com/jacobcxdev/cq/internal/provider"
	claudeprov "github.com/jacobcxdev/cq/internal/provider/claude"
	codexprov "github.com/jacobcxdev/cq/internal/provider/codex"
	geminiprov "github.com/jacobcxdev/cq/internal/provider/gemini"
	grokprov "github.com/jacobcxdev/cq/internal/provider/grok"
	zaiprov "github.com/jacobcxdev/cq/internal/provider/zai"
	"github.com/jacobcxdev/cq/internal/provider/zai/zcode"
	"github.com/jacobcxdev/cq/internal/proxy"
	"github.com/jacobcxdev/cq/internal/quota"
	"github.com/jacobcxdev/cq/internal/userdirs"
)

// CLI defines the kong command structure.
type CLI struct {
	JSON    bool             `help:"Output JSON" short:"j"`
	Refresh bool             `help:"Bypass cache" short:"r"`
	Version kong.VersionFlag `help:"Print version" short:"v"`

	Need      NeedCmd     `cmd:"" help:"Forecast a temporary change in Codex workload"`
	Check     CheckCmd    `cmd:"" default:"withargs" help:"Check provider quota usage"`
	Claude    ClaudeCmd   `cmd:"" help:"Manage Claude accounts"`
	Codex     CodexCmd    `cmd:"" help:"Manage Codex accounts"`
	Gemini    GeminiCmd   `cmd:"" help:"Manage Gemini account configuration"`
	Grok      GrokCmd     `cmd:"" help:"Manage Grok subscription accounts"`
	OpenCode  OpenCodeCmd `cmd:"" name:"opencode" help:"Manage OpenCode Go accounts"`
	ZAI       ZAICmd      `cmd:"" help:"Manage Z.ai Coding Plan accounts"`
	RefreshFn RefreshCmd  `cmd:"" name:"refresh" help:"Refresh stored OAuth tokens"`
	Agent     AgentCmd    `cmd:"" help:"Manage background quota refresh agent"`
	Proxy     ProxyCmd    `cmd:"" help:"Run and configure local API proxy"`
	Models    ModelsCmd   `cmd:"" help:"Manage local model registry"`
}

// CheckCmd is the default command that checks provider quota usage.
type CheckCmd struct {
	Providers []string `arg:"" optional:"" help:"Providers to check"`
}

var checkProviderIDs = []provider.ID{provider.Claude, provider.Codex, provider.Gemini, provider.Grok, provider.ZAI}

func (c CheckCmd) Validate() error {
	for _, id := range c.Providers {
		if slices.Contains(checkProviderIDs, provider.ID(id)) || slices.ContainsFunc(sharedBudgetAdapters, func(adapter sharedBudgetAdapter) bool {
			return string(adapter.ID) == id
		}) {
			continue
		}
		return fmt.Errorf("unknown provider %q", id)
	}
	return nil
}

// ClaudeCmd groups Claude-specific subcommands.
type ClaudeCmd struct {
	Login    LoginCmd    `cmd:"" help:"Add Claude account"`
	Accounts AccountsCmd `cmd:"" help:"List Claude accounts"`
	Switch   SwitchCmd   `cmd:"" help:"Switch active Claude account"`
	Remove   RemoveCmd   `cmd:"" help:"Remove Claude account"`
}

// CodexCmd groups Codex-specific subcommands.
type CodexCmd struct {
	Desktop    CodexDesktopCmd    `cmd:"" help:"Manage the ChatGPT desktop runtime"`
	Dots       CodexDotsCmd       `cmd:"" help:"Manage multi-account Dots"`
	Network    CodexNetworkCmd    `cmd:"" help:"Manage native ChatGPT network routing"`
	Harness    CodexHarnessCmd    `cmd:"" help:"Manage scoped capability profiles with automatically detected support"`
	Login      LoginCmd           `cmd:"" help:"Add Codex account"`
	Accounts   AccountsCmd        `cmd:"" help:"List Codex accounts"`
	Switch     SwitchCmd          `cmd:"" help:"Switch active Codex account"`
	Remove     RemoveCmd          `cmd:"" help:"Remove Codex account"`
	Resets     CodexResetsCmd     `cmd:"" help:"Inspect and use banked reset credits"`
	Credits    CodexCreditsCmd    `cmd:"" help:"Control per-account extra credit spending"`
	APICredits CodexAPICreditsCmd `cmd:"" name:"api-credits" help:"Manage OpenAI Platform API credits"`
}

type CodexResetsCmd struct {
	List      CodexResetsListCmd      `cmd:"" help:"List reset credits"`
	Recommend CodexResetsRecommendCmd `cmd:"" help:"Recommend a portfolio schedule"`
	Schedule  CodexResetScheduleCmd   `cmd:"" help:"Manage automated reset schedule"`
	Use       CodexResetsUseCmd       `cmd:"" help:"Use one reset credit"`
	Shared    sharedResetCmd          `cmd:"" help:"Coordinate a private shared reset schedule"`
}

type CodexResetsListCmd struct {
	Reference string `arg:"" optional:"" name:"account-reference" help:"Unique Codex email, CQ alias, or opaque AccountKey"`
}

type CodexResetsRecommendCmd struct {
	Schedule bool    `help:"Accept recommendation as an automated schedule after confirmation"`
	Mode     *string `enum:"fixed,adaptive" help:"Schedule timing mode (new schedules default to fixed)"`
	Replace  bool    `help:"Replace existing pending schedule entries"`
	Yes      bool    `help:"Save schedule without interactive confirmation"`
}

type CodexResetScheduleCmd struct {
	Status struct{} `cmd:"" default:"1" help:"Show schedule and executor status"`
	Add    struct {
		Reference string  `arg:"" name:"account-reference"`
		At        string  `required:"" help:"Reset timestamp in RFC3339 format"`
		Credit    *string `help:"Exact credit ID; defaults to next unscheduled expiry"`
		Yes       bool    `help:"Confirm changes to enabled schedule"`
	} `cmd:"" help:"Add a manually timed reset"`
	Set struct {
		Entry      string `arg:""`
		At         string `help:"Pin reset timestamp in RFC3339 format"`
		FollowMode bool   `help:"Remove manual time pin"`
		Yes        bool   `help:"Confirm changes to enabled schedule"`
	} `cmd:"" help:"Edit a scheduled reset"`
	Mode struct {
		Value string `arg:"" enum:"fixed,adaptive"`
		Yes   bool   `help:"Confirm changes to enabled schedule"`
	} `cmd:"" help:"Choose fixed or adaptive timing"`
	Remove struct {
		Entry string `arg:""`
	} `cmd:"" help:"Cancel one pending reset"`
	Enable struct {
		Yes bool `help:"Enable without interactive confirmation"`
	} `cmd:"" help:"Enable scheduled execution"`
	Disable struct{} `cmd:"" help:"Pause all scheduled execution"`
	Cancel  struct{} `cmd:"" help:"Cancel all pending resets and disable schedule"`
}

type CodexResetsUseCmd struct {
	Reference string  `arg:"" name:"account-reference" help:"Unique Codex email, CQ alias, or opaque AccountKey"`
	Credit    *string `help:"Credit ID; defaults to pending or next expiry" placeholder:"CREDIT_ID"`
	Yes       bool    `help:"Consume without interactive confirmation"`
}

// GeminiCmd groups Gemini-specific subcommands.
type GeminiCmd struct {
	Accounts AccountsCmd `cmd:"" help:"Show Gemini account"`
	Remove   struct{}    `cmd:"" help:"Disconnect the Antigravity account from CQ"`
	Connect  struct{}    `cmd:"" help:"Reconnect the Antigravity account to CQ"`
}

// RefreshCmd refreshes stored provider tokens.
type RefreshCmd struct{}

// AgentCmd groups background refresh agent commands.
type AgentCmd struct {
	Install   AgentInstallCmd   `cmd:"" help:"Install background refresh agent"`
	Uninstall AgentUninstallCmd `cmd:"" help:"Uninstall background refresh agent"`
}

type AgentInstallCmd struct{}
type AgentUninstallCmd struct{}

// ProxyCmd groups local proxy commands.
type ProxyCmd struct {
	Reserve      ProxyReserveCmd      `cmd:"" help:"Manage the system account quota reserve"`
	Start        ProxyStartCmd        `cmd:"" help:"Start the local multi-provider API proxy"`
	Install      ProxyInstallCmd      `cmd:"" help:"Install proxy launch agent"`
	Uninstall    ProxyUninstallCmd    `cmd:"" help:"Uninstall proxy launch agent"`
	Restart      ProxyRestartCmd      `cmd:"" help:"Restart proxy launch agent"`
	Status       ProxyStatusCmd       `cmd:"" help:"Show proxy health"`
	ValidateHTTP ProxyValidateHTTPCmd `cmd:"" name:"validate-http" help:"Request one-shot installed HTTP validation"`
	Pin          ProxyPinCmd          `cmd:"" help:"Pin Claude or Codex proxy routing"`
	Default      ProxyDefaultCmd      `cmd:"" help:"Configure provider routing defaults"`
	Prime        ProxyPrimeCmd        `cmd:"" help:"Manage Codex quota-window priming"`
	Endpoint     ProxyEndpointCmd     `cmd:"" help:"Inspect or transition the credential endpoint"`
}

type ProxyStartCmd struct {
	Port int `help:"Override listen port" placeholder:"PORT"`
}

type ProxyInstallCmd struct{}
type ProxyUninstallCmd struct{}
type ProxyRestartCmd struct{}
type ProxyValidateHTTPCmd struct {
	Port int `help:"Candidate service port (required; 19280 forbidden)" placeholder:"PORT"`
}

type ProxyStatusCmd struct {
	Port int `help:"Override health-check port" placeholder:"PORT"`
}

type ProxyPinCmd struct {
	Claude ProxyPinClaudeCmd `cmd:"" help:"Pin Claude proxy routing"`
	Codex  ProxyPinCodexCmd  `cmd:"" help:"Pin Codex proxy routing"`
}

type ProxyPinClaudeCmd struct {
	Clear bool   `help:"Clear active Claude account pin"`
	Value string `arg:"" optional:"" name:"email-or-account-uuid" help:"Claude account email or UUID to pin"`
}

type ProxyPinCodexCmd struct {
	Clear     bool   `help:"Clear active Codex account pin"`
	Reference string `arg:"" optional:"" name:"account-reference" help:"Unique Codex email, CQ alias, or opaque AccountKey"`
}

type ProxyDefaultCmd struct {
	Codex ProxyCodexDefaultCmd `cmd:"" help:"Configure Codex routing default"`
}

type ProxyCodexDefaultCmd struct {
	Clear     bool   `help:"Clear the Codex routing default"`
	Reference string `arg:"" optional:"" name:"account-reference" help:"Unique Codex email, CQ alias, or opaque AccountKey"`
}

type ProxyPrimeCmd struct {
	Status  ProxyPrimeStatusCmd  `cmd:"" help:"Show Codex window priming configuration"`
	Enable  ProxyPrimeEnableCmd  `cmd:"" help:"Enable Codex window priming"`
	Disable ProxyPrimeDisableCmd `cmd:"" help:"Disable Codex window priming"`
}

type ProxyPrimeStatusCmd struct{}
type ProxyPrimeEnableCmd struct{}
type ProxyPrimeDisableCmd struct{}

type ProxyEndpointCmd struct{}

// ModelsCmd groups local model registry commands.
type ModelsCmd struct {
	List    ModelsListCmd    `cmd:"" help:"List active registry models"`
	Refresh ModelsRefreshCmd `cmd:"" help:"Refresh registry data and publish caches"`
	Overlay ModelsOverlayCmd `cmd:"" help:"Manage user model overlays"`
}

type ModelsListCmd struct {
	Provider string `help:"Filter by provider: anthropic, codex, zai or grok" placeholder:"PROVIDER"`
}

type ModelsRefreshCmd struct{}

type ModelsOverlayCmd struct {
	Add    ModelsOverlayAddCmd    `cmd:"" help:"Add or update user model overlay"`
	Remove ModelsOverlayRemoveCmd `cmd:"" help:"Remove user model overlay"`
	Prune  ModelsOverlayPruneCmd  `cmd:"" help:"Remove overlays now supplied natively"`
}

type ModelsOverlayAddCmd struct {
	Provider  string `help:"Provider: anthropic, codex, zai or grok" placeholder:"PROVIDER"`
	ID        string `help:"Model ID to add" placeholder:"MODEL"`
	CloneFrom string `help:"Native model ID to copy metadata from" placeholder:"MODEL"`
}

type ModelsOverlayRemoveCmd struct {
	Provider string `help:"Provider: anthropic, codex, zai or grok" placeholder:"PROVIDER"`
	ID       string `help:"Model ID to remove" placeholder:"MODEL"`
}

type ModelsOverlayPruneCmd struct{}

// LoginCmd adds a new account via OAuth.
type LoginCmd struct {
	Activate bool `help:"Set as active account after login"`
}

// AccountsCmd lists known accounts.
type AccountsCmd struct{}

// SwitchCmd switches the active account.
type SwitchCmd struct {
	Email string `arg:"" help:"Email of account to activate"`
}

// RemoveCmd removes a stored account.
type RemoveCmd struct {
	Emails []string `arg:"" name:"email" help:"Emails of accounts to remove"`
}

// version is set at build time via -ldflags. Falls back to "dev".
var version = "dev"

func cliKongOptions() []kong.Option {
	return []kong.Option{
		kong.Name("cq"),
		kong.Description("Check AI provider usage limits"),
		kong.UsageOnError(),
		kong.Vars{"version": version},
	}
}

var windowsMSIProxyHook func([]string) error

func main() {
	zcode.EnableVersionDiscovery()
	if antigravity.RunOrchestratorHook(os.Args[1:], os.Stdin, os.Stdout) {
		return
	}
	if handled, err := runWindowsDotsCloudEntry(os.Args[1:], os.Stdin, os.Stdout, os.Stderr); handled {
		if err != nil {
			fmt.Fprintf(os.Stderr, "cq: %v\n", err)
			os.Exit(dotsExitCode(err))
		}
		return
	}
	if handled, err := runWindowsHarnessStdioEntry(os.Args[1:], os.Stdin, os.Stdout, os.Stderr); handled {
		if err != nil {
			fmt.Fprintf(os.Stderr, "cq: %v\n", err)
			os.Exit(dotsExitCode(err))
		}
		return
	}
	if handled, err := runNativeProxyEntry(os.Args[1:], os.Stdout); handled {
		if err != nil {
			fmt.Fprintf(os.Stderr, "cq: native proxy: %v\n", err)
			os.Exit(1)
		}
		return
	}
	if handled, err := runCodexDotsEntry(os.Args[1:], os.Stdout, os.Stderr); handled {
		if err != nil {
			fmt.Fprintf(os.Stderr, "cq: %v\n", err)
			os.Exit(dotsExitCode(err))
		}
		return
	}
	if handled, err := runPlatformRuntimeUpgradeEntry(os.Args[1:]); handled {
		if err != nil {
			fmt.Fprintf(os.Stderr, "cq: runtime upgrade: %v\n", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) >= 3 && os.Args[1] == "proxy" && os.Args[2] == "runtime-check" {
		if err := runProxyRuntimeCheck(os.Args[3:], os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "cq: runtime preflight failed")
			os.Exit(1)
		}
		return
	}
	if isLinuxAcceptanceHelperCommand(os.Args[1:]) {
		if err := runLinuxAcceptanceHelper(context.Background()); err != nil {
			fmt.Fprintln(os.Stderr, "cq: Linux acceptance helper failed")
			os.Exit(1)
		}
		return
	}
	if isCandidateRuntimeCommand(os.Args[1:]) {
		if err := runCandidateRuntimeChild(context.Background(), os.Args[3:]); err != nil {
			fmt.Fprintln(os.Stderr, "cq: candidate runtime failed")
			os.Exit(1)
		}
		return
	}
	if windowsMSIProxyHook != nil && len(os.Args) > 1 && os.Args[1] == "__msi-proxy" {
		if err := windowsMSIProxyHook(os.Args[2:]); err != nil {
			fmt.Fprintf(os.Stderr, "cq: Windows MSI proxy handoff: %v\n", err)
			os.Exit(1)
		}
		return
	}
	if handled, exitCode, err := runPureGlobalInspection(os.Args[1:], os.Stdout, os.Stderr); handled {
		if err != nil && !pureInspectionErrorWasRendered(err) {
			fmt.Fprintf(os.Stderr, "cq: %v\n", err)
			exitCode = 1
		}
		if exitCode != 0 {
			os.Exit(exitCode)
		}
		return
	}
	// Legacy endpoint inspection is deliberately read-only. It must bypass
	// compatibility initialisation because that path may create or update files.
	if isReadOnlyLegacyEndpointInspectCommand(os.Args[1:]) {
		if err := runProxy(os.Args[2:]); err != nil {
			fmt.Fprintf(os.Stderr, "cq: %v\n", err)
			os.Exit(1)
		}
		return
	}
	// Service status is read-only and must not initialise the compatibility epoch.
	serviceStatusOnly := len(os.Args) >= 3 && os.Args[1] == "service" && os.Args[2] == "status"
	if !serviceStatusOnly && !isCodexHarnessCommand(os.Args[1:]) {
		if err := ensureCompatibilityEpoch(); err != nil {
			fmt.Fprintf(os.Stderr, "cq: compatibility: %v\n", err)
			os.Exit(1)
		}
	}
	// Handle commands that conflict with kong's default:"withargs" on CheckCmd.
	// Kong validates the enum constraint on providers before trying command
	// matching, so "refresh" and "agent" must be intercepted first.
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "refresh":
			if err := runRefreshCommand(os.Args[2:]); err != nil {
				fmt.Fprintf(os.Stderr, "cq: %v\n", err)
				os.Exit(refreshExitCode(err))
			}
			return
		case "agent":
			if err := runAgent(os.Args[2:]); err != nil {
				fmt.Fprintf(os.Stderr, "cq: %v\n", err)
				os.Exit(1)
			}
			return
		case "service":
			if err := runService(os.Args[2:]); err != nil {
				fmt.Fprintf(os.Stderr, "cq: %v\n", err)
				os.Exit(1)
			}
			return
		case "proxy":
			if err := runProxy(os.Args[2:]); err != nil {
				fmt.Fprintf(os.Stderr, "cq: %v\n", err)
				os.Exit(1)
			}
			return
		case "models":
			if err := runModelsCommand(os.Args[2:]); err != nil {
				fmt.Fprintf(os.Stderr, "cq: %v\n", err)
				os.Exit(1)
			}
			return
		case "codex":
			if len(os.Args) > 2 && os.Args[2] == "validate" {
				if err := runCodexValidate(os.Args[3:]); err != nil {
					fmt.Fprintf(os.Stderr, "cq: %v\n", err)
					os.Exit(1)
				}
				return
			}
			if len(os.Args) > 2 && os.Args[2] == "canary" {
				if err := runCodexCanary(os.Args[3:]); err != nil {
					fmt.Fprintf(os.Stderr, "cq: %v\n", err)
					os.Exit(1)
				}
				return
			}
		}
	}

	var cli CLI
	ctx := kong.Parse(&cli, cliKongOptions()...)
	if err := dispatch(ctx, &cli); err != nil {
		fmt.Fprintf(os.Stderr, "cq: %v\n", err)
		os.Exit(1)
	}
}

var commandHarnessRunner = defaultCodexHarnessRunner

var ensureCompatibilityEpoch = func() error {
	fs := fsutil.OSFileSystem{}
	return compat.EnsureDefaultEpoch(fs, os.Getenv, compat.CurrentEpoch)
}

func runAgent(args []string) error {
	if len(args) > 0 && isHelpToken(args[0]) {
		path := []string{"agent"}
		if len(args) > 1 && args[0] == "help" {
			path = append(path, args[1:]...)
		}
		return writeManualHelp(os.Stdout, path)
	}
	if len(args) == 0 {
		_ = writeManualHelp(os.Stderr, []string{"agent"})
		return fmt.Errorf("missing subcommand")
	}
	switch args[0] {
	case "install":
		if helpRequested(args[1:]) {
			return writeManualHelp(os.Stdout, []string{"agent", "install"})
		}
		return installAgent(1800)
	case "uninstall":
		if helpRequested(args[1:]) {
			return writeManualHelp(os.Stdout, []string{"agent", "uninstall"})
		}
		return uninstallAgent()
	default:
		return fmt.Errorf("unknown agent command: %s", args[0])
	}
}

func dispatch(ctx *kong.Context, cli *CLI) error {
	return dispatchWithAccounts(ctx, cli, app.RunAccounts)
}

func dispatchWithAccounts(ctx *kong.Context, cli *CLI, accounts func(provider.ID, bool) error) error {
	if command, ok := strings.CutPrefix(ctx.Command(), "codex resets shared "); ok {
		return runSharedResetCommand(context.Background(), command, cli.Codex.Resets.Shared, cli.JSON)
	}
	if strings.HasPrefix(ctx.Command(), "codex harness ") {
		return commandHarnessRunner().execute(strings.TrimPrefix(ctx.Command(), "codex harness "), cli.Codex.Harness, cli.JSON, os.Stdout)
	}
	if strings.HasPrefix(ctx.Command(), "codex desktop ") {
		return defaultDotsRunner().execute(context.Background(), cli.Codex.Desktop.options(), strings.TrimPrefix(ctx.Command(), "codex desktop "), cli.JSON, os.Stdout, os.Stderr)
	}
	if strings.HasPrefix(ctx.Command(), "codex dots ") {
		return defaultDotsRunner().execute(context.Background(), &cli.Codex.Dots, strings.TrimPrefix(ctx.Command(), "codex dots "), cli.JSON, os.Stdout, os.Stderr)
	}
	if strings.HasPrefix(ctx.Command(), "codex network usage ") {
		return defaultNativeUsageRunner().execute(context.Background(), strings.TrimPrefix(ctx.Command(), "codex network usage "), cli.JSON, os.Stdout)
	}
	if strings.HasPrefix(ctx.Command(), "codex network ") {
		return defaultNativeNetworkRunner().execute(context.Background(), strings.TrimPrefix(ctx.Command(), "codex network "), cli.JSON, os.Stdout)
	}
	if strings.HasPrefix(ctx.Command(), "zai zcode ") {
		return runZAIZCodeCommand(context.Background(), strings.TrimPrefix(ctx.Command(), "zai zcode "), cli.ZAI.ZCode, cli.JSON, defaultZCodeCommandDependencies())
	}
	if strings.HasPrefix(ctx.Command(), "grok prime ") {
		return runGrokPrimeCommand(context.Background(), strings.TrimPrefix(ctx.Command(), "grok prime "), cli.JSON, defaultGrokPrimeDependencies())
	}
	if strings.HasPrefix(ctx.Command(), "zai prime ") {
		return runZAIPrimeCommand(context.Background(), strings.TrimPrefix(ctx.Command(), "zai prime "), cli.JSON, defaultZAIPrimeDependencies())
	}
	if strings.HasPrefix(ctx.Command(), "zai peak-hold ") {
		return runZAIPeakHoldCommand(strings.TrimPrefix(ctx.Command(), "zai peak-hold "), cli.ZAI.PeakHold, cli.JSON, defaultZAIPeakHoldDependencies())
	}
	if strings.HasPrefix(ctx.Command(), "zai resets schedule ") {
		return runZAIResetScheduleCommand(context.Background(), strings.TrimPrefix(ctx.Command(), "zai resets schedule "), cli.ZAI.Resets.Schedule, cli.JSON, defaultZAIResetScheduleDependencies())
	}
	if strings.HasPrefix(ctx.Command(), "zai resets ") {
		return runZAIResetsCommand(context.Background(), strings.TrimPrefix(ctx.Command(), "zai resets "), cli.ZAI.Resets, cli.JSON, defaultZAIResetsDependencies())
	}
	if strings.HasPrefix(ctx.Command(), "need ") {
		return runNeed(context.Background(), cli.Need, cli.JSON)
	}
	switch ctx.Command() {
	case "check", "check <providers>":
		return runCheck(cli)
	case "claude login":
		err := app.RunLogin(context.Background(), httputil.NewClient(10*time.Second, version), cli.Claude.Login.Activate)
		if err == nil {
			invalidateProviderCache(provider.Claude)
		}
		return err
	case "claude accounts":
		return accounts(provider.Claude, cli.JSON)
	case "claude switch <email>":
		err := app.RunSwitch(provider.Claude, cli.Claude.Switch.Email, httputil.NewClient(10*time.Second, version))
		if err == nil {
			invalidateProviderCache(provider.Claude)
		}
		return err
	case "claude remove <email>":
		removed, err := app.RunRemove(provider.Claude, cli.Claude.Remove.Emails, httputil.NewClient(10*time.Second, version))
		if removed {
			invalidateProviderCache(provider.Claude)
		}
		return err
	case "codex login":
		err := app.RunCodexLogin(context.Background(), httputil.NewClient(10*time.Second, version), cli.Codex.Login.Activate)
		if err == nil {
			invalidateProviderCache(provider.Codex)
		}
		return err
	case "codex accounts":
		return accounts(provider.Codex, cli.JSON)
	case "codex credits enable <account-reference>":
		return runDefaultCodexCredits("enable", cli.Codex.Credits.Enable.Reference, cli.JSON)
	case "codex credits disable <account-reference>":
		return runDefaultCodexCredits("disable", cli.Codex.Credits.Disable.Reference, cli.JSON)
	case "codex credits status <account-reference>":
		return runDefaultCodexCredits("status", cli.Codex.Credits.Status.Reference, cli.JSON)
	case "codex api-credits connect", "codex api-credits connect <profile>", "codex api-credits connect <profile> <organisation>":
		return runPlatformCreditsAction(context.Background(), cli.Codex.APICredits, "connect", cli.JSON, os.Stdout, os.Stderr)
	case "codex api-credits disconnect", "codex api-credits disconnect <profile>":
		return runPlatformCreditsAction(context.Background(), cli.Codex.APICredits, "disconnect", cli.JSON, os.Stdout, os.Stderr)
	case "codex api-credits read", "codex api-credits read <profile>":
		return runPlatformCreditsAction(context.Background(), cli.Codex.APICredits, "read", cli.JSON, os.Stdout, os.Stderr)
	case "codex switch <email>":
		err := app.RunSwitch(provider.Codex, cli.Codex.Switch.Email, httputil.NewClient(10*time.Second, version))
		if err == nil {
			invalidateProviderCache(provider.Codex)
		}
		return err
	case "codex remove <email>":
		removed, err := app.RunRemove(provider.Codex, cli.Codex.Remove.Emails, httputil.NewClient(10*time.Second, version))
		if removed {
			invalidateProviderCache(provider.Codex)
		}
		return err
	case "codex resets list", "codex resets list <account-reference>":
		return withCodexResetsDependencies(context.Background(), func(deps codexResetsDependencies) error {
			return runCodexResetsList(context.Background(), cli.Codex.Resets.List, cli.JSON, deps)
		})
	case "codex resets recommend":
		return withCodexResetsDependencies(context.Background(), func(deps codexResetsDependencies) error {
			return runCodexResetsRecommendOptions(context.Background(), cli.Codex.Resets.Recommend, cli.JSON, deps)
		})
	case "codex resets use <account-reference>":
		return withCodexResetsDependencies(context.Background(), func(deps codexResetsDependencies) error {
			return runCodexResetsUse(context.Background(), cli.Codex.Resets.Use, cli.JSON, deps)
		})
	case "codex resets schedule status", "codex resets schedule remove <entry>", "codex resets schedule disable", "codex resets schedule cancel":
		deps, err := localCodexResetScheduleDependencies()
		if err != nil {
			return err
		}
		return runCodexResetScheduleCommand(context.Background(), ctx.Command(), cli.Codex.Resets.Schedule, cli.JSON, deps)
	case "codex resets schedule add <account-reference>", "codex resets schedule set <entry>", "codex resets schedule mode <value>", "codex resets schedule enable":
		return withCodexResetsDependencies(context.Background(), func(deps codexResetsDependencies) error {
			return runCodexResetScheduleCommand(context.Background(), ctx.Command(), cli.Codex.Resets.Schedule, cli.JSON, deps)
		})

	case "opencode login":
		return runOpenCodeLogin(context.Background())
	case "opencode switch <email>":
		return runOpenCodeSwitch(context.Background(), cli.OpenCode.Switch.Email, cli.JSON)
	case "opencode remove", "opencode remove <email>":
		return runOpenCodeRemove(context.Background(), cli.OpenCode.Remove, cli.JSON)
	case "grok login", "grok accounts", "grok switch <reference>", "grok remove <reference>", "grok resets list", "grok resets list <reference>":
		deps, err := defaultGrokCommandDependencies()
		if err != nil {
			return err
		}
		return runGrokCommand(context.Background(), strings.TrimPrefix(ctx.Command(), "grok "), cli.Grok, cli.JSON, deps)
	case "gemini accounts", "gemini remove", "gemini connect":
		return runGeminiCommand(context.Background(), ctx.Command(), cli.JSON)
	case "zai login", "zai accounts", "zai switch <reference>", "zai remove", "zai remove <reference>", "zai route <reference> <transport>":
		return runZAICommand(context.Background(), strings.TrimPrefix(ctx.Command(), "zai "), cli.ZAI, cli.JSON, defaultZAICommandDependencies())
	default:
		return fmt.Errorf("unknown command: %s", ctx.Command())
	}
}

// invalidateProviderCache removes the cached result file for a provider.
// Best-effort: errors are logged to stderr.
func invalidateProviderCache(id provider.ID) {
	dir, err := cache.DefaultDir()
	if err != nil {
		fmt.Fprintf(os.Stderr, "cq: cache invalidate %s: %v\n", id, err)
		return
	}
	invalidateProviderCacheAt(dir, id)
}

func invalidateProviderCacheAt(dir string, id provider.ID) {
	path := filepath.Join(dir, string(id)+".json")
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		fmt.Fprintf(os.Stderr, "cq: cache invalidate %s: %v\n", id, err)
	}
}

func runCheck(cli *CLI) (returnErr error) {
	roots, err := userdirs.Default()
	if err != nil {
		return fmt.Errorf("resolve CQ directories: %w", err)
	}
	providerIDs := checkProviderIDs
	selected, sharedBudget := sharedBudgetChecks(fsutil.OSFileSystem{}, os.Getenv, roots.Config, cli.Check.Providers)
	if len(cli.Check.Providers) > 0 {
		providerIDs = make([]provider.ID, len(selected))
		for i, p := range selected {
			providerIDs[i] = provider.ID(p)
		}
	}
	httpClient := httputil.NewClient(10*time.Second, version)
	codexHTTPClient, closeCodexClient := checkCodexHTTPClient(providerIDs, httpClient, checkClientDependencies{
		loadConfig: proxy.LoadExistingConfig,
		openEgress: func(port int) (http.RoundTripper, func() error, error) {
			egress, err := proxy.OpenRuntimeEgressClient(port, fsutil.OSFileSystem{})
			if err != nil {
				return nil, nil, err
			}
			return egress.HTTP, egress.Close, nil
		},
	})
	if closeCodexClient != nil {
		defer func() { returnErr = errors.Join(returnErr, closeCodexClient()) }()
	}
	codexProvider := newCodexProvider(codexHTTPClient)
	grokHome, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("resolve Grok credential sources: %w", err)
	}
	var geminiDisconnected bool
	if slices.Contains(providerIDs, provider.Gemini) {
		geminiDisconnected, err = geminiprov.Disconnected(fsutil.OSFileSystem{}, roots.Config)
		if err != nil {
			fmt.Fprintf(os.Stderr, "cq: %v; run cq gemini connect to restore discovery\n", err)
		}
	}
	services := map[provider.ID]provider.Services{
		provider.Claude: {Usage: claudeprov.New(httpClient)},
		provider.Codex:  {Usage: codexProvider},
		provider.Gemini: {Usage: geminiprov.New(), Disabled: geminiDisconnected},
		provider.Grok:   {Usage: grokprov.New(grokReadAuthority(fsutil.OSFileSystem{}, roots.Config, grokHTTPClient(15*time.Second), os.Getenv, grokHome))},
		provider.ZAI:    {Usage: zaiprov.NewDiscoveredAccounts(httpClient, fsutil.OSFileSystem{}, os.Getenv, roots.Config)},
	}

	tty := isTerminal()
	ttyRenderer := &output.TTYRenderer{
		W: os.Stdout,
	}
	var renderer app.Renderer
	if cli.JSON {
		renderer = &output.JSONRenderer{
			W:        os.Stdout,
			Pretty:   tty,
			Colorise: tty,
		}
	} else {
		renderer = ttyRenderer
	}

	c, err := cache.New(cache.OSFileSystem{}, roots.Cache, cacheTTL())
	if err != nil {
		fmt.Fprintf(os.Stderr, "cq: cache unavailable, running uncached: %v\n", err)
		c = nil
	}

	hist, err := history.New(fsutil.OSFileSystem{}, roots.Cache)
	if err != nil {
		fmt.Fprintf(os.Stderr, "cq: history unavailable, gauge will cold-start: %v\n", err)
		hist = nil
	}

	runner := &app.Runner{
		Clock:                     systemClock{},
		Cache:                     c,
		History:                   hist,
		Services:                  services,
		Renderer:                  renderer,
		SharedBudgets:             sharedBudget,
		CodexResetForecast:        loadCodexResetForecast,
		CodexResetCreditInventory: (codexprov.ResetCreditDisplayCache{FS: fsutil.OSFileSystem{}, Dir: roots.Cache}).Get,
		CodexSharedResetStatus:    loadSharedResetReportStatus,
		CodexAnnouncedReset:       localCodexResetAnnouncementSource(fsutil.OSFileSystem{}, roots.Cache),
	}

	ctx := context.Background()
	req := app.RunRequest{
		Providers: providerIDs,
		Refresh:   cli.Refresh,
	}
	report, err := runner.BuildReport(ctx, req)
	if err != nil {
		return err
	}
	filterMainCheckDisplay(&report, cli)
	for _, section := range report.Providers {
		if section.ID == provider.Codex {
			accounts, eligibilityErr := codexProvider.RoutingAccounts(ctx)
			if eligibilityErr == nil {
				eligibilityErr = enrichCodexProxyEligibility(ctx, &report, accounts)
			} else {
				eligibilityErr = fmt.Errorf("list Codex routing accounts: %w", eligibilityErr)
			}
			if eligibilityErr != nil {
				fmt.Fprintf(os.Stderr, "cq: Codex proxy eligibility unavailable: %v\n", eligibilityErr)
			}
			if !cli.JSON {
				profiles := newPlatformCreditProfiles(fsutil.OSFileSystem{}, roots.State)
				enrichCodexPlatformCreditDisplay(&report, accounts, profiles.readDisplayObservations)
			}
			break
		}
	}
	for i := range report.Providers {
		if report.Providers[i].ID == provider.ZAI {
			store := &proxy.ZAIResetScheduleStore{FS: fsutil.OSFileSystem{}, Path: filepath.Join(roots.State, "zai-reset-schedule.json")}
			state, _ := store.Load()
			enrichZAIResetReport(ctx, &report.Providers[i], state, defaultZAIResetsDependencies())
			if !cli.JSON {
				if cfg, err := proxy.LoadExistingConfig(); err == nil {
					report.Providers[i].ZAIPeakHoldEnabled = cfg.ZAIPeakHoldEnabledAt(report.GeneratedAt)
				}
			}
			break
		}
	}
	if !cli.JSON {
		ttyRenderer.Now = report.GeneratedAt
	}
	return renderer.Render(ctx, report)
}

func filterMainCheckDisplay(report *app.Report, cli *CLI) {
	if cli.JSON || len(cli.Check.Providers) > 0 {
		return
	}
	report.Providers = slices.DeleteFunc(report.Providers, func(section app.ProviderReport) bool {
		for _, result := range section.Results {
			// Some credentials need additional setup. Keep diagnostics for accounts
			// CQ can identify, even when their provider reports not_configured.
			if result.Status != quota.StatusError || result.Error == nil || result.Error.Code != "not_configured" ||
				result.AccountID != "" || result.AccountKey != "" || result.Email != "" {
				return false
			}
		}
		return true
	})
}

type checkClientDependencies struct {
	loadConfig func() (*proxy.Config, error)
	openEgress func(int) (http.RoundTripper, func() error, error)
}

// Usage checks borrow the running broker instead of starting another tunnel.
// Setup failures stay isolated to Codex and never fall back to direct egress.
func checkCodexHTTPClient(providers []provider.ID, base httputil.Doer, deps checkClientDependencies) (httputil.Doer, func() error) {
	if !slices.Contains(providers, provider.Codex) {
		return base, nil
	}
	cfg, err := deps.loadConfig()
	if errors.Is(err, os.ErrNotExist) {
		return base, nil
	}
	if err != nil {
		return checkClientError{fmt.Errorf("Codex usage egress configuration unavailable: %w", err)}, nil
	}
	if cfg.CodexEgressProxy == "" && cfg.CodexWireGuardProfile == "" {
		return base, nil
	}
	transport, closeClient, err := deps.openEgress(cfg.Port)
	if err != nil {
		return checkClientError{fmt.Errorf("Codex usage runtime egress unavailable; no direct fallback: %w", err)}, nil
	}
	return httputil.NewClientWithTransport(10*time.Second, version, transport), closeClient
}

type checkClientError struct{ err error }

func (c checkClientError) Do(*http.Request) (*http.Response, error) { return nil, c.err }

type systemClock struct{}

func (systemClock) Now() time.Time { return time.Now() }

func isTerminal() bool {
	fi, err := os.Stdout.Stat()
	if err != nil {
		return false
	}
	return fi.Mode()&os.ModeCharDevice != 0
}

func cacheTTL() time.Duration {
	if v := os.Getenv("CQ_TTL"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			if n < 0 {
				n = 0
			}
			if n > 3600 {
				n = 3600
			}
			return time.Duration(n) * time.Second
		}
	}
	return 30 * time.Second
}

func newCodexProvider(client httputil.Doer) *codexprov.Provider {
	p := codexprov.New(client)
	p.RefreshAuthority = proxy.OpenCodexRefreshAuthority
	return p
}
