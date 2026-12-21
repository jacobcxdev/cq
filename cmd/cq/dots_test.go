package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/alecthomas/kong"
	"github.com/jacobcxdev/cq/internal/codexdesktop"
	"github.com/jacobcxdev/cq/internal/proxy"
	"github.com/jacobcxdev/cq/internal/testutil"
)

func TestDotsPreservedStockCLIExitStatus(t *testing.T) {
	for _, test := range []struct {
		name string
		err  error
		want int
	}{
		{"package busy", errors.Join(errors.New("launch"), codexdesktop.ErrDesktopPackageBusy), codexdesktop.DesktopPackageBusyExitCode},
		{"stock", &codexdesktop.CloudStdioExitError{Code: 7}, 7},
		{"wrapped", errors.Join(errors.New("helper"), &codexdesktop.CloudStdioExitError{Code: 42}), 42},
		{"invalid", &codexdesktop.CloudStdioExitError{Code: -1}, 1},
		{"ordinary", errors.New("configuration unavailable"), 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := dotsExitCode(test.err); got != test.want {
				t.Fatalf("exit status = %d, want %d", got, test.want)
			}
		})
	}
}

func TestDotsOrderParsedAndPreservedNamesWithoutLaunch(t *testing.T) {
	var cli CLI
	parser, err := kong.New(&cli, kong.Writers(io.Discard, io.Discard))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := parser.Parse([]string{"codex", "dots", "order", "Pingy", "Null", "Ifrit", "Noelle", "Stack"}); err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	runner := dotsTestRunner(home, func(_ context.Context, _ codexdesktop.Controller, request codexdesktop.Request) (map[string]any, error) {
		if request.Operation != "order" || request.Target != `["Pingy","Null","Ifrit","Noelle","Stack"]` {
			t.Fatalf("order request %#v", request)
		}
		return map[string]any{"saved": true}, nil
	})
	runner.baseURL = func() (string, error) { t.Fatal("ordering required launch configuration"); return "", nil }
	if err := runner.execute(context.Background(), &CodexDotsCmd{Order: CodexDotsOrderCmd{Dots: []string{"Pingy", "Null", "Ifrit", "Noelle", "Stack"}}}, "order", false, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
}

func dotsFixtureApp(home string) string {
	if runtime.GOOS == "windows" {
		return filepath.Join(home, "OpenAI.Codex_26.1120.5083.0_x64__2p2nqsd0c76g0")
	}
	return "/Applications/ChatGPT.app"
}

func dotsFixtureExecutable(home string) string {
	if runtime.GOOS == "windows" {
		return filepath.Join(home, "cq.exe")
	}
	return "/usr/local/bin/cq"
}

func writeDotsFixtureSettings(t *testing.T, root, mode string) {
	t.Helper()
	path := filepath.Join(root, "settings.json")
	if err := os.WriteFile(path, []byte(mode), 0o600); err != nil {
		t.Fatal(err)
	}
	testutil.SetMode(t, path, 0o600)
}

func dotsTestRunner(home string, run func(context.Context, codexdesktop.Controller, codexdesktop.Request) (map[string]any, error)) dotsRunner {
	return dotsRunner{
		home:       func() (string, error) { return home, nil },
		executable: func() (string, error) { return dotsFixtureExecutable(home), nil },
		app: func() (codexdesktop.Settings, string, error) {
			app := dotsFixtureApp(home)
			return codexdesktop.Settings{AppPath: app}, filepath.Join(app, "app", "ChatGPT.exe"), nil
		},
		baseURL: func() (string, error) { return "http://127.0.0.1:19280", nil },
		run:     run,
	}
}

func TestDotsCanonicalisedInstallationRootBeforeNativeModeRead(t *testing.T) {
	home := t.TempDir()
	physical := filepath.Join(home, "physical")
	if err := os.Mkdir(physical, 0o700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(home, "alias")
	if err := os.Symlink(physical, alias); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(alias, "dots")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	writeDotsFixtureSettings(t, root, `{"integration_mode":"native"}`)
	want := canonicalDotsPath(filepath.Join(physical, "dots"))
	runner := dotsTestRunner(home, func(_ context.Context, controller codexdesktop.Controller, request codexdesktop.Request) (map[string]any, error) {
		if controller.Root != want || controller.BaseURL == "" || request.Operation != "start" {
			t.Fatalf("noncanonical native request: %#v %#v", controller, request)
		}
		return nil, nil
	})
	if err := runner.execute(context.Background(), &CodexDotsCmd{Root: root}, "start", false, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
}

func TestDotsLaunchOverridesBaseURLWithoutCodexConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("OPENAI_BASE_URL", "https://example.invalid")
	paths := newProxyConfigFixture(t).paths
	if err := os.MkdirAll(filepath.Dir(paths.ConfigFile), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths.ConfigFile, []byte(`{"port":19321,"local_token":"synthetic"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(home, "dots")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	writeDotsFixtureSettings(t, root, `{"integration_mode":"native"}`)
	for _, operation := range []string{"install", "start", "sync"} {
		runner := dotsTestRunner(home, func(_ context.Context, controller codexdesktop.Controller, request codexdesktop.Request) (map[string]any, error) {
			if controller.BaseURL != "http://127.0.0.1:19321" || request.Install.BaseURL != controller.BaseURL {
				t.Fatalf("CQ proxy override was not forwarded: %#v %#v", controller, request)
			}
			return nil, nil
		})
		runner.baseURL = dotsRunnerWithConfig(func() (*proxy.Config, error) { return proxy.LoadConfigFile(paths.ConfigFile) }).baseURL
		if err := runner.execute(context.Background(), &CodexDotsCmd{Root: root, Install: CodexDotsInstallCmd{App: dotsFixtureApp(home)}}, operation, false, io.Discard, io.Discard); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(filepath.Join(home, ".codex", "config.toml")); !os.IsNotExist(err) {
		t.Fatalf("Codex config was read or created: %v", err)
	}
}

func TestDotsIsolatedLaunchDoesNotRequireProxyConfig(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(home, "dots")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	runner := dotsTestRunner(home, func(_ context.Context, controller codexdesktop.Controller, _ codexdesktop.Request) (map[string]any, error) {
		if controller.BaseURL != "" {
			t.Fatal("isolated launch received native proxy override")
		}
		return nil, nil
	})
	runner.baseURL = func() (string, error) { t.Fatal("isolated launch read proxy config"); return "", nil }
	for _, mode := range []string{`{"integration_mode":"isolated"}`, `{}`} {
		writeDotsFixtureSettings(t, root, mode)
		for _, operation := range []string{"start", "sync"} {
			if err := runner.execute(context.Background(), &CodexDotsCmd{Root: root}, operation, false, io.Discard, io.Discard); err != nil {
				t.Fatal(err)
			}
		}
	}
	err := runner.execute(context.Background(), &CodexDotsCmd{Root: root, Install: CodexDotsInstallCmd{App: dotsFixtureApp(home), Mode: "isolated"}}, "install", false, io.Discard, io.Discard)
	if runtime.GOOS == "windows" {
		if err == nil || !strings.Contains(err.Error(), "Isolated Windows Dots runtime is unavailable") {
			t.Fatalf("isolated install error = %v", err)
		}
	} else if err != nil {
		t.Fatal(err)
	}
}

func TestDotsCommandParsing(t *testing.T) {
	for _, test := range []struct {
		args []string
		want string
	}{
		{[]string{"codex", "dots", "install"}, "codex dots install"},
		{[]string{"codex", "desktop", "install", "--mode", "native"}, "codex desktop install"},
		{[]string{"--json", "codex", "desktop", "status", "--root", "/private/dots"}, "codex desktop status"},
		{[]string{"codex", "dots", "launch"}, "codex dots launch"},
		{[]string{"codex", "dots", "launch", "--root", "/private/dots"}, "codex dots launch"},
		{[]string{"--json", "codex", "dots", "--root", "/private/dots", "status"}, "codex dots status"},
		{[]string{"codex", "dots", "prime", "Secondary"}, "codex dots prime <dot>"},
		{[]string{"codex", "dots", "prime", "--all"}, "codex dots prime"},
		{[]string{"codex", "dots", "sync"}, "codex dots sync"},
		{[]string{"codex", "dots", "broadcast", "Hello, team!"}, "codex dots broadcast <message>"},
		{[]string{"codex", "dots", "board", "codex://threads/01a14c1f-6e3c-7622-b4a3-b279ecb2a822"}, "codex dots board <thread>"},
		{[]string{"codex", "dots", "board"}, "codex dots board"},
		{[]string{"codex", "dots", "board", "--clear"}, "codex dots board"},
	} {
		t.Run(strings.Join(test.args, " "), func(t *testing.T) {
			var cli CLI
			parser, err := kong.New(&cli, kong.Writers(io.Discard, io.Discard))
			if err != nil {
				t.Fatal(err)
			}
			parsed, err := parser.Parse(test.args)
			if err != nil {
				t.Fatal(err)
			}
			if parsed.Command() != test.want {
				t.Fatalf("command %q", parsed.Command())
			}
		})
	}
}

func TestDotsInstallForwardsStructuredArguments(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(home, "private dots")
	var controller codexdesktop.Controller
	var request codexdesktop.Request
	runner := dotsTestRunner(home, func(_ context.Context, c codexdesktop.Controller, r codexdesktop.Request) (map[string]any, error) {
		controller, request = c, r
		return map[string]any{"installed": true}, nil
	})
	options := CodexDotsCmd{Root: root, Install: CodexDotsInstallCmd{App: dotsFixtureApp(home), AccountSource: filepath.Join(home, "account store")}}
	var output strings.Builder
	if err := runner.execute(context.Background(), &options, "install", true, &output, io.Discard); err != nil {
		t.Fatal(err)
	}
	want := codexdesktop.InstallOptions{Root: canonicalDotsPath(root), App: dotsFixtureApp(home), SystemAuth: filepath.Join(home, ".codex", "auth.json"), CQAccounts: filepath.Join(home, ".codex", "accounts"), AccountSource: filepath.Join(home, "account store"), Mode: "native", Executable: dotsFixtureExecutable(home), BaseURL: "http://127.0.0.1:19280"}
	if request.Operation != "install" || !reflect.DeepEqual(request.Install, want) || controller.Root != want.Root || controller.Executable != want.Executable {
		t.Fatalf("controller %#v request %#v", controller, request)
	}
	var value map[string]bool
	if err := json.Unmarshal([]byte(output.String()), &value); err != nil || !value["installed"] {
		t.Fatalf("output %q error %v", output.String(), err)
	}
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Fatalf("CLI extracted a payload or created state: %v", err)
	}
}

func TestDotsInstallModeParsingAndPythonFlagRemoved(t *testing.T) {
	for _, test := range []struct {
		args []string
		want string
	}{
		{[]string{"codex", "dots", "install"}, "native"},
		{[]string{"codex", "dots", "install", "--mode", "isolated"}, "isolated"},
	} {
		var cli CLI
		parser, err := kong.New(&cli, kong.Writers(io.Discard, io.Discard))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := parser.Parse(test.args); err != nil {
			t.Fatal(err)
		}
		if got := cli.Codex.Dots.Install.Mode; got != test.want {
			t.Fatalf("mode %q, want %q", got, test.want)
		}
	}
	var cli CLI
	parser, err := kong.New(&cli, kong.Writers(io.Discard, io.Discard))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := parser.Parse([]string{"codex", "dots", "install", "--python", "/usr/bin/python3"}); err == nil {
		t.Fatal("removed Python flag still accepted")
	}
}

func TestDotsStatusUsesGoControllerWithoutPythonInstallation(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(home, "dots")
	calls := 0
	runner := dotsTestRunner(home, func(_ context.Context, controller codexdesktop.Controller, request codexdesktop.Request) (map[string]any, error) {
		calls++
		if controller.Root != canonicalDotsPath(root) || request.Operation != "status" {
			t.Fatalf("controller %#v request %#v", controller, request)
		}
		return nil, nil
	})
	runner.baseURL = func() (string, error) { t.Fatal("status required launch configuration"); return "", nil }
	if err := runner.execute(context.Background(), &CodexDotsCmd{Root: root}, "status", true, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("controller calls %d", calls)
	}
}

func TestDotsInvalidInstallNeverExecutes(t *testing.T) {
	home := t.TempDir()
	runner := dotsTestRunner(home, func(context.Context, codexdesktop.Controller, codexdesktop.Request) (map[string]any, error) {
		t.Fatal("invalid install executed")
		return nil, nil
	})
	for _, options := range []CodexDotsCmd{
		{Root: filepath.Join(home, "dots"), Install: CodexDotsInstallCmd{Mode: "other", App: "/Applications/ChatGPT.app"}},
		{Root: "relative", Install: CodexDotsInstallCmd{App: "/Applications/ChatGPT.app"}},
		{Root: filepath.Join(home, ".codex", "dots"), Install: CodexDotsInstallCmd{App: "/Applications/ChatGPT.app"}},
		{Root: filepath.Join(home, "dots"), Install: CodexDotsInstallCmd{App: "relative"}},
		{Root: filepath.Join(home, "custom-auth", "dots"), Install: CodexDotsInstallCmd{App: "/Applications/ChatGPT.app", SystemAuth: filepath.Join(home, "custom-auth", "auth.json")}},
	} {
		if err := runner.execute(context.Background(), &options, "install", false, io.Discard, io.Discard); err == nil {
			t.Fatalf("invalid install accepted: %#v", options)
		}
	}
	for _, root := range []string{home, filepath.Dir(home), filepath.Join(home, "Library", "Application Support", "com.openai.codex", "dots"), filepath.Join(home, "Library", "Application Support", "com.openai.chat", "dots"), filepath.Join(home, "Library", "Application Support", "OpenAI", "dots")} {
		if err := runner.execute(context.Background(), &CodexDotsCmd{Root: root, Install: CodexDotsInstallCmd{App: "/Applications/ChatGPT.app"}}, "install", false, io.Discard, io.Discard); err == nil {
			t.Fatalf("protected root accepted: %s", root)
		}
	}
}

func TestDotsEntryHelpDoesNotInstallAndHiddenHelperIsIntercepted(t *testing.T) {
	var output strings.Builder
	handled, err := runCodexDotsEntry([]string{"--json", "codex", "dots", "--help"}, &output, io.Discard)
	if !handled || err != nil {
		t.Fatalf("handled %v error %v", handled, err)
	}
	if !strings.Contains(output.String(), "install") || strings.Contains(output.String(), "python") {
		t.Fatalf("unexpected Dots help: %s", output.String())
	}
	handled, err = runCodexDotsEntry([]string{"codex", "accounts"}, io.Discard, io.Discard)
	if handled || err != nil {
		t.Fatalf("intercepted unrelated command: %v %v", handled, err)
	}
	handled, err = runCodexDotsEntry([]string{"__dots", "native"}, io.Discard, io.Discard)
	if !handled || err == nil {
		t.Fatalf("malformed helper command handled=%v error=%v", handled, err)
	}
}

func TestDotsInvalidActionsNeverExecute(t *testing.T) {
	home := t.TempDir()
	runner := dotsTestRunner(home, func(context.Context, codexdesktop.Controller, codexdesktop.Request) (map[string]any, error) {
		t.Fatal("invalid action executed")
		return nil, nil
	})
	for _, test := range []struct {
		op      string
		options CodexDotsCmd
	}{
		{"prime", CodexDotsCmd{}},
		{"prime", CodexDotsCmd{Prime: CodexDotsPrimeCmd{Dot: "Primary", All: true}}},
		{"broadcast", CodexDotsCmd{Broadcast: CodexDotsBroadcastCmd{Message: ""}}},
		{"broadcast", CodexDotsCmd{Broadcast: CodexDotsBroadcastCmd{Message: " \n"}}},
		{"broadcast", CodexDotsCmd{Broadcast: CodexDotsBroadcastCmd{Message: strings.Repeat("x", 3001)}}},
		{"board", CodexDotsCmd{Board: CodexDotsBoardCmd{Thread: "https://example.com/thread"}}},
		{"board", CodexDotsCmd{Board: CodexDotsBoardCmd{Thread: "../thread"}}},
		{"board", CodexDotsCmd{Board: CodexDotsBoardCmd{Thread: "01a14c1f-6e3c-7622-b4a3-b279ecb2a822", Clear: true}}},
	} {
		test.options.Root = filepath.Join(home, "dots")
		if err := runner.execute(context.Background(), &test.options, test.op, false, io.Discard, io.Discard); err == nil {
			t.Fatalf("invalid %s accepted: %#v", test.op, test.options)
		}
	}
}

func TestDotsActionsForwardExactTargets(t *testing.T) {
	home := t.TempDir()
	message := "--json $(do-not-run) `literal`\nHello, team!"
	for _, test := range []struct {
		op      string
		options CodexDotsCmd
		want    codexdesktop.Request
	}{
		{"broadcast", CodexDotsCmd{Broadcast: CodexDotsBroadcastCmd{Message: message}}, codexdesktop.Request{Operation: "broadcast", Target: message}},
		{"broadcast", CodexDotsCmd{Broadcast: CodexDotsBroadcastCmd{Message: strings.Repeat("🐈", 3000)}}, codexdesktop.Request{Operation: "broadcast", Target: strings.Repeat("🐈", 3000)}},
		{"prime", CodexDotsCmd{Prime: CodexDotsPrimeCmd{Dot: "dot-0123456789abcdef01234567"}}, codexdesktop.Request{Operation: "prime", Target: "dot-0123456789abcdef01234567"}},
		{"prime", CodexDotsCmd{Prime: CodexDotsPrimeCmd{All: true}}, codexdesktop.Request{Operation: "prime", All: true}},
		{"board", CodexDotsCmd{Board: CodexDotsBoardCmd{Thread: "codex://threads/01a14c1f-6e3c-7622-b4a3-b279ecb2a822"}}, codexdesktop.Request{Operation: "board", Target: "01a14c1f-6e3c-7622-b4a3-b279ecb2a822"}},
		{"board", CodexDotsCmd{Board: CodexDotsBoardCmd{Clear: true}}, codexdesktop.Request{Operation: "board", Clear: true}},
	} {
		runner := dotsTestRunner(home, func(_ context.Context, _ codexdesktop.Controller, request codexdesktop.Request) (map[string]any, error) {
			request.Install = codexdesktop.InstallOptions{}
			if !reflect.DeepEqual(request, test.want) {
				t.Fatalf("request %#v, want %#v", request, test.want)
			}
			return nil, nil
		})
		test.options.Root = filepath.Join(home, "dots")
		if err := runner.execute(context.Background(), &test.options, test.op, true, io.Discard, io.Discard); err != nil {
			t.Fatal(err)
		}
	}
}

func TestDotsControllerFailureRetainsStructuredResult(t *testing.T) {
	home := t.TempDir()
	failure := errors.New("synthetic controller failure")
	runner := dotsTestRunner(home, func(context.Context, codexdesktop.Controller, codexdesktop.Request) (map[string]any, error) {
		return map[string]any{"error": "synthetic failure"}, failure
	})
	var output strings.Builder
	if err := runner.execute(context.Background(), &CodexDotsCmd{}, "status", false, &output, io.Discard); !errors.Is(err, failure) {
		t.Fatal(err)
	}
	var value map[string]string
	if err := json.Unmarshal([]byte(output.String()), &value); err != nil || value["error"] != "synthetic failure" {
		t.Fatalf("output %q error %v", output.String(), err)
	}
}

func TestDotsExecutablePreservesInstalledSymlink(t *testing.T) {
	directory := t.TempDir()
	suffix := ""
	if runtime.GOOS == "windows" {
		suffix = ".exe"
	}
	version := filepath.Join(directory, "cq-version"+suffix)
	if err := os.WriteFile(version, []byte("synthetic"), 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(directory, "cq"+suffix)
	if err := os.Symlink(version, link); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", directory)
	got, err := dotsExecutable("cq")
	if err != nil {
		t.Fatal(err)
	}
	if got != link {
		t.Fatalf("executable %q, want installed symlink %q", got, link)
	}
}

func TestDotsPreparationFailureNeverExecutes(t *testing.T) {
	home := t.TempDir()
	failure := errors.New("synthetic preparation failure")
	for _, stage := range []string{"home", "executable", "mode"} {
		runner := dotsTestRunner(home, func(context.Context, codexdesktop.Controller, codexdesktop.Request) (map[string]any, error) {
			t.Fatal("controller ran after preparation failed")
			return nil, nil
		})
		operation := "status"
		if stage == "home" {
			runner.home = func() (string, error) { return "", failure }
		}
		if stage == "executable" {
			runner.executable = func() (string, error) { return "", failure }
		}
		if stage == "mode" {
			operation = "start"
		}
		err := runner.execute(context.Background(), &CodexDotsCmd{Root: filepath.Join(home, "missing")}, operation, false, io.Discard, io.Discard)
		if err == nil || stage != "mode" && !errors.Is(err, failure) {
			t.Fatalf("stage %s error %v", stage, err)
		}
	}
}

func TestDesktopEntrySeparatesRuntimeFromSidebar(t *testing.T) {
	var out strings.Builder
	handled, err := runCodexDotsEntry([]string{"--json", "codex", "desktop", "--help"}, &out, io.Discard)
	if !handled || err != nil || !strings.Contains(out.String(), "cq codex desktop") || !strings.Contains(out.String(), "status") || strings.Contains(out.String(), "broadcast") {
		t.Fatalf("desktop help: %v %v %s", handled, err, out.String())
	}
	if handled, err := runCodexDotsEntry([]string{"codex", "desktop", "broadcast", "test"}, io.Discard, io.Discard); !handled || err == nil {
		t.Fatal("desktop accepted a sidebar command")
	}
	if !strings.Contains(out.String(), "recover") {
		t.Fatal("desktop recovery missing from help")
	}
	if handled, err := runCodexDotsEntry([]string{"codex", "dots", "recover", "test"}, io.Discard, io.Discard); !handled || err == nil {
		t.Fatal("recovery must be a desktop command only")
	}
}

func TestDesktopRecoverOneRemoteChat(t *testing.T) {
	const thread = "01a14c1f-6e3c-7622-b4a3-b279ecb2a822"
	const link = "codex://threads/" + thread + "?hostId=remote-control%3Aenv_test"
	home := t.TempDir()
	root := filepath.Join(home, "runtime")
	for _, test := range []struct{ link, flag, status, want string }{
		{link, "--json", "refreshed", `{"status":"refreshed"}`},
		{strings.Replace(link, "%3A", ":", 1), "--json=false", "clear", "No unconfirmed submission found. No message was resent."},
	} {
		var cli CLI
		parser, err := kong.New(&cli, kong.Writers(io.Discard, io.Discard))
		if err != nil {
			t.Fatal(err)
		}
		parsed, err := parser.Parse([]string{"codex", "desktop", "--root", root, "recover", test.link, test.flag})
		if err != nil {
			t.Fatal(err)
		}
		calls := 0
		runner := dotsTestRunner(home, nil)
		runner.recover = func(c codexdesktop.Controller, _ context.Context, host, id string) (string, error) {
			calls++
			if c.Root != canonicalDotsPath(root) || host != "remote-control:env_test" || id != thread {
				t.Fatal("wrong recovery target")
			}
			return test.status, nil
		}
		var out strings.Builder
		if err := runner.execute(t.Context(), cli.Codex.Desktop.options(), strings.TrimPrefix(parsed.Command(), "codex desktop "), cli.JSON, &out, io.Discard); err != nil {
			t.Fatal(err)
		}
		if calls != 1 || strings.TrimSpace(out.String()) != test.want {
			t.Fatalf("recovery calls = %d, output = %q", calls, out.String())
		}
	}
}

func TestDesktopRecoverRejectsAmbiguousTargets(t *testing.T) {
	const base = "codex://threads/01a14c1f-6e3c-7622-b4a3-b279ecb2a822"
	const host = "hostId=remote-control%3Aenv_test"
	const link = base + "?" + host
	home := t.TempDir()
	runner := dotsTestRunner(home, nil)
	runner.recover = func(codexdesktop.Controller, context.Context, string, string) (string, error) {
		t.Fatal("controller must not run")
		return "", nil
	}
	for _, bad := range []string{base, base + "?hostId=local", link + "&" + host, link + "#extra", link + "&secret=test", strings.Replace(link, "%3A", "%253A", 1), strings.Replace(link, "threads/", "threads/../", 1)} {
		var desktop CodexDesktopCmd
		desktop.Root, desktop.Recover.Thread = filepath.Join(home, "runtime"), bad
		if err := runner.execute(t.Context(), desktop.options(), "recover", false, io.Discard, io.Discard); !errors.Is(err, errDesktopRecoveryLink) {
			t.Fatal("expected a redacted link error")
		}
	}
	if _, err := runCodexDotsEntry([]string{"codex", "desktop", "recover", link, link}, io.Discard, io.Discard); !errors.Is(err, errDesktopRecoveryLink) {
		t.Fatal("expected a redacted argument error")
	}
}
