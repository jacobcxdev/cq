package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/alecthomas/kong"
	"github.com/jacobcxdev/cq/internal/codexdesktop"
	"github.com/jacobcxdev/cq/internal/proxy"
)

// CodexDesktopCmd controls the ChatGPT desktop runtime.
type CodexDesktopCmd struct {
	Root    string              `help:"Private desktop runtime directory" placeholder:"ABS_PATH"`
	Install CodexDotsInstallCmd `cmd:"" help:"Install the ChatGPT desktop runtime"`
	Launch  CodexDotsActionCmd  `cmd:"" help:"Launch ChatGPT via CQ"`
	Start   CodexDotsActionCmd  `cmd:"" help:"Start the desktop runtime"`
	Stop    CodexDotsActionCmd  `cmd:"" help:"Stop the runtime after quitting ChatGPT"`
	Status  CodexDotsActionCmd  `cmd:"" help:"Check desktop runtime and Dots readiness"`
	Recover struct {
		Thread string `arg:"" help:"Remote Codex thread link with hostId"`
	} `cmd:"" help:"Refresh an unconfirmed submission in one idle remote chat without resending it"`
}

func (d CodexDesktopCmd) options() *CodexDotsCmd {
	return &CodexDotsCmd{Root: d.Root, Install: d.Install, recoverLink: d.Recover.Thread}
}

// CodexDotsCmd manages the Dots adapter and its private state.
type CodexDotsCmd struct {
	Root      string                `help:"Private Dots installation directory (default ~/.local/share/cq/dots)" placeholder:"ABS_PATH"`
	Install   CodexDotsInstallCmd   `cmd:"" help:"Install multi-account Dots for the normal native app"`
	Launch    CodexDotsActionCmd    `cmd:"" help:"Launch ChatGPT through the installed Dots adapter"`
	Start     CodexDotsActionCmd    `cmd:"" help:"Start Dots in the configured native app"`
	Stop      CodexDotsActionCmd    `cmd:"" help:"Stop the Dots adapter after quitting the app"`
	Status    CodexDotsActionCmd    `cmd:"" help:"Show Dots status"`
	Sync      CodexDotsActionCmd    `cmd:"" help:"Refresh Dots account discovery"`
	List      CodexDotsActionCmd    `cmd:"" help:"List discovered Dots"`
	Order     CodexDotsOrderCmd     `cmd:"" help:"Set persistent sidebar order; unlisted Dots follow in their existing order"`
	Prime     CodexDotsPrimeCmd     `cmd:"" help:"Prime a Dot or all discovered Dots"`
	Broadcast CodexDotsBroadcastCmd `cmd:"" help:"Send a user message to every discovered Dot"`
	Board     CodexDotsBoardCmd     `cmd:"" help:"Show or assign one local chat as the shared Dot message board"`

	recoverLink string // Only the desktop command accepts this argument.
}

type CodexDotsInstallCmd struct {
	Mode          string `help:"Use normal native profile or isolated research profile" default:"native" enum:"native,isolated"`
	App           string `help:"Native app bundle (Windows: registered official package)" placeholder:"ABS_PATH"`
	SystemAuth    string `help:"Read-only native Codex authentication path" placeholder:"ABS_PATH"`
	CQAccounts    string `help:"Read-only CQ Codex accounts directory" placeholder:"ABS_PATH"`
	AccountSource string `help:"Optional read-only CodexBar account directory" placeholder:"ABS_PATH"`
}
type CodexDotsActionCmd struct{}
type CodexDotsOrderCmd struct {
	Dots []string `arg:"" help:"Stable Dot handles or exact unambiguous names, in sidebar order"`
}
type CodexDotsPrimeCmd struct {
	Dot string `arg:"" optional:"" help:"Stable Dot handle or exact unambiguous display name"`
	All bool   `help:"Prime all discovered Dots"`
}
type CodexDotsBroadcastCmd struct {
	Message string `arg:"" help:"Message to send once to every discovered Dot (1 to 3000 characters)"`
}
type CodexDotsBoardCmd struct {
	Thread string `arg:"" optional:"" help:"Existing local thread ID or codex://threads/ID link"`
	Clear  bool   `help:"Remove the shared message board binding"`
}

func dotsExitCode(err error) int {
	if errors.Is(err, codexdesktop.ErrDesktopPackageBusy) {
		return codexdesktop.DesktopPackageBusyExitCode
	}
	var child *codexdesktop.CloudStdioExitError
	if errors.As(err, &child) && child.Code > 0 && child.Code <= 255 {
		return child.Code
	}
	return 1
}

var dotsBoardThread = regexp.MustCompile(`^[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)
var desktopRecoveryLink = regexp.MustCompile(`^codex://threads/([0-9a-f-]+)\?hostId=remote-control(?::|%3[Aa])(env_[A-Za-z0-9_-]+)$`)
var errDesktopRecoveryLink = errors.New("expected one remote Codex thread link with a hostId")

type dotsRunner struct {
	home       func() (string, error)
	executable func() (string, error)
	baseURL    func() (string, error)
	app        func() (codexdesktop.Settings, string, error)
	launch     func(context.Context, string, io.Writer, io.Writer) error
	recover    func(codexdesktop.Controller, context.Context, string, string) (string, error)
	run        func(context.Context, codexdesktop.Controller, codexdesktop.Request) (map[string]any, error)
}

func defaultDotsRunner() dotsRunner {
	return dotsRunnerWithConfig(proxy.LoadExistingConfig)
}

func dotsRunnerWithConfig(loadConfig func() (*proxy.Config, error)) dotsRunner {
	return dotsRunner{
		home: os.UserHomeDir,
		executable: func() (string, error) {
			return dotsExecutable(os.Args[0])
		},
		baseURL: func() (string, error) {
			cfg, err := loadConfig()
			if err != nil {
				return "", fmt.Errorf("CQ proxy configuration unavailable: %w", err)
			}
			return "http://127.0.0.1:" + strconv.Itoa(cfg.Port), nil
		},
		app:     resolveDotsInstallApp,
		recover: codexdesktop.Controller.RecoverSubmission,
		launch: func(ctx context.Context, root string, stdout, stderr io.Writer) error {
			return codexdesktop.RunHelper(ctx, "desktop-launch", root, nil, os.Stdin, stdout, stderr)
		},
		run: func(ctx context.Context, controller codexdesktop.Controller, request codexdesktop.Request) (map[string]any, error) {
			return controller.Execute(ctx, request)
		},
	}
}

func dotsExecutable(invoked string) (string, error) {
	path, err := exec.LookPath(invoked)
	if err != nil {
		return "", err
	}
	return filepath.Abs(path)
}

func dotsNativeLaunch(command, root, mode string) (bool, error) {
	switch command {
	case "install":
		return mode == "native", nil
	case "start", "sync":
		data, err := codexdesktop.ReadOwned(filepath.Join(root, "settings.json"), "")
		if err != nil {
			return false, err
		}
		var settings struct {
			Mode string `json:"integration_mode"`
		}
		if err := json.Unmarshal(data, &settings); err != nil {
			return false, fmt.Errorf("invalid Dots integration mode: %w", err)
		}
		return settings.Mode == "native", nil
	default:
		return false, nil
	}
}

func runCodexDotsEntry(args []string, stdout, stderr io.Writer) (bool, error) {
	if len(args) > 0 && args[0] == "__dots" {
		if len(args) < 3 {
			return true, fmt.Errorf("Dots helper requires a role and installation root")
		}
		return true, codexdesktop.RunHelper(context.Background(), args[1], args[2], args[3:], os.Stdin, stdout, stderr)
	}
	filtered := make([]string, 0, len(args))
	jsonOutput := false
	positional := false
	for _, arg := range args {
		if positional {
			filtered = append(filtered, arg)
			continue
		}
		if arg == "--" {
			positional = true
			filtered = append(filtered, arg)
			continue
		}
		if arg == "--json" || arg == "-j" {
			jsonOutput = true
		} else if strings.HasPrefix(arg, "--json=") || strings.HasPrefix(arg, "-j=") {
			value := strings.SplitN(arg, "=", 2)[1]
			parsed, err := strconv.ParseBool(value)
			if err != nil {
				filtered = append(filtered, arg)
			} else {
				jsonOutput = parsed
			}
		} else {
			filtered = append(filtered, arg)
		}
	}
	if len(filtered) < 2 || filtered[0] != "codex" || (filtered[1] != "dots" && filtered[1] != "desktop") {
		return false, nil
	}
	var options CodexDotsCmd
	var desktop CodexDesktopCmd
	var target any = &options
	if filtered[1] == "desktop" {
		target = &desktop
	}
	parser, err := kong.New(target, kong.Name("cq codex "+filtered[1]), kong.Writers(stdout, stderr), kong.Exit(func(int) {}))
	if err != nil {
		return true, err
	}
	parsed, err := parser.Parse(filtered[2:])
	for index, arg := range filtered[2:] {
		if arg == "--" {
			break
		}
		if arg == "--help" || arg == "-h" || index == 0 && arg == "help" {
			return true, nil
		}
	}
	if err != nil {
		// Parser errors can echo an unexpected argument, including a private URL.
		if filtered[1] == "desktop" && slices.Contains(filtered[2:], "recover") {
			return true, errDesktopRecoveryLink
		}
		return true, err
	}
	if filtered[1] == "desktop" {
		options = *desktop.options()
	}
	return true, defaultDotsRunner().execute(context.Background(), &options, parsed.Command(), jsonOutput, stdout, stderr)
}

func (runner dotsRunner) execute(ctx context.Context, options *CodexDotsCmd, command string, jsonOutput bool, stdout, stderr io.Writer) error {
	home, err := runner.home()
	if err != nil {
		return err
	}
	root := options.Root
	if root == "" {
		root, err = dotsDefaultRoot(home)
		if err != nil {
			return err
		}
	}
	if !filepath.IsAbs(root) || filepath.Clean(root) != root {
		return fmt.Errorf("Dots root must be a clean absolute path")
	}
	if dotsContains(canonicalDotsPath(root), canonicalDotsPath(home)) {
		return fmt.Errorf("Dots root must not contain the home directory")
	}
	protectedState, err := codexdesktop.ProtectedAppRoots(home)
	if err != nil {
		return err
	}
	for _, path := range protectedState {
		if overlapsDotsRoot(root, path) {
			return fmt.Errorf("Dots root overlaps an app or credential path")
		}
	}
	root = canonicalDotsPath(root)
	operation := strings.Fields(command)
	if len(operation) == 0 {
		return fmt.Errorf("missing Dots command")
	}
	op := operation[0]
	if op == "launch" {
		if runner.launch == nil {
			return errors.New("Dots launcher unavailable")
		}
		return runner.launch(ctx, root, stdout, stderr)
	}
	if op == "prime" && (options.Prime.All == (options.Prime.Dot != "")) {
		return fmt.Errorf("choose a stable Dot handle, an unambiguous name, or --all")
	}
	if op == "broadcast" && (strings.TrimSpace(options.Broadcast.Message) == "" || utf8.RuneCountInString(options.Broadcast.Message) > 3000) {
		return fmt.Errorf("broadcast message must contain 1 to 3000 characters")
	}
	if op == "board" {
		if options.Board.Clear && options.Board.Thread != "" {
			return fmt.Errorf("choose a board thread or --clear")
		}
		if options.Board.Thread != "" && !dotsBoardThread.MatchString(strings.TrimPrefix(options.Board.Thread, "codex://threads/")) {
			return fmt.Errorf("board must be an exact local thread ID or codex://threads/ID link")
		}
	}
	request := codexdesktop.Request{Operation: op}
	if op == "install" {
		install := options.Install
		if err := dotsInstallApp(&install, runner.app); err != nil {
			return err
		}
		if install.Mode == "" {
			install.Mode = "native"
		}
		if install.Mode != "native" && install.Mode != "isolated" {
			return fmt.Errorf("Dots mode must be native or isolated")
		}
		if install.SystemAuth == "" {
			install.SystemAuth = filepath.Join(home, ".codex", "auth.json")
		}
		if install.CQAccounts == "" {
			install.CQAccounts = filepath.Join(home, ".codex", "accounts")
		}
		inputs := []string{install.App, install.SystemAuth, install.CQAccounts}
		if install.AccountSource != "" {
			inputs = append(inputs, install.AccountSource)
		}
		for _, path := range inputs {
			if !filepath.IsAbs(path) || filepath.Clean(path) != path {
				return fmt.Errorf("Dots install paths must be clean and absolute")
			}
		}
		protected := append(inputs, filepath.Dir(install.SystemAuth))
		protected = append(protected, protectedState...)
		for _, path := range protected {
			if overlapsDotsRoot(root, path) {
				return fmt.Errorf("Dots root overlaps an app or credential path")
			}
		}
		request.Install = codexdesktop.InstallOptions{Root: root, App: install.App, SystemAuth: install.SystemAuth,
			CQAccounts: install.CQAccounts, AccountSource: install.AccountSource, Mode: install.Mode}
	}
	if op == "prime" {
		request.Target, request.All = options.Prime.Dot, options.Prime.All
	}
	if op == "order" {
		data, err := json.Marshal(options.Order.Dots)
		if err != nil {
			return err
		}
		request.Target = string(data)
	}
	if op == "broadcast" {
		request.Target = options.Broadcast.Message
	}
	if op == "board" {
		request.Target, request.Clear = strings.TrimPrefix(options.Board.Thread, "codex://threads/"), options.Board.Clear
	}
	native, err := dotsNativeLaunch(op, root, request.Install.Mode)
	if err != nil {
		return err
	}
	baseURL := ""
	if native {
		baseURL, err = runner.baseURL()
		if err != nil {
			return err
		}
	}
	executable, err := runner.executable()
	if err != nil {
		return fmt.Errorf("CQ launcher executable unavailable: %w", err)
	}
	executable, err = filepath.Abs(executable)
	if err != nil {
		return err
	}
	request.Install.Executable, request.Install.BaseURL = executable, baseURL
	controller := codexdesktop.Controller{Root: root, Executable: executable, BaseURL: baseURL, Stdout: stdout, Stderr: stderr}
	if op == "recover" {
		target := desktopRecoveryLink.FindStringSubmatch(options.recoverLink)
		if target == nil || !dotsBoardThread.MatchString(target[1]) {
			return errDesktopRecoveryLink
		}
		status, err := runner.recover(controller, ctx, "remote-control:"+target[2], target[1])
		if err != nil {
			return err
		}
		var message string
		switch status {
		case "refreshed":
			message = "Refreshed the remote chat."
		case "clear":
			message = "No unconfirmed submission found."
		default:
			return errors.New("unexpected desktop recovery status")
		}
		if jsonOutput {
			return json.NewEncoder(stdout).Encode(map[string]string{"status": status})
		}
		_, err = fmt.Fprintln(stdout, message, "No message was resent.")
		return err
	}
	result, runErr := runner.run(ctx, controller, request)
	if result != nil {
		encoder := json.NewEncoder(stdout)
		encoder.SetIndent("", "  ")
		if err := encoder.Encode(result); err != nil {
			return err
		}
	}
	return runErr
}

func canonicalDotsPath(value string) string {
	for current := value; ; current = filepath.Dir(current) {
		if resolved, err := filepath.EvalSymlinks(current); err == nil {
			suffix, _ := filepath.Rel(current, value)
			return filepath.Join(resolved, suffix)
		}
		if filepath.Dir(current) == current {
			return value
		}
	}
}

func dotsContains(parent, child string) bool {
	relative, err := filepath.Rel(parent, child)
	return err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

func overlapsDotsRoot(root, path string) bool {
	root, path = canonicalDotsPath(root), canonicalDotsPath(path)
	return dotsContains(root, path) || dotsContains(path, root)
}
