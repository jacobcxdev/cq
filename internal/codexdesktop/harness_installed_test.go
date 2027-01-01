package codexdesktop

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/jacobcxdev/cq/internal/fsutil"
	"github.com/jacobcxdev/cq/internal/harness"
	"github.com/jacobcxdev/cq/internal/httputil"
)

// This opt-in contract test runs the installed native app-server with an empty
// home, fixture capabilities and a synthetic loopback provider. It never reads
// account credentials, invokes a real model or changes the installed app.
func TestHarnessInstalledChatCapabilityIsolation(t *testing.T) {
	t.Run("native-controls", func(t *testing.T) { runHarnessInstalledChatCapabilityIsolation(t, false, false, nil) })
	t.Run("bridge-policy", func(t *testing.T) { runHarnessInstalledChatCapabilityIsolation(t, true, false, nil) })
	t.Run("selective-policy", func(t *testing.T) { runHarnessInstalledChatCapabilityIsolation(t, true, true, nil) })
}

type harnessInstalledGoalScenario struct {
	budget   *int64
	mutation string
}

func TestHarnessInstalledGoalContinuationHold(t *testing.T) {
	budget := int64(1000)
	for _, scenario := range []struct {
		name   string
		budget *int64
	}{{"budgeted", &budget}, {"unbudgeted", nil}} {
		t.Run(scenario.name, func(t *testing.T) {
			runHarnessInstalledChatCapabilityIsolation(t, true, false, &harnessInstalledGoalScenario{budget: scenario.budget})
		})
	}
}

func TestHarnessInstalledGoalUserMutations(t *testing.T) {
	for _, mutation := range []string{"pause", "clear", "complete", "objective"} {
		t.Run(mutation, func(t *testing.T) {
			budget := int64(1000)
			runHarnessInstalledChatCapabilityIsolation(t, true, false, &harnessInstalledGoalScenario{budget: &budget, mutation: mutation})
		})
	}
}

func TestHarnessInstalledInactiveMCPOverrides(t *testing.T) {
	if os.Getenv("CQ_DOTS_HARNESS_INSTALLED_ACCEPTANCE") != "1" || runtime.GOOS != "darwin" {
		t.Skip("requires opt-in installed macOS acceptance")
	}
	client := os.Getenv("CQ_DOTS_HARNESS_INSTALLED_CODEX")
	if !filepath.IsAbs(client) {
		t.Fatal("CQ_DOTS_HARNESS_INSTALLED_CODEX must name the native executable")
	}
	root := t.TempDir()
	env := []string{"PATH=/usr/bin:/bin:/usr/sbin:/sbin", "NO_PROXY=127.0.0.1,localhost", "CI=1"}
	for key, name := range map[string]string{"HOME": "home", "CODEX_HOME": "codex", "XDG_CONFIG_HOME": "config", "XDG_CACHE_HOME": "cache", "XDG_DATA_HOME": "data", "TMPDIR": "tmp"} {
		path := filepath.Join(root, name)
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
		env = append(env, key+"="+path)
	}
	config := "cli_auth_credentials_store = \"file\"\n[mcp_servers.live]\ncommand = \"/usr/bin/false\"\n[mcp_servers.disabled]\ncommand = \"/usr/bin/false\"\nenabled = false\n"
	if err := os.WriteFile(filepath.Join(root, "codex", "config.toml"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	inventory := harness.Inventory{Capabilities: []harness.Capability{
		{Kind: harness.MCPKind, ID: "live", NativeID: "live", Enabled: true, Available: true},
		{Kind: harness.MCPKind, ID: "disabled", NativeID: "disabled", Available: true},
		{Kind: harness.MCPKind, ID: "inactive", NativeID: "inactive"},
	}}
	plan := cloudHarnessCompileProfile(harness.Effective{Changes: harness.Changes{Default: harness.Disabled}}, inventory, nil, nil)
	args := []string{"app-server", "--stdio", "--strict-config"}
	for key, value := range plan.config {
		if strings.HasPrefix(key, "mcp_servers.") {
			args = append(args, "-c", key+"="+string(value))
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, "/usr/bin/sandbox-exec", append([]string{"-p", "(version 1) (allow default) (deny network*)", client}, args...)...)
	command.Dir, command.Env = root, env
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("native SDK rejected inactive-MCP profile: %v\n%s", err, output)
	}
}

func runHarnessInstalledChatCapabilityIsolation(t *testing.T, bridgeEnabled, selective bool, goalScenario *harnessInstalledGoalScenario) {
	goalProbe := goalScenario != nil
	if os.Getenv("CQ_DOTS_HARNESS_INSTALLED_ACCEPTANCE") != "1" {
		t.Skip("set CQ_DOTS_HARNESS_INSTALLED_ACCEPTANCE=1 for isolated installed acceptance")
	}
	if runtime.GOOS != "darwin" {
		t.Skip("installed harness acceptance requires the macOS loopback sandbox")
	}
	client := os.Getenv("CQ_DOTS_HARNESS_INSTALLED_CODEX")
	if !filepath.IsAbs(client) {
		t.Fatal("CQ_DOTS_HARNESS_INSTALLED_CODEX must name the absolute native Codex executable")
	}
	clientBytes, err := os.ReadFile(client)
	if err != nil {
		t.Fatal("read installed native executable")
	}
	if len(clientBytes) < 4 || string(clientBytes[:2]) == "#!" {
		t.Fatal("installed acceptance requires the native executable rather than its shell wrapper")
	}
	identity := sha256.Sum256(clientBytes)
	clientBytes = nil
	t.Cleanup(func() {
		after, err := os.ReadFile(client)
		if err != nil || sha256.Sum256(after) != identity {
			t.Error("installed executable changed during harness acceptance")
		}
	})
	root, err := os.MkdirTemp("/private/tmp", "cq-dots-harness-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	for _, name := range []string{"home", "codex", "work", "minimal-work", "dependency-work", "tmp", "cache", "config", "data"} {
		if err := os.Mkdir(filepath.Join(root, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	write := func(name, contents string) {
		t.Helper()
		name = filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(name), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("codex/skills/probe-skill/SKILL.md", "---\nname: probe-skill\ndescription: CQ_HARNESS_SKILL_MARKER\n---\nSynthetic standalone skill.\n")
	write("market/plugins/probe-plugin/skills/plugin-skill/SKILL.md", "---\nname: plugin-skill\ndescription: CQ_HARNESS_PLUGIN_SKILL_MARKER\n---\nSynthetic plugin skill.\n")
	mcp := map[string]any{"command": os.Args[0], "args": []string{"harness-mcp-fixture"}, "env": map[string]string{"CQ_HARNESS_INSTALLED_MCP_HELPER": "1"}}
	manifest, _ := json.Marshal(map[string]any{"name": "probe-plugin", "version": "1.0.0", "description": "Synthetic capability plugin", "skills": "./skills/", "mcpServers": map[string]any{"pluginprobe": mcp}})
	write("market/plugins/probe-plugin/.codex-plugin/plugin.json", string(manifest))
	write("market/.claude-plugin/marketplace.json", `{"name":"cq-harness-market","owner":{"name":"CQ"},"plugins":[{"name":"probe-plugin","source":"./plugins/probe-plugin","description":"Synthetic plugin"}]}`)
	if selective {
		write("codex/skills/design-skill/SKILL.md", "---\nname: design-skill\ndescription: CQ_HARNESS_DESIGN_SKILL_MARKER\n---\nSynthetic design skill.\n")
		write("codex/skills/bundle-dependent/SKILL.md", "---\nname: bundle-dependent\ndescription: CQ_HARNESS_DEPENDENCY_SKILL_MARKER\n---\nSynthetic skill requiring a plugin MCP.\n")
		write("codex/skills/bundle-dependent/agents/openai.yaml", "dependencies:\n  tools:\n    - type: \"mcp\"\n      value: \"pluginprobe\"\n      description: \"Synthetic plugin MCP\"\n")
		write("codex/skills/curate-harness/SKILL.md", "---\nname: curate-harness\ndescription: CQ_HARNESS_CURATION_SKILL_MARKER\n---\nSynthetic curation entrypoint.\n")
		write("market/plugins/design-plugin/skills/design-plugin-skill/SKILL.md", "---\nname: design-plugin-skill\ndescription: CQ_HARNESS_DESIGN_PLUGIN_SKILL_MARKER\n---\nSynthetic design plugin skill.\n")
		manifest, _ := json.Marshal(map[string]any{"name": "design-plugin", "version": "1.0.0", "description": "Synthetic design plugin", "skills": "./skills/", "mcpServers": map[string]any{"designplugin": mcp}})
		write("market/plugins/design-plugin/.codex-plugin/plugin.json", string(manifest))
		write("market/.claude-plugin/marketplace.json", `{"name":"cq-harness-market","owner":{"name":"CQ"},"plugins":[{"name":"probe-plugin","source":"./plugins/probe-plugin","description":"Synthetic research plugin"},{"name":"design-plugin","source":"./plugins/design-plugin","description":"Synthetic design plugin"}]}`)
	}
	observed := make(chan harnessInstalledObservation, 32)
	var spawnIssued atomic.Bool
	var firstGoalGate, nextGoalGate atomic.Bool
	firstGoalGate.Store(goalProbe)
	firstGoalReached, nextGoalReached := make(chan struct{}, 1), make(chan struct{}, 1)
	firstGoalRelease, nextGoalRelease := make(chan struct{}), make(chan struct{})
	releaseFirstGoal := sync.OnceFunc(func() { close(firstGoalRelease) })
	releaseNextGoal := sync.OnceFunc(func() { close(nextGoalRelease) })
	t.Cleanup(releaseFirstGoal)
	t.Cleanup(releaseNextGoal)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/responses" {
			t.Error("unexpected synthetic provider route")
			http.Error(w, "unexpected route", http.StatusBadRequest)
			return
		}
		body, err := httputil.ReadBody(r.Body)
		if err != nil {
			t.Error("read synthetic request")
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		var request struct {
			Model string                        `json:"model"`
			Input []json.RawMessage             `json:"input"`
			Tools []struct{ Name, Type string } `json:"tools"`
		}
		if json.Unmarshal(body, &request) != nil {
			t.Error("decode synthetic request")
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		observation := harnessInstalledObservation{Model: request.Model, InputItems: len(request.Input), RequestBytes: len(body)}
		observation.Identity = map[string]string{}
		for _, header := range []string{"Session_id", "X-Session-Id", "X-Client-Request-Id"} {
			if value := r.Header.Get(header); value != "" {
				observation.Identity["header."+header] = value
			}
		}
		var turnMetadata map[string]any
		if json.Unmarshal([]byte(r.Header.Get("X-Codex-Turn-Metadata")), &turnMetadata) == nil {
			harnessInstalledIdentityFields("header.X-Codex-Turn-Metadata", turnMetadata, observation.Identity)
		}
		var bodyFields map[string]any
		if json.Unmarshal(body, &bodyFields) == nil {
			harnessInstalledIdentityFields("body", bodyFields, observation.Identity)
			if reasoning, ok := bodyFields["reasoning"].(map[string]any); ok {
				observation.ReasoningEffort, _ = reasoning["effort"].(string)
			}
		}
		for _, tool := range request.Tools {
			name := tool.Name
			if name == "" {
				name = tool.Type
			}
			observation.Tools = append(observation.Tools, name)
		}
		for _, item := range request.Input {
			text := string(item)
			observation.SkillCatalogueItems += strings.Count(text, "probe-skill/SKILL.md")
			observation.PluginCatalogueItems += strings.Count(text, "skills/plugin-skill/SKILL.md")
			observation.FirstUser = observation.FirstUser || strings.Contains(text, "CQ_HARNESS_FIRST_USER")
			observation.FirstReply = observation.FirstReply || strings.Contains(text, "CQ_HARNESS_REPLY")
			if observation.Markers == nil {
				observation.Markers = make(map[string]int)
			}
			for name, marker := range map[string]string{"research": "probe-skill/SKILL.md", "research-plugin": "skills/plugin-skill/SKILL.md", "design": "design-skill/SKILL.md", "design-plugin": "skills/design-plugin-skill/SKILL.md", "curation": "curate-harness/SKILL.md", "developer": "CQ_HARNESS_DEVELOPER_MARKER", "dependency": "bundle-dependent/SKILL.md"} {
				observation.Markers[name] += strings.Count(text, marker)
			}
		}
		observed <- observation
		if goalProbe && strings.Contains(string(body), "CQ_HARNESS_GOAL_HOLD") && firstGoalGate.CompareAndSwap(true, false) {
			firstGoalReached <- struct{}{}
			<-firstGoalRelease
		} else if goalProbe && nextGoalGate.CompareAndSwap(true, false) {
			nextGoalReached <- struct{}{}
			<-nextGoalRelease
		}
		item := map[string]any{"id": "probe_message", "type": "message", "role": "assistant", "status": "completed", "content": []map[string]any{{"type": "output_text", "text": "CQ_HARNESS_REPLY", "annotations": []any{}}}}
		if strings.Contains(string(body), "CQ_HARNESS_SPAWN_PARENT") && spawnIssued.CompareAndSwap(false, true) {
			arguments, _ := json.Marshal(map[string]any{"message": "CQ_HARNESS_CHILD_IDENTITY", "fork_context": false})
			item = map[string]any{"id": "probe_spawn", "type": "function_call", "namespace": "multi_agent_v1", "name": "spawn_agent", "arguments": string(arguments), "call_id": "probe_spawn_call", "status": "completed"}
		}
		response := map[string]any{"id": "probe_response", "object": "response", "status": "completed", "output": []any{item}, "usage": map[string]int{"input_tokens": 32, "output_tokens": 1, "total_tokens": 33}}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, event := range []any{
			map[string]any{"type": "response.created", "response": map[string]any{"id": "probe_response", "object": "response", "status": "in_progress", "output": []any{}}},
			map[string]any{"type": "response.output_item.done", "output_index": 0, "item": item},
			map[string]any{"type": "response.completed", "response": response},
		} {
			data, _ := json.Marshal(event)
			_, _ = fmt.Fprintf(w, "data: %s\n\n", data)
		}
	}))
	defer func() {
		releaseFirstGoal()
		releaseNextGoal()
		upstream.Close()
	}()
	configText := fmt.Sprintf(`model = "glm-5.3"
model_provider = "cq_harness"
approval_policy = "never"
sandbox_mode = "read-only"
cli_auth_credentials_store = "file"
check_for_update_on_startup = false
[analytics]
enabled = false
[features]
plugins = true
enable_request_compression = false
[model_providers.cq_harness]
name = "Synthetic harness fixture"
base_url = %q
wire_api = "responses"
requires_openai_auth = false
supports_websockets = false
request_max_retries = 0
stream_max_retries = 0
[mcp_servers.probe]
command = %q
args = ["harness-mcp-fixture"]
startup_timeout_sec = 5
[mcp_servers.probe.env]
CQ_HARNESS_INSTALLED_MCP_HELPER = "1"
`, upstream.URL, os.Args[0])
	if selective {
		configText += fmt.Sprintf(`
[apps.%s]
enabled = false
[mcp_servers.design]
command = %q
args = ["harness-mcp-fixture"]
startup_timeout_sec = 5
[mcp_servers.design.env]
CQ_HARNESS_INSTALLED_MCP_HELPER = "1"
`, cloudHarnessSearchApp, os.Args[0])
	}
	if goalProbe {
		configText = strings.Replace(configText, "[features]\n", "[features]\ngoals = true\n", 1)
	}
	write("codex/config.toml", configText)
	profile := `(version 1) (allow default) (deny network*) (deny file-write*) (allow network-outbound (remote ip "localhost:*")) (allow file-write* (literal "/dev/null")) (allow file-write* (subpath ` + fmt.Sprintf("%q", root) + `))`
	timeout := 45 * time.Second
	if selective {
		timeout = 120 * time.Second
	} else if goalProbe {
		timeout = 90 * time.Second
	}
	ctx, cancel := context.WithTimeout(t.Context(), timeout)
	defer cancel()
	command := exec.CommandContext(ctx, "/usr/bin/sandbox-exec", "-p", profile, client, "app-server", "--stdio", "--strict-config")
	command.Dir = filepath.Join(root, "work")
	command.Env = []string{"PATH=/usr/bin:/bin:/usr/sbin:/sbin:/opt/homebrew/bin", "LANG=C", "LC_ALL=C", "TERM=dumb", "NO_COLOR=1", "CI=1", "SHELL=/bin/zsh", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "NO_PROXY=127.0.0.1,localhost"}
	for name, directory := range map[string]string{"HOME": "home", "CODEX_HOME": "codex", "TMPDIR": "tmp", "XDG_CACHE_HOME": "cache", "XDG_CONFIG_HOME": "config", "XDG_DATA_HOME": "data"} {
		command.Env = append(command.Env, name+"="+filepath.Join(root, directory))
	}
	policyPath := filepath.Join(root, "config", "cq", "harness.json")
	var fullInventory func(context.Context, string) (harness.Inventory, error)
	if selective {
		// Reuse NativeInventory's production protocol reader with an executable
		// wrapper that removes the test runner's environment and enforces the
		// same fixture HOME and egress sandbox as the native chat process.
		quote := func(value string) string { return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'" }
		script := "#!/bin/sh\nexec /usr/bin/env -i"
		for _, value := range command.Env {
			script += " " + quote(value)
		}
		script += " /usr/bin/sandbox-exec -p " + quote(profile) + " " + quote(client) + " \"$@\"\n"
		write("native-inventory", script)
		inventoryPath := filepath.Join(root, "native-inventory")
		if err := os.Chmod(inventoryPath, 0o700); err != nil {
			t.Fatal(err)
		}
		fullInventory = func(ctx context.Context, cwd string) (harness.Inventory, error) {
			return (harness.NativeInventory{Executable: inventoryPath}).Snapshot(ctx, cwd)
		}
	}
	input, err := command.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	output, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	command.Stderr = io.Discard
	if err := command.Start(); err != nil {
		t.Fatal("start installed native harness")
	}
	finish := func() {
		_ = input.Close()
		if err := command.Wait(); err != nil {
			t.Errorf("installed native harness exited unsuccessfully: %v", err)
		}
	}
	policy := harness.Policy{Version: 1, Enabled: true, Projects: map[string]harness.Profile{command.Dir: harness.Full}}
	var policyMu, nativeMu sync.Mutex
	var nativeRequests []cloudMessage
	receipts := harness.Receipts{FS: fsutil.OSFileSystem{}, Dir: filepath.Join(root, "config", "cq", "state", "harness")}
	if bridgeEnabled {
		nativeInput, nativeOutput := input, output
		bridgeInput, clientInput := io.Pipe()
		clientOutput, bridgeOutput := io.Pipe()
		finished := make(chan error, 1)
		deps := cloudStdioDependencies{
			environment: command.Env, now: time.Now, statusInterval: 25 * time.Millisecond,
			harnessReceipts: receipts,
			readRoots:       func(string, string) ([]byte, error) { return nil, os.ErrNotExist },
			event: func(value map[string]any) {
				if value["harness_profile"] != nil {
					t.Logf("bridge-policy-event: profile=%v source=%v state=%v", value["harness_profile"], value["source"], value["state"])
				}
			},
			readHarnessPolicy: func() (harness.Policy, error) {
				policyMu.Lock()
				defer policyMu.Unlock()
				return policy, nil
			},
			launch: func(context.Context, string, []string, []string, io.Writer) (*cloudLocal, error) {
				return &cloudLocal{
					input: cloudTestWriter{write: func(raw []byte) (int, error) {
						var request cloudMessage
						if json.Unmarshal(raw, &request) != nil {
							return 0, errors.New("invalid native fixture request")
						}
						if request.method() == "thread/resume" || request.method() == "thread/unsubscribe" || request.method() == "thread/settings/update" {
							params := cloudHarnessObject(request["params"])
							t.Logf("bridge-native-control: method=%s chat=%s model=%s config=%s", request.method(), cloudThreadID(request["params"]), cloudHarnessModel(params), params["config"])
						}
						nativeMu.Lock()
						nativeRequests = append(nativeRequests, request)
						nativeMu.Unlock()
						return nativeInput.Write(raw)
					}},
					output: nativeOutput, wait: command.Wait,
					stop: func() { _ = nativeInput.Close(); _ = command.Process.Kill(); _ = nativeOutput.Close() },
				}, nil
			},
			stock: func(context.Context, string, []string, []string, io.Reader, io.Writer, io.Writer) error {
				return errors.New("installed harness fixture unexpectedly bypassed the bridge")
			},
			dial: func(context.Context, Account) (cloudSocket, int, error) {
				t.Error("installed harness fixture attempted external cloud socket access")
				return nil, 0, errors.New("external cloud sockets forbidden")
			},
			http: cloudTestHTTP(func(*http.Request) (*http.Response, error) {
				t.Error("installed harness fixture attempted external cloud HTTP access")
				return nil, errors.New("external cloud HTTP forbidden")
			}),
		}
		if selective {
			deps.readHarnessContextPolicy = func(cwd string) (harness.Policy, error) {
				return harness.LoadForContext(fsutil.OSFileSystem{}, policyPath, cwd)
			}
			deps.nativeHarnessInventory = fullInventory
		}
		go func() {
			defer func() {
				if recover() != nil {
					finished <- errors.New("installed harness fixture panicked")
				}
				_ = bridgeOutput.Close()
			}()
			finished <- runCloudStdio(ctx, &Settings{AppPath: "/synthetic/fixture.app", RuntimeRoot: root}, nil,
				[]string{"app-server", "-c", cloudAppMarker + "true"}, bridgeInput, bridgeOutput, io.Discard, deps)
		}()
		input, output = clientInput, clientOutput
		finish = func() {
			_ = clientInput.Close()
			select {
			case err := <-finished:
				if err != nil {
					t.Errorf("installed harness bridge failed: %v", err)
				}
			case <-time.After(6 * time.Second):
				t.Error("installed harness bridge did not stop")
			}
			_ = bridgeInput.Close()
			_ = clientOutput.Close()
		}
	}
	defer func() { finish() }()
	rpc := harnessInstalledRPC{t: t, encoder: json.NewEncoder(input), decoder: json.NewDecoder(output)}
	rpc.call("initialize", map[string]any{"clientInfo": map[string]string{"name": "cq-harness-installed-acceptance", "version": "1"}, "capabilities": map[string]bool{"experimentalApi": true}})
	_ = rpc.encoder.Encode(map[string]string{"method": "initialized"})
	rpc.call("marketplace/add", map[string]string{"source": filepath.Join(root, "market")})
	rpc.call("plugin/install", map[string]string{"marketplacePath": filepath.Join(root, "market/.claude-plugin/marketplace.json"), "pluginName": "probe-plugin"})
	if selective {
		rpc.call("plugin/install", map[string]string{"marketplacePath": filepath.Join(root, "market/.claude-plugin/marketplace.json"), "pluginName": "design-plugin"})
	}
	if !bridgeEnabled {
		native := cloudHarnessObject(rpc.call("config/read", map[string]any{"cwd": command.Dir, "includeLayers": true}))
		logBaseline := func(label string, raw json.RawMessage) {
			config := cloudHarnessObject(raw)
			servers := cloudHarnessObject(config["mcp_servers"])
			probe := cloudHarnessObject(servers["probe"])
			t.Logf("native-baseline %s: skills.include_instructions=%s features.plugins=%s mcp.probe.present=%t mcp.probe.enabled=%s", label,
				cloudHarnessObject(config["skills"])["include_instructions"], cloudHarnessObject(config["features"])["plugins"], servers["probe"] != nil, probe["enabled"])
		}
		logBaseline("merged", native["config"])
		origins := cloudHarnessObject(native["origins"])
		for _, key := range []string{"skills.include_instructions", "features.plugins", "mcp_servers.probe.enabled", "skills", "features", "mcp_servers"} {
			t.Logf("native-baseline-origin %s=%s", key, origins[key])
		}
		var layers []cloudMessage
		_ = json.Unmarshal(native["layers"], &layers)
		for index, layer := range layers {
			t.Logf("native-baseline-layer-%d: name=%s version=%s", index, layer["name"], layer["version"])
			logBaseline(fmt.Sprintf("layer-%d", index), layer["config"])
		}
	}
	start := func(config map[string]any) string {
		t.Helper()
		result := rpc.call("thread/start", map[string]any{"cwd": command.Dir, "model": "glm-5.3", "modelProvider": "cq_harness", "config": config})
		var started struct {
			Thread struct{ ID, SessionID string }
		}
		if json.Unmarshal(result, &started) != nil || started.Thread.ID == "" {
			t.Fatal("decode installed thread ID")
		}
		t.Logf("native-start-identity: chat=%s tree-session=%s", started.Thread.ID, started.Thread.SessionID)
		return started.Thread.ID
	}
	turn := func(label, threadID, text string, extra map[string]any) harnessInstalledObservation {
		t.Helper()
		params := map[string]any{"threadId": threadID, "input": []map[string]string{{"type": "text", "text": text}}}
		for key, value := range extra {
			params[key] = value
		}
		rpc.call("turn/start", params)
		for {
			message := rpc.next()
			if message.Method == "turn/completed" && cloudThreadID(message.Params) == threadID {
				break
			}
		}
		select {
		case observation := <-observed:
			if observation.Identity["body.client_metadata.thread_id"] != threadID {
				t.Fatal("native request metadata identified a different chat")
			}
			t.Logf("%s: model=%s tools=%d standalone-schema=%t plugin-schema=%t mcp-resources=%t tool-search=%t skill-items=%d plugin-items=%d first-user=%t first-reply=%t input-items=%d bytes=%d", label, observation.Model, len(observation.Tools), slices.Contains(observation.Tools, "mcp__probe"), slices.Contains(observation.Tools, "mcp__pluginprobe"), slices.Contains(observation.Tools, "list_mcp_resources"), slices.Contains(observation.Tools, "tool_search"), observation.SkillCatalogueItems, observation.PluginCatalogueItems, observation.FirstUser, observation.FirstReply, observation.InputItems, observation.RequestBytes)
			identity, _ := json.Marshal(observation.Identity)
			t.Logf("%s identity: chat=%s fields=%s", label, threadID, identity)
			return observation
		default:
			t.Fatal("installed turn produced no synthetic provider request")
			return harnessInstalledObservation{}
		}
	}
	assertTools := func(observation harnessInstalledObservation, standalone, plugin bool) {
		t.Helper()
		if slices.Contains(observation.Tools, "list_mcp_resources") != (standalone || plugin) {
			t.Fatal("native MCP resource exposure did not match this chat's configuration")
		}
		// Native GPT models defer namespace schemas through tool_search. Their
		// resource tools still distinguish a full MCP assembly from minimal.
		if !strings.HasPrefix(observation.Model, "glm-") && slices.Contains(observation.Tools, "tool_search") {
			return
		}
		if slices.Contains(observation.Tools, "mcp__probe") != standalone || slices.Contains(observation.Tools, "mcp__pluginprobe") != plugin {
			t.Fatal("native capability set did not match this chat's configuration")
		}
	}
	if selective {
		const researchPlugin = "probe-plugin@cq-harness-market"
		const designPlugin = "design-plugin@cq-harness-market"
		const researchSkill = "user:probe-skill"
		const designSkill = "user:design-skill"
		const researchOwnedSkill = "plugin:" + researchPlugin + ":probe-plugin:plugin-skill"
		const designOwnedSkill = "plugin:" + designPlugin + ":design-plugin:design-plugin-skill"
		fsys := fsutil.OSFileSystem{}
		researchDefinition := harness.Definition{Changes: harness.Changes{
			Plugins: map[string]harness.Decision{researchPlugin: harness.Enabled}, MCP: map[string]harness.Decision{"probe": harness.Enabled}, Skills: map[string]harness.Decision{researchSkill: harness.Enabled, researchOwnedSkill: harness.Enabled},
		}}
		userPolicy := harness.Policy{Version: 2, Enabled: true,
			Global: harness.Scope{
				All:    harness.Binding{Changes: harness.Changes{Plugins: map[string]harness.Decision{designPlugin: harness.Disabled}, MCP: map[string]harness.Decision{"design": harness.Disabled}, Skills: map[string]harness.Decision{designSkill: harness.Disabled, designOwnedSkill: harness.Disabled, "user:curate-harness": harness.Enabled}}},
				Models: map[string]harness.Binding{"glm-*": {Changes: harness.Changes{Plugins: map[string]harness.Decision{researchPlugin: harness.Disabled}, MCP: map[string]harness.Decision{"probe": harness.Disabled, "design": harness.Disabled}, Skills: map[string]harness.Decision{researchSkill: harness.Disabled, researchOwnedSkill: harness.Disabled}}}},
			},
		}
		if err := harness.Save(fsys, policyPath, userPolicy); err != nil {
			t.Fatal(err)
		}
		// Exercise the curation CLI against the same isolated policy and native
		// instance, rather than qualifying only direct policy writes.
		cli := filepath.Join(root, "cq")
		build := exec.CommandContext(ctx, "go", "build", "-o", cli, "./cmd/cq")
		build.Dir = filepath.Join("..", "..")
		if output, err := build.CombinedOutput(); err != nil {
			t.Fatalf("build isolated curation CLI: %v\n%s", err, output)
		}
		runCLI := func(args ...string) ([]byte, error) {
			t.Helper()
			arguments := append([]string{"-p", profile, cli, "codex", "harness"}, args...)
			cmd := exec.CommandContext(ctx, "/usr/bin/sandbox-exec", arguments...)
			cmd.Dir, cmd.Env = command.Dir, command.Env
			return cmd.CombinedOutput()
		}
		researchJSON, err := json.Marshal(researchDefinition)
		if err != nil {
			t.Fatal(err)
		}
		write("research.json", string(researchJSON))
		if output, err := runCLI("profile", "save", "research", "--file", filepath.Join(root, "research.json")); err != nil {
			t.Fatalf("save isolated curation profile: %v\n%s", err, output)
		}
		beforeInvalid, err := os.ReadFile(policyPath)
		if err != nil {
			t.Fatal(err)
		}
		write("invalid-profile.json", `{"unknown_field":true}`)
		if _, err := runCLI("profile", "save", "invalid", "--file", filepath.Join(root, "invalid-profile.json")); err == nil {
			t.Fatal("curation CLI accepted an invalid profile")
		}
		afterInvalid, err := os.ReadFile(policyPath)
		if err != nil || string(beforeInvalid) != string(afterInvalid) {
			t.Fatal("invalid profile changed the isolated policy")
		}
		workspacePath := filepath.Join(command.Dir, ".cq", "harness.json")
		if output, err := runCLI("bind", "research", "--scope", "project", "--project", command.Dir, "--json"); err != nil {
			t.Fatalf("bind isolated curation profile: %v\n%s", err, output)
		}
		var inventoryBaseline []string
		checkInventory := func(label string) {
			t.Helper()
			inventory, err := fullInventory(ctx, command.Dir)
			if err != nil {
				t.Fatalf("isolated full native inventory: %v", err)
			}
			want := map[string]bool{"plugin:" + researchPlugin: false, "plugin:" + designPlugin: false, "mcp:probe": false, "mcp:design": false, "skill:" + researchSkill: false, "skill:" + designSkill: false, "skill:" + researchOwnedSkill: false, "skill:" + designOwnedSkill: false, "skill:user:curate-harness": false}
			var current []string
			for _, capability := range inventory.Capabilities {
				key := string(capability.Kind) + ":" + capability.ID
				current = append(current, fmt.Sprintf("%s enabled=%t available=%t", key, capability.Enabled, capability.Available))
				t.Logf("selective full inventory row: key=%s owner=%s native=%s enabled=%t available=%t", key, capability.PluginID, capability.NativeID, capability.Enabled, capability.Available)
				if _, ok := want[key]; ok {
					if !capability.Enabled || !capability.Available {
						t.Fatalf("full inventory lost enabled fixture %s", key)
					}
					want[key] = true
				}
				if capability.Kind == harness.PluginKind && (capability.ID == researchPlugin || capability.ID == designPlugin) {
					raw, _ := json.Marshal(capability)
					var metadata struct {
						MCPServers []string `json:"mcp_servers"`
					}
					_ = json.Unmarshal(raw, &metadata)
					server := "pluginprobe"
					if capability.ID == designPlugin {
						server = "designplugin"
					}
					if !slices.Equal(metadata.MCPServers, []string{server}) {
						t.Fatalf("native plugin bundle ownership missing for %s", capability.ID)
					}
				}
			}
			for key, found := range want {
				if !found {
					t.Fatalf("full native inventory omitted fixture %s", key)
				}
			}
			slices.Sort(current)
			if inventoryBaseline == nil {
				inventoryBaseline = current
			} else if !slices.Equal(inventoryBaseline, current) {
				t.Fatal("chat filtering changed the complete native inventory")
			}
			t.Logf("selective inventory %s: fixture-capabilities=%d full-rows=%d issues=%v", label, len(want), len(inventory.Capabilities), inventory.Issues)
		}
		checkInventory("before-curation")
		startSelective := func(model, cwd string) string {
			t.Helper()
			result := rpc.call("thread/start", map[string]any{"cwd": cwd, "model": model, "modelProvider": "cq_harness", "developerInstructions": "CQ_HARNESS_DEVELOPER_MARKER", "config": map[string]any{"model_reasoning_effort": "low"}})
			var started struct{ Thread struct{ ID string } }
			if json.Unmarshal(result, &started) != nil || started.Thread.ID == "" {
				t.Fatal("decode selective native chat ID")
			}
			return started.Thread.ID
		}
		assertSelective := func(label string, observation harnessInstalledObservation, probe, design, pluginProbe, pluginDesign bool) {
			t.Helper()
			if observation.Markers["developer"] == 0 || observation.ReasoningEffort != "low" {
				t.Fatalf("selective reload lost original instructions/reasoning: marker=%d effort=%q", observation.Markers["developer"], observation.ReasoningEffort)
			}
			if slices.Contains(observation.Tools, "list_mcp_resources") != (probe || design || pluginProbe || pluginDesign) {
				t.Fatal("selective native MCP resources did not match the chosen subset")
			}
			if strings.HasPrefix(observation.Model, "glm-") {
				for namespace, wanted := range map[string]bool{"mcp__probe": probe, "mcp__design": design, "mcp__pluginprobe": pluginProbe, "mcp__designplugin": pluginDesign} {
					if slices.Contains(observation.Tools, namespace) != wanted {
						t.Fatalf("selective namespace %s did not match wanted=%t", namespace, wanted)
					}
				}
			}
			t.Logf("selective %s: tools=%v catalogue-markers=%v effort=%s", label, observation.Tools, observation.Markers, observation.ReasoningEffort)
		}
		assertFreshSkills := func(observation harnessInstalledObservation, research, design, pluginResearch, pluginDesign bool) {
			t.Helper()
			for name, wanted := range map[string]bool{"research": research, "design": design, "research-plugin": pluginResearch, "design-plugin": pluginDesign, "curation": true} {
				if (observation.Markers[name] > 0) != wanted {
					t.Fatalf("first-turn skill %s did not match wanted=%t: %v", name, wanted, observation.Markers)
				}
			}
		}
		assertAppsGate := func(chatID string, wanted bool) {
			t.Helper()
			var result struct {
				Data []struct {
					Name    string
					Enabled bool
				}
			}
			if json.Unmarshal(rpc.call("experimentalFeature/list", map[string]any{"threadId": chatID, "limit": 1000}), &result) != nil {
				t.Fatal("native Apps feature response was invalid")
			}
			for _, feature := range result.Data {
				if feature.Name == "apps" {
					if feature.Enabled != wanted {
						t.Fatalf("native Apps gate=%t, want %t", feature.Enabled, wanted)
					}
					return
				}
			}
			t.Fatal("native Apps gate was absent")
		}
		outside := startSelective("gpt-5.5", filepath.Join(root, "minimal-work"))
		outsideFirst := turn("selective-global-all-model-design-denials", outside, "Synthetic global design denials", nil)
		assertSelective("global-gpt", outsideFirst, true, false, true, false)
		assertFreshSkills(outsideFirst, true, false, true, false)
		outsideGLM := startSelective("glm-5.3", filepath.Join(root, "minimal-work"))
		outsideRestricted := turn("selective-global-glm-restriction", outsideGLM, "Synthetic global model restriction", nil)
		assertSelective("global-glm", outsideRestricted, false, false, false, false)
		assertFreshSkills(outsideRestricted, false, false, false, false)
		chat := startSelective("glm-5.3", command.Dir)
		first := turn("selective-project-added-research", chat, "CQ_HARNESS_FIRST_USER", nil)
		assertSelective("project-research", first, true, false, true, false)
		assertFreshSkills(first, true, false, true, false)
		sibling := startSelective("glm-5.3", command.Dir)
		siblingFirst := turn("selective-project-sibling", sibling, "Synthetic selective sibling", nil)
		assertSelective("project-sibling", siblingFirst, true, false, true, false)
		updateTask := func(scope harness.Scope) {
			t.Helper()
			if _, err := harness.Update(fsys, policyPath, func(policy *harness.Policy) error {
				policy.Tasks = map[string]harness.Scope{chat: scope}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
		task := harness.Scope{All: harness.Binding{Changes: harness.Changes{MCP: map[string]harness.Decision{"design": harness.Enabled}}}}
		updateTask(task)
		allOverride := turn("selective-task-all-beats-global-glm", chat, "Synthetic narrower all-model override", nil)
		assertSelective("task-all", allOverride, true, true, true, false)
		if !allOverride.FirstUser || !allOverride.FirstReply {
			t.Fatal("selective task reload lost original history")
		}
		task.Models = map[string]harness.Binding{"glm-*": {Changes: harness.Changes{MCP: map[string]harness.Decision{"probe": harness.Disabled}, Skills: map[string]harness.Decision{researchSkill: harness.Disabled}}}}
		updateTask(task)
		modelDelta := turn("selective-task-model-delta", chat, "Synthetic chat model delta", nil)
		assertSelective("task-glm-delta", modelDelta, false, true, true, false)
		if modelDelta.Markers["research"] != allOverride.Markers["research"] || modelDelta.Markers["research-plugin"] <= allOverride.Markers["research-plugin"] {
			t.Fatal("native standalone skill suppression did not keep the selected plugin-owned skill")
		}
		deltaReceipt, err := receipts.Load(chat)
		if err != nil || deltaReceipt.Fingerprint == "" || deltaReceipt.State != "applied" || len(deltaReceipt.Issues) != 0 || len(deltaReceipt.Unsupported) != 0 {
			t.Fatal("verified selective plugin bundles did not produce a complete application receipt")
		}
		gpt := turn("selective-model-change-restored-subset", chat, "Synthetic selective model change", map[string]any{"model": "gpt-5.5"})
		assertSelective("task-gpt", gpt, true, true, true, false)
		gptReceipt, err := receipts.Load(chat)
		if err != nil || gptReceipt.Fingerprint == deltaReceipt.Fingerprint || gptReceipt.Model != "gpt-5.5" || gpt.Markers["research"] <= modelDelta.Markers["research"] {
			t.Fatal("model change did not restore the subset and change its fingerprint")
		}
		back := turn("selective-model-return-restored-delta", chat, "Synthetic selective model return", map[string]any{"model": "glm-5.3"})
		assertSelective("task-glm-return", back, false, true, true, false)
		backReceipt, err := receipts.Load(chat)
		if err != nil || backReceipt.Fingerprint != deltaReceipt.Fingerprint || backReceipt.Model != "glm-5.3" {
			t.Fatal("model return did not restore the original selective fingerprint")
		}
		if back.Markers["research"] != gpt.Markers["research"] {
			t.Fatal("returning to GLM reattached a denied standalone skill")
		}
		siblingAfter := turn("selective-sibling-isolation", sibling, "Synthetic sibling after task override", nil)
		assertSelective("sibling-unchanged", siblingAfter, true, false, true, false)
		if siblingAfter.Markers["research"] != siblingFirst.Markers["research"] || siblingAfter.Markers["design"] != 0 {
			t.Fatal("chat override changed its sibling's skill catalogue")
		}
		nativeMu.Lock()
		beforeWorkspace := slices.Clone(nativeRequests)
		nativeMu.Unlock()
		for _, request := range beforeWorkspace {
			if (request.method() == "thread/resume" || request.method() == "thread/unsubscribe") && cloudThreadID(request["params"]) != chat {
				t.Fatal("task-only changes reloaded a sibling")
			}
		}
		if _, err := harness.UpdateWorkspace(fsys, workspacePath, func(policy *harness.WorkspacePolicy) error {
			policy.Rules.All.Changes.Skills = map[string]harness.Decision{designSkill: harness.Enabled}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		fileChanged := turn("selective-workspace-edit-before-next-turn", chat, "Synthetic workspace file change", nil)
		assertSelective("workspace-edit", fileChanged, false, true, true, false)
		fileReceipt, err := receipts.Load(chat)
		if err != nil || fileReceipt.Fingerprint == backReceipt.Fingerprint {
			t.Fatal("workspace edit did not change the applied fingerprint")
		}
		if fileChanged.Markers["design"] <= back.Markers["design"] || fileChanged.Markers["research"] != back.Markers["research"] || !fileChanged.FirstUser || !fileChanged.FirstReply {
			t.Fatal("workspace edit was not applied at the idle boundary with history intact")
		}
		workspaceSibling := turn("selective-workspace-edit-applied-to-matching-sibling", sibling, "Synthetic shared workspace update", nil)
		assertSelective("workspace-sibling", workspaceSibling, true, false, true, false)
		if workspaceSibling.Markers["design"] <= siblingAfter.Markers["design"] {
			t.Fatal("workspace policy did not reach its other matching chat")
		}
		updateTask(harness.Scope{All: harness.Binding{Profiles: []string{"full"}}})
		restored := turn("selective-full-restored-original-inventory", chat, "Synthetic full baseline restore", nil)
		assertSelective("restored-full", restored, true, true, true, true)
		for _, marker := range []string{"research", "design", "research-plugin", "design-plugin", "curation"} {
			if restored.Markers[marker] <= fileChanged.Markers[marker] {
				t.Fatalf("full restore omitted baseline skill %s", marker)
			}
		}
		checkInventory("after-filtered-chats")
		nativeMu.Lock()
		requests := slices.Clone(nativeRequests)
		nativeMu.Unlock()
		resumes, workspaceSiblingResumes := 0, 0
		for _, request := range requests {
			if request.method() == "thread/resume" || request.method() == "thread/unsubscribe" {
				id := cloudThreadID(request["params"])
				if id != chat && id != sibling {
					t.Fatal("workspace policy reloaded a chat outside its directory")
				}
				if request.method() == "thread/resume" {
					if id == chat {
						resumes++
					} else {
						workspaceSiblingResumes++
					}
				}
			}
		}
		if resumes < 6 {
			t.Fatalf("selective fingerprint changes did not reload the same chat: %d", resumes)
		}
		if _, err := harness.Update(fsys, policyPath, func(policy *harness.Policy) error {
			policy.Workspaces = map[string]harness.Scope{filepath.Join(root, "dependency-work"): {All: harness.Binding{Changes: harness.Changes{Reset: true, Default: harness.Disabled, Skills: map[string]harness.Decision{"user:bundle-dependent": harness.Enabled}}}}}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		dependentChat := startSelective("glm-5.3", filepath.Join(root, "dependency-work"))
		dependent := turn("selective-skill-enabled-owning-plugin", dependentChat, "Synthetic bundled MCP dependency", nil)
		assertSelective("dependency-owner", dependent, false, false, true, false)
		if dependent.Markers["dependency"] == 0 {
			t.Fatal("selected dependent skill was absent from native catalogue")
		}
		assertFreshSkills(dependent, false, false, false, false)
		dependencyReceipt, err := receipts.Load(dependentChat)
		if err != nil || dependencyReceipt.State != "applied" || len(dependencyReceipt.Issues) != 0 || len(dependencyReceipt.Unsupported) != 0 {
			t.Fatal("native dependency closure was not completely applied")
		}
		assertAppsGate(outsideGLM, true)
		if _, err := harness.Update(fsys, policyPath, func(policy *harness.Policy) error {
			policy.Tasks[outsideGLM] = harness.Scope{All: harness.Binding{Changes: harness.Changes{Reset: true, Default: harness.Disabled, Skills: map[string]harness.Decision{"user:bundle-dependent": harness.Enabled}}}}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		lateDependency := turn("selective-skill-reenabled-excluded-plugin", outsideGLM, "Synthetic late bundled MCP dependency", nil)
		assertSelective("late-dependency-owner", lateDependency, false, false, true, false)
		if lateDependency.Markers["dependency"] <= outsideRestricted.Markers["dependency"] {
			t.Fatal("late dependency selection did not attach the selected skill")
		}
		lateReceipt, err := receipts.Load(outsideGLM)
		// Search is disabled by the native baseline in this fixture. Reset disables
		// the other unowned Apps, and the feature transition witnesses the rebuild.
		assertAppsGate(outsideGLM, false)
		if err != nil || lateReceipt.State != "applied" || len(lateReceipt.Issues) != 0 || len(lateReceipt.Unsupported) != 0 {
			t.Fatalf("Apps transition did not attest the late skill configuration: %#v, %v", lateReceipt, err)
		}
		emptyChat := startSelective("glm-5.3", filepath.Join(root, "minimal-work"))
		if _, err := harness.Update(fsys, policyPath, func(policy *harness.Policy) error {
			policy.Tasks[emptyChat] = harness.Scope{All: harness.Binding{Changes: harness.Changes{Reset: true, Default: harness.Disabled, Skills: map[string]harness.Decision{"user:bundle-dependent": harness.Enabled}}}}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		assertAppsGate(emptyChat, true)
		emptyFirst := turn("selective-empty-chat-kept-subscription", emptyChat, "CQ_HARNESS_FIRST_USER", nil)
		assertSelective("empty-chat-plugin-settings", emptyFirst, false, false, true, false)
		if emptyFirst.Markers["dependency"] != 0 {
			t.Fatal("empty chat claimed to apply a skill configuration before reload")
		}
		emptyDependency := turn("selective-empty-chat-enabled-plugin", emptyChat, "Synthetic empty chat dependency", nil)
		assertSelective("empty-chat-dependency-owner", emptyDependency, false, false, true, false)
		if !emptyDependency.FirstUser || !emptyDependency.FirstReply || emptyDependency.Markers["dependency"] == 0 {
			t.Fatal("deferred empty-chat reload lost its first turn or dependent skill")
		}
		emptyReceipt, err := receipts.Load(emptyChat)
		assertAppsGate(emptyChat, false)
		if err != nil || emptyReceipt.State != "applied" || len(emptyReceipt.Issues) != 0 || len(emptyReceipt.Unsupported) != 0 {
			t.Fatalf("Apps transition did not attest the deferred skill configuration: %#v, %v", emptyReceipt, err)
		}
		t.Logf("selective installed accepted: same-chat-reloads=%d task-sibling-reloads=0 workspace-sibling-reloads=%d outsider-reloads=0 plugin-MCP-dependency=verified custom-receipt=applied external-cloud-requests=0", resumes, workspaceSiblingResumes)
		return
	}
	if bridgeEnabled && !goalProbe {
		startAt := func(model, cwd string) string {
			t.Helper()
			result := rpc.call("thread/start", map[string]any{"cwd": cwd, "model": model, "modelProvider": "cq_harness"})
			var started struct{ Thread struct{ ID string } }
			if json.Unmarshal(result, &started) != nil || started.Thread.ID == "" {
				t.Fatal("decode bridge-managed thread ID")
			}
			return started.Thread.ID
		}
		setChat := func(id string, profile harness.Profile) {
			policyMu.Lock()
			policy = harness.Policy{Version: 1, Enabled: true, Projects: map[string]harness.Profile{command.Dir: harness.Full}, Chats: map[string]harness.Profile{id: profile}}
			policyMu.Unlock()
		}
		assertHistory := func(observation harnessInstalledObservation) {
			t.Helper()
			if !observation.FirstUser || !observation.FirstReply {
				t.Fatal("bridge reload lost the original user or assistant marker")
			}
		}
		full := start(nil)
		first := turn("bridge-project-full", full, "CQ_HARNESS_FIRST_USER", nil)
		assertTools(first, true, true)
		if first.SkillCatalogueItems != 1 || first.PluginCatalogueItems != 1 {
			t.Fatal("project full policy omitted native skill catalogues")
		}
		sibling := start(nil)
		mini := startAt("glm-5.3", filepath.Join(root, "minimal-work"))
		miniFirst := turn("bridge-default-glm-minimal", mini, "Synthetic default minimal turn", nil)
		assertTools(miniFirst, false, false)
		if miniFirst.SkillCatalogueItems != 0 || miniFirst.PluginCatalogueItems != 0 {
			t.Fatal("bridge did not suppress new GLM skill catalogues")
		}
		otherModel := startAt("gpt-5.5", filepath.Join(root, "minimal-work"))
		assertTools(turn("bridge-non-glm-full", otherModel, "Synthetic other model turn", nil), true, true)
		setChat(full, harness.Minimal)
		minimal := turn("bridge-chat-override-minimal", full, "Synthetic chat minimal override", nil)
		assertTools(minimal, false, false)
		assertHistory(minimal)
		if minimal.SkillCatalogueItems != first.SkillCatalogueItems || minimal.PluginCatalogueItems != first.PluginCatalogueItems {
			t.Fatal("bridge minimal reload added another skill catalogue")
		}
		modelReturn := turn("bridge-model-return-full", full, "Synthetic model return turn", map[string]any{"model": "gpt-5.5"})
		assertTools(modelReturn, true, true)
		assertHistory(modelReturn)
		if modelReturn.Model != "gpt-5.5" {
			t.Fatal("bridge did not preserve the requested non-GLM model")
		}
		modelBack := turn("bridge-model-back-minimal", full, "Synthetic GLM return turn", map[string]any{"model": "glm-5.3"})
		assertTools(modelBack, false, false)
		assertHistory(modelBack)
		setChat(full, harness.Full)
		restored := turn("bridge-chat-override-full", full, "Synthetic chat full override", nil)
		if receipt, err := receipts.Load(full); err == nil {
			t.Logf("bridge-final-receipt: profile=%s source=%s state=%s", receipt.Profile, receipt.Source, receipt.State)
		}
		assertTools(restored, true, true)
		assertHistory(restored)
		assertTools(turn("bridge-full-sibling-still-full", sibling, "Synthetic full sibling turn", nil), true, true)
		assertTools(turn("bridge-minimal-sibling-still-minimal", mini, "Synthetic minimal sibling turn", nil), false, false)
		receipt, err := receipts.Load(full)
		if err != nil || receipt.ChatID != full || receipt.Mode != "full" || receipt.Profile != harness.Full || receipt.Source != "chat" || receipt.State != "applied" {
			t.Fatal("bridge did not record the installed chat profile")
		}
		nativeMu.Lock()
		requests := slices.Clone(nativeRequests)
		nativeMu.Unlock()
		var unsubscribes, resumes int
		for _, request := range requests {
			if request.method() != "thread/unsubscribe" && request.method() != "thread/resume" {
				continue
			}
			if cloudThreadID(request["params"]) != full {
				t.Fatal("bridge reloaded a sibling chat")
			}
			if request.method() == "thread/unsubscribe" {
				unsubscribes++
			} else {
				resumes++
			}
		}
		if unsubscribes != 4 || resumes != 4 {
			t.Fatalf("bridge profile changes did not use four same-ID reloads: unsubscribes=%d resumes=%d", unsubscribes, resumes)
		}
		t.Logf("bridge policy accepted: same-chat-reloads=%d sibling-reloads=0 receipt=full/chat/applied external-cloud-requests=0", resumes)
		setChat(full, harness.Minimal)
		beforeRestart := turn("bridge-minimal-before-process-exit", full, "Synthetic final minimal turn", nil)
		assertTools(beforeRestart, false, false)
		assertHistory(beforeRestart)
		closeBridge := finish
		finish = func() {}
		closeBridge()
		restarted := exec.CommandContext(ctx, "/usr/bin/sandbox-exec", "-p", profile, client, "app-server", "--stdio", "--strict-config")
		restarted.Env, restarted.Dir, restarted.Stderr = command.Env, command.Dir, io.Discard
		restartedInput, err := restarted.StdinPipe()
		if err != nil {
			t.Fatal("open restarted native input")
		}
		restartedOutput, err := restarted.StdoutPipe()
		if err != nil {
			t.Fatal("open restarted native output")
		}
		if err := restarted.Start(); err != nil {
			t.Fatal("restart isolated native app-server")
		}
		finish = func() {
			_ = restartedInput.Close()
			if err := restarted.Wait(); err != nil {
				t.Errorf("restarted native app-server failed: %v", err)
			}
		}
		rpc = harnessInstalledRPC{t: t, encoder: json.NewEncoder(restartedInput), decoder: json.NewDecoder(restartedOutput)}
		rpc.call("initialize", map[string]any{"clientInfo": map[string]string{"name": "cq-harness-stock-restart-acceptance", "version": "1"}, "capabilities": map[string]bool{"experimentalApi": true}})
		_ = rpc.encoder.Encode(map[string]string{"method": "initialized"})
		resumedRaw := rpc.call("thread/resume", map[string]string{"threadId": full})
		var resumed struct{ Thread struct{ ID string } }
		if json.Unmarshal(resumedRaw, &resumed) != nil || resumed.Thread.ID != full {
			t.Fatal("stock native restart changed the synthetic chat ID")
		}
		afterRestart := turn("stock-process-restart-without-cq-overrides", full, "Synthetic stock restart turn", nil)
		assertTools(afterRestart, true, true)
		assertHistory(afterRestart)
		t.Log("native lifecycle accepted: same-chat stock restart restored normal global capabilities without CQ or config overrides")
		return
	}
	minimal := map[string]any{"skills.include_instructions": false, "features.plugins": false, "mcp_servers.probe.enabled": false}
	full := start(nil)
	first := turn("full-first", full, "CQ_HARNESS_FIRST_USER", nil)
	assertTools(first, true, true)
	if first.SkillCatalogueItems != 1 || first.PluginCatalogueItems != 1 {
		t.Fatal("full chat omitted fixture skill catalogues")
	}
	if goalProbe {
		type goalState struct {
			ThreadID        string `json:"threadId"`
			Objective       string `json:"objective"`
			Status          string `json:"status"`
			CreatedAt       int64  `json:"createdAt"`
			UpdatedAt       int64  `json:"updatedAt"`
			TokensUsed      int64  `json:"tokensUsed"`
			TimeUsedSeconds int64  `json:"timeUsedSeconds"`
			TokenBudget     *int64 `json:"tokenBudget"`
		}
		decodeGoal := func(raw json.RawMessage) goalState {
			t.Helper()
			var response struct {
				Goal goalState `json:"goal"`
			}
			if err := json.Unmarshal(raw, &response); err != nil || response.Goal.Objective == "" {
				t.Fatalf("decode isolated native goal: %v", err)
			}
			return response.Goal
		}
		goal := func() goalState {
			return decodeGoal(rpc.call("thread/goal/get", map[string]string{"threadId": full}))
		}
		sameBudget := func(first, second *int64) bool {
			return first == nil && second == nil || first != nil && second != nil && *first == *second
		}
		active := decodeGoal(rpc.call("thread/goal/set", map[string]any{"threadId": full, "objective": "CQ_HARNESS_GOAL_HOLD Synthetic continuation qualification", "tokenBudget": goalScenario.budget, "origin": "user"}))
		if active.Status != "active" || !sameBudget(active.TokenBudget, goalScenario.budget) {
			t.Fatal("synthetic goal did not start with its requested budget")
		}
		select {
		case <-firstGoalReached:
		case <-ctx.Done():
			t.Fatal("first automatic goal turn did not reach the isolated provider")
		}
		assertTools(<-observed, true, true)
		// Native external mutations flush whole seconds of active goal usage.
		// Let this turn accrue usage so pausing emits its attributed accounting
		// notification as well as the explicit paused snapshot.
		accountingBoundary := time.Now().Add(1200 * time.Millisecond)
		for time.Now().Before(accountingBoundary) {
			rpc.call("thread/read", map[string]any{"threadId": full, "includeTurns": false})
			time.Sleep(10 * time.Millisecond)
		}
		policyMu.Lock()
		policy = harness.Policy{Version: 1, Enabled: true, Projects: map[string]harness.Profile{command.Dir: harness.Full}, Chats: map[string]harness.Profile{full: harness.Minimal}}
		policyMu.Unlock()
		deadline := time.Now().Add(10 * time.Second)
		for {
			receipt, err := receipts.Load(full)
			if err == nil && receipt.GoalHold != nil && receipt.GoalHold.UpdatedAt > 0 {
				break
			}
			if time.Now().After(deadline) {
				nativeMu.Lock()
				var methods []string
				for _, request := range nativeRequests {
					if cloudThreadID(request["params"]) == full {
						methods = append(methods, request.method()+":"+cloudHarnessString(cloudHarnessObject(request["params"]), "status"))
					}
				}
				nativeMu.Unlock()
				current := goal()
				t.Fatalf("CQ did not verify running-goal hold: marker=%#v receipt=%s goal-status=%s same-thread=%t same-objective=%t same-created=%t same-budget=%t methods=%v err=%v", receipt.GoalHold, receipt.State, current.Status, current.ThreadID == active.ThreadID, current.Objective == active.Objective, current.CreatedAt == active.CreatedAt, sameBudget(active.TokenBudget, current.TokenBudget), methods, err)
			}
			// The fixture's client output is an unbuffered pipe. Drain native
			// notifications so CQ can receive its private verification replies.
			rpc.call("thread/read", map[string]any{"threadId": full, "includeTurns": false})
			time.Sleep(10 * time.Millisecond)
		}
		paused := goal()
		if paused.Status != "paused" || paused.Objective != active.Objective || paused.CreatedAt != active.CreatedAt || !sameBudget(paused.TokenBudget, active.TokenBudget) {
			t.Fatal("CQ hold changed the synthetic goal's intent, identity or budget")
		}
		if paused.TimeUsedSeconds <= active.TimeUsedSeconds {
			t.Fatal("hold did not flush active native goal accounting")
		}
		var current struct {
			Thread struct{ Status struct{ Type string } }
		}
		if err := json.Unmarshal(rpc.call("thread/read", map[string]any{"threadId": full, "includeTurns": false}), &current); err != nil || current.Thread.Status.Type != "active" {
			t.Fatalf("CQ hold interrupted the running turn: status=%s err=%v", current.Thread.Status.Type, err)
		}
		if goalScenario.mutation != "" {
			params := map[string]any{"threadId": full, "origin": "user"}
			method := "thread/goal/set"
			switch goalScenario.mutation {
			case "clear":
				method = "thread/goal/clear"
			case "pause":
				params["status"] = "paused"
			case "complete":
				params["status"] = "complete"
			case "objective":
				params["objective"] = "Synthetic user-edited goal"
			}
			rpc.call(method, params)
		} else {
			nextGoalGate.Store(true)
		}
		releaseFirstGoal()
		for {
			message := rpc.next()
			if message.Method == "turn/completed" && cloudThreadID(message.Params) == full {
				break
			}
		}
		// Allow a cold native resume (up to 30 seconds) before checking
		// the resulting continuation or persisted receipt.
		const applicationTimeout = 40 * time.Second
		reached := false
		deadline = time.Now().Add(applicationTimeout)
		for goalScenario.mutation == "" && !reached {
			if time.Now().After(deadline) {
				t.Fatal("CQ did not resume the accounted goal after applying the chat policy")
			}
			select {
			case <-nextGoalReached:
				reached = true
			case <-ctx.Done():
				t.Fatal("CQ did not resume the goal after applying the chat policy")
			default:
				rpc.call("thread/read", map[string]any{"threadId": full, "includeTurns": false})
				time.Sleep(10 * time.Millisecond)
			}
		}
		if reached {
			continuation := <-observed
			assertTools(continuation, false, false)
			if continuation.Identity["body.client_metadata.thread_id"] != full {
				t.Fatal("automatic continuation changed chat identity")
			}
		}
		deadline = time.Now().Add(applicationTimeout)
		for {
			receipt, err := receipts.Load(full)
			if err == nil && receipt.GoalHold == nil && receipt.Profile == harness.Minimal && receipt.Source == "chat" && (receipt.State == "applied" || receipt.State == "partial") {
				if receipt.State == "partial" && len(receipt.Issues) == 0 && len(receipt.Unsupported) == 0 {
					t.Fatal("partial application omitted its explicit issue")
				}
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("CQ did not clear its hold after application: receipt=%#v err=%v", receipt, err)
			}
			rpc.call("thread/read", map[string]any{"threadId": full, "includeTurns": false})
			time.Sleep(10 * time.Millisecond)
		}
		if goalScenario.mutation != "" {
			var response struct{ Goal *goalState }
			if err := json.Unmarshal(rpc.call("thread/goal/get", map[string]string{"threadId": full}), &response); err != nil {
				t.Fatal(err)
			}
			if goalScenario.mutation == "clear" {
				if response.Goal != nil {
					t.Fatal("CQ restored a cleared goal")
				}
			} else {
				wantStatus, wantObjective := "paused", active.Objective
				if goalScenario.mutation == "complete" {
					wantStatus = "complete"
				}
				if goalScenario.mutation == "objective" {
					wantObjective = "Synthetic user-edited goal"
				}
				if response.Goal == nil || response.Goal.Status != wantStatus || response.Goal.Objective != wantObjective || response.Goal.CreatedAt != active.CreatedAt || !sameBudget(response.Goal.TokenBudget, active.TokenBudget) {
					t.Fatal("CQ overwrote the user goal mutation")
				}
			}
			select {
			case <-observed:
				t.Fatal("user goal mutation unexpectedly continued automatically")
			default:
			}
			t.Logf("user goal mutation preserved after policy application: %s", goalScenario.mutation)
			return
		}
		restored := goal()
		if restored.Status != "active" || restored.Objective != active.Objective || restored.CreatedAt != active.CreatedAt || !sameBudget(restored.TokenBudget, active.TokenBudget) {
			t.Fatal("CQ restoration changed the synthetic goal's intent, identity or budget")
		}
		// Native pause freezes accounting after the hold. The goal's original
		// budget is retained, but the held turn's usage is not counted by native.
		if restored.TokensUsed < paused.TokensUsed || restored.TimeUsedSeconds < paused.TimeUsedSeconds {
			t.Fatal("CQ hold reset native goal accounting")
		}
		nativeMu.Lock()
		requests := slices.Clone(nativeRequests)
		nativeMu.Unlock()
		var pauses, activations, unsubscribes, resumes int
		for _, request := range requests {
			if cloudThreadID(request["params"]) != full {
				continue
			}
			switch request.method() {
			case "thread/goal/set":
				switch cloudHarnessString(cloudHarnessObject(request["params"]), "status") {
				case "paused":
					pauses++
				case "active":
					activations++
				}
			case "thread/unsubscribe":
				unsubscribes++
			case "thread/resume":
				resumes++
			}
		}
		if pauses == 0 || activations == 0 || unsubscribes == 0 || resumes == 0 {
			t.Fatalf("CQ omitted a hold or reload step: pause=%d activate=%d unsubscribe=%d resume=%d", pauses, activations, unsubscribes, resumes)
		}
		rpc.call("thread/goal/clear", map[string]any{"threadId": full, "origin": "automatic"})
		releaseNextGoal()
		for {
			message := rpc.next()
			if message.Method == "turn/completed" && cloudThreadID(message.Params) == full {
				break
			}
		}
		t.Logf("bridge goal hold accepted: chat policy applied before automatic continuation; pause=%d activate=%d unsubscribe=%d resume=%d tokens=%d/%d time=%d/%d", pauses, activations, unsubscribes, resumes, paused.TokensUsed, restored.TokensUsed, paused.TimeUsedSeconds, restored.TimeUsedSeconds)
		return
	}
	sibling := start(nil)
	mini := start(minimal)
	miniFirst := turn("minimal-new", mini, "Synthetic minimal turn", nil)
	assertTools(miniFirst, false, false)
	if miniFirst.SkillCatalogueItems != 0 || miniFirst.PluginCatalogueItems != 0 {
		t.Fatal("minimal chat retained a fixture skill catalogue")
	}
	rpc.call("thread/settings/update", map[string]any{"threadId": full, "disabledPluginIds": []string{"probe-plugin@cq-harness-market"}})
	assertTools(turn("loaded-plugin-disabled", full, "Synthetic plugin disable turn", nil), true, false)
	assertTools(turn("loaded-plugin-restored", full, "Synthetic plugin restore turn", map[string]any{"disabledPluginIds": []string{}}), true, true)
	rpc.call("thread/resume", map[string]any{"threadId": full, "config": minimal})
	beforeReload := turn("loaded-resume-kept-config", full, "Synthetic loaded resume turn", nil)
	assertTools(beforeReload, true, true)
	result := rpc.call("thread/unsubscribe", map[string]string{"threadId": full})
	var unsubscribed struct{ Status string }
	if json.Unmarshal(result, &unsubscribed) != nil || unsubscribed.Status != "unsubscribed" {
		t.Fatal("native sole-subscriber chat did not unsubscribe")
	}
	result = rpc.call("thread/resume", map[string]any{"threadId": full, "config": minimal})
	var resumed struct{ Thread struct{ ID string } }
	if json.Unmarshal(result, &resumed) != nil || resumed.Thread.ID != full {
		t.Fatal("native reconfiguration changed the chat ID")
	}
	reconfigured := turn("unsubscribed-resume-minimal", full, "Synthetic reconfigured turn", nil)
	assertTools(reconfigured, false, false)
	if !reconfigured.FirstUser || !reconfigured.FirstReply || reconfigured.SkillCatalogueItems != beforeReload.SkillCatalogueItems || reconfigured.PluginCatalogueItems != beforeReload.PluginCatalogueItems {
		t.Fatal("native reconfiguration lost history or added another skill catalogue")
	}
	assertTools(turn("full-sibling-still-full", sibling, "Synthetic full sibling turn", nil), true, true)
	assertTools(turn("minimal-sibling-still-minimal", mini, "Synthetic minimal sibling turn", nil), false, false)
	rpc.call("thread/unsubscribe", map[string]string{"threadId": full})
	rpc.call("thread/resume", map[string]any{"threadId": full, "config": map[string]any{"skills.include_instructions": true, "features.plugins": true, "mcp_servers.probe.enabled": true}})
	explicitFull := turn("same-model-explicit-full-restore", full, "Synthetic explicit full restore", nil)
	assertTools(explicitFull, true, true)
	if !explicitFull.FirstUser || !explicitFull.FirstReply {
		t.Fatal("explicit same-model full restore lost original history")
	}
	rpc.call("thread/unsubscribe", map[string]string{"threadId": full})
	rpc.call("thread/resume", map[string]any{"threadId": full, "config": minimal})
	assertTools(turn("same-model-minimal-restored", full, "Synthetic minimal restore", nil), false, false)
	changed := turn("minimal-model-switch", full, "Synthetic model switch turn", map[string]any{"model": "gpt-5.5"})
	assertTools(changed, false, false)
	if changed.Model != "gpt-5.5" || !changed.FirstUser || !changed.FirstReply {
		t.Fatal("native model switch changed history or capability isolation")
	}
	following := turn("model-switch-persisted", full, "Synthetic following turn", nil)
	assertTools(following, false, false)
	if following.Model != changed.Model {
		t.Fatal("native model switch did not persist for the following turn")
	}
	forkResult := rpc.call("thread/fork", map[string]any{"threadId": full, "model": "glm-5.3"})
	var forked struct {
		Thread struct{ ID, SessionID string }
	}
	if json.Unmarshal(forkResult, &forked) != nil || forked.Thread.ID == "" || forked.Thread.ID == full {
		t.Fatal("native fork did not create a distinct synthetic chat ID")
	}
	forkObservation := turn("native-fork-identity", forked.Thread.ID, "Synthetic fork identity turn", nil)
	if !forkObservation.FirstUser || !forkObservation.FirstReply {
		t.Fatal("native synthetic fork lost its inherited history")
	}
	t.Logf("native-fork-tree-identity: parent-chat=%s fork-chat=%s fork-tree-session=%s", full, forked.Thread.ID, forked.Thread.SessionID)
	spawnRoot := start(minimal)
	assertTools(turn("native-minimal-spawn-parent-identity", spawnRoot, "CQ_HARNESS_SPAWN_PARENT", nil), false, false)
	deadline := time.NewTimer(3 * time.Second)
	defer deadline.Stop()
	var child harnessInstalledObservation
	for child.Identity == nil {
		select {
		case observation := <-observed:
			if observation.Identity["body.client_metadata.thread_id"] != spawnRoot {
				child = observation
			}
		case <-deadline.C:
			t.Fatal("native synthetic spawn did not produce a child request")
		}
	}
	childID := child.Identity["body.client_metadata.thread_id"]
	assertTools(child, false, false)
	if child.SkillCatalogueItems != 0 || child.PluginCatalogueItems != 0 {
		t.Fatal("native child did not inherit its minimal parent's skill suppression")
	}
	childResult := rpc.call("thread/read", map[string]any{"threadId": childID, "includeTurns": false})
	var childThread struct {
		Thread struct{ ID, SessionID, ParentThreadID string }
	}
	if json.Unmarshal(childResult, &childThread) != nil || childThread.Thread.ID != childID || childThread.Thread.SessionID != spawnRoot || childThread.Thread.ParentThreadID != spawnRoot {
		t.Fatal("native child thread did not retain the shared tree session identity")
	}
	if childID == "" || childID == spawnRoot || child.Identity["body.client_metadata.session_id"] != spawnRoot || child.Identity["body.prompt_cache_key"] != spawnRoot || child.Identity["header.X-Codex-Turn-Metadata.thread_id"] != childID || child.Identity["header.X-Client-Request-Id"] != childID {
		t.Fatal("native subagent identity did not distinguish its chat from the tree session")
	}
	t.Logf("native-subagent-identity: root-chat=%s child-chat=%s shared-session=%s metadata-thread=%s request-id=%s inherited-minimal-tools=%d child-catalogues=0", spawnRoot, childID, childThread.Thread.SessionID, child.Identity["body.client_metadata.thread_id"], child.Identity["header.X-Client-Request-Id"], len(child.Tools))
	// Fixture-created agents remain open after their final response. Archive the
	// synthetic tree before closing stdio so native shutdown need not await it.
	rpc.call("thread/archive", map[string]string{"threadId": childID})
	rpc.call("thread/archive", map[string]string{"threadId": spawnRoot})
}

type harnessInstalledObservation struct {
	Model                string
	Tools                []string
	SkillCatalogueItems  int
	PluginCatalogueItems int
	InputItems           int
	RequestBytes         int
	FirstUser            bool
	FirstReply           bool
	Identity             map[string]string
	Markers              map[string]int
	ReasoningEffort      string
}

// Only structural identity fields from synthetic requests are retained. Prompt
// input, tool descriptions, authorisation headers and account data are excluded.
func harnessInstalledIdentityFields(prefix string, object map[string]any, output map[string]string) {
	for key, value := range object {
		name := prefix + "." + key
		switch key {
		case "thread_id", "session_id", "turn_id", "conversation_id", "parent_thread_id", "previous_response_id", "prompt_cache_key":
			if text, ok := value.(string); ok {
				output[name] = text
			}
		case "metadata", "client_metadata", "_meta", "x-codex-turn-metadata":
			if child, ok := value.(map[string]any); ok {
				harnessInstalledIdentityFields(name, child, output)
			}
		}
	}
}

type harnessInstalledMessage struct {
	ID     int             `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	Result json.RawMessage `json:"result"`
	Error  json.RawMessage `json:"error"`
}

type harnessInstalledRPC struct {
	t       *testing.T
	encoder *json.Encoder
	decoder *json.Decoder
	id      int
}

func (r *harnessInstalledRPC) next() harnessInstalledMessage {
	r.t.Helper()
	var message harnessInstalledMessage
	if err := r.decoder.Decode(&message); err != nil {
		r.t.Fatalf("read installed app-server message: %v", err)
	}
	return message
}

func (r *harnessInstalledRPC) call(method string, params any) json.RawMessage {
	r.t.Helper()
	r.id++
	if err := r.encoder.Encode(map[string]any{"id": r.id, "method": method, "params": params}); err != nil {
		r.t.Fatal("write installed app-server request")
	}
	for {
		message := r.next()
		if message.ID != r.id {
			continue
		}
		if len(message.Error) != 0 && string(message.Error) != "null" {
			r.t.Fatalf("installed app-server rejected %s: %s", method, message.Error)
		}
		return message.Result
	}
}

func runHarnessMCPFixture() {
	if os.Getenv("CQ_HARNESS_INSTALLED_MCP_HELPER") != "1" {
		os.Exit(1)
	}
	scanner := bufio.NewScanner(os.Stdin)
	encoder := json.NewEncoder(os.Stdout)
	for scanner.Scan() {
		var request struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		if json.Unmarshal(scanner.Bytes(), &request) != nil || len(request.ID) == 0 {
			continue
		}
		result := map[string]any{}
		switch request.Method {
		case "initialize":
			if path := os.Getenv("CQ_HARNESS_INSTALLED_MCP_DELAY"); path != "" {
				if _, err := os.Stat(path); err == nil {
					time.Sleep(4 * time.Second)
				}
			}
			result = map[string]any{"protocolVersion": "2024-11-05", "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]string{"name": "synthetic-harness", "version": "1"}}
		case "tools/list":
			result = map[string]any{"tools": []map[string]any{{"name": "probe_marker_tool", "description": "Synthetic capability marker", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{}}}}}
		case "resources/list":
			result = map[string]any{"resources": []any{}}
		case "resources/templates/list":
			result = map[string]any{"resourceTemplates": []any{}}
		}
		_ = encoder.Encode(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": result})
	}
	os.Exit(0)
}

// Native subscriptions can retain an assembly despite a successful resume.
type harnessInstalledSharedRPC struct {
	t          *testing.T
	c          *websocket.Conn
	id, closed int
}

func (r *harnessInstalledSharedRPC) call(method string, params any) map[string]json.RawMessage {
	r.t.Helper()
	r.id++
	if err := r.c.WriteJSON(map[string]any{"id": r.id, "method": method, "params": params}); err != nil {
		r.t.Fatal("write fixture RPC")
	}
	for {
		var v struct {
			ID     int
			Method string
			Error  json.RawMessage
			Result map[string]json.RawMessage
		}
		if err := r.c.ReadJSON(&v); err != nil {
			r.t.Fatalf("fixture RPC %s read failed: %T", method, err)
		}
		if v.Method == "thread/closed" {
			r.closed++
		}
		if v.ID != r.id {
			continue
		}
		if len(v.Error) > 0 && string(v.Error) != "null" {
			r.t.Fatalf("fixture RPC %s rejected", method)
		}
		return v.Result
	}
}
func TestHarnessInstalledMultipleSubscriberRuntime(t *testing.T) {
	if os.Getenv("CQ_DOTS_HARNESS_INSTALLED_ACCEPTANCE") != "1" {
		t.Skip("opt-in native fixture")
	}
	if runtime.GOOS != "darwin" {
		t.Skip("loopback sandbox")
	}
	if !filepath.IsAbs(os.Getenv("CQ_DOTS_HARNESS_INSTALLED_CODEX")) {
		t.Fatal("installed native executable must be absolute")
	}
	for _, codeMode := range []bool{false, true} {
		t.Run(fmt.Sprintf("code-mode-%t", codeMode), func(t *testing.T) {
			root, err := os.MkdirTemp("/private/tmp", "cq-native-shared-")
			if err != nil {
				t.Fatal(err)
			}
			defer os.RemoveAll(root)
			for _, name := range []string{"home", "codex", "work", "tmp", "cache", "config", "data"} {
				if err := os.Mkdir(filepath.Join(root, name), 0700); err != nil {
					t.Fatal(err)
				}
			}
			write := func(name, text string) {
				path := filepath.Join(root, name)
				if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(text), 0600); err != nil {
					t.Fatal(err)
				}
			}
			write("codex/skills/qualification/SKILL.md", "---\nname: qualification\ndescription: CQ_QUALIFICATION_SKILL_MARKER\n---\nSynthetic isolated capability.\n")
			observed := make(chan map[string]any, 32)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "POST" || r.URL.Path != "/responses" {
					t.Error("unexpected fixture route")
					http.Error(w, "route", 400)
					return
				}
				raw, err := httputil.ReadBody(r.Body)
				if err != nil {
					t.Error("fixture request read")
					return
				}
				var request map[string]any
				if json.Unmarshal(raw, &request) != nil {
					t.Error("fixture request shape")
					return
				}
				observed <- request
				item := map[string]any{"id": "qualification_reply", "type": "message", "role": "assistant", "status": "completed", "content": []any{map[string]any{"type": "output_text", "text": "CQ_QUALIFICATION_REPLY", "annotations": []any{}}}}
				w.Header().Set("Content-Type", "text/event-stream")
				for _, ev := range []any{map[string]any{"type": "response.created", "response": map[string]any{"id": "qualification_response", "object": "response", "status": "in_progress", "output": []any{}}}, map[string]any{"type": "response.output_item.done", "output_index": 0, "item": item}, map[string]any{"type": "response.completed", "response": map[string]any{"id": "qualification_response", "object": "response", "status": "completed", "output": []any{item}, "usage": map[string]int{"input_tokens": 32, "output_tokens": 1, "total_tokens": 33}}}} {
					b, _ := json.Marshal(ev)
					fmt.Fprintf(w, "data: %s\n\n", b)
				}
			}))
			defer upstream.Close()
			write("codex/config.toml", fmt.Sprintf("model = \"glm-5.3\"\nmodel_provider = \"fixture\"\napproval_policy = \"never\"\nsandbox_mode = \"read-only\"\ncli_auth_credentials_store = \"file\"\ncheck_for_update_on_startup = false\n[analytics]\nenabled = false\n[features]\nplugins = true\ncode_mode_host = %t\nenable_request_compression = false\n[model_providers.fixture]\nname = \"Synthetic fixture\"\nbase_url = %q\nwire_api = \"responses\"\nrequires_openai_auth = false\nsupports_websockets = false\nrequest_max_retries = 0\nstream_max_retries = 0\n[mcp_servers.probe]\ncommand = %q\nargs = [\"harness-mcp-fixture\"]\nstartup_timeout_sec = 5\n[mcp_servers.probe.env]\nCQ_HARNESS_INSTALLED_MCP_HELPER = \"1\"\n", codeMode, upstream.URL, os.Args[0]))
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			address := listener.Addr().String()
			listener.Close()
			profile := `(version 1) (allow default) (deny network*) (deny file-write*) (allow network-outbound (remote ip "localhost:*")) (allow network-bind (local ip "localhost:*")) (allow network-inbound (local ip "localhost:*")) (allow file-write* (literal "/dev/null")) (allow file-write* (subpath ` + fmt.Sprintf("%q", root) + `))`
			ctx, cancel := context.WithTimeout(t.Context(), 50*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, "/usr/bin/sandbox-exec", "-p", profile, os.Getenv("CQ_DOTS_HARNESS_INSTALLED_CODEX"), "app-server", "--listen", "ws://"+address, "--strict-config")
			cmd.Dir = filepath.Join(root, "work")
			cmd.Env = []string{"PATH=/usr/bin:/bin:/usr/sbin:/sbin:/opt/homebrew/bin", "LANG=C", "LC_ALL=C", "TERM=dumb", "CI=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "NO_PROXY=127.0.0.1,localhost"}
			for k, v := range map[string]string{"HOME": "home", "CODEX_HOME": "codex", "TMPDIR": "tmp", "XDG_CACHE_HOME": "cache", "XDG_CONFIG_HOME": "config", "XDG_DATA_HOME": "data"} {
				cmd.Env = append(cmd.Env, k+"="+filepath.Join(root, v))
			}
			cmd.Stdout, cmd.Stderr = io.Discard, io.Discard
			if err := cmd.Start(); err != nil {
				t.Fatal("fixture native launch")
			}
			defer func() { cmd.Process.Kill(); cmd.Wait() }()
			dial := func() *harnessInstalledSharedRPC {
				var c *websocket.Conn
				var err error
				for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(25 * time.Millisecond) {
					c, _, err = websocket.DefaultDialer.Dial("ws://"+address, nil)
					if err == nil {
						break
					}
				}
				if err != nil {
					t.Fatal("fixture native connect")
				}
				c.SetReadDeadline(time.Now().Add(45 * time.Second))
				r := &harnessInstalledSharedRPC{t: t, c: c}
				r.call("initialize", map[string]any{"clientInfo": map[string]any{"name": "cq-qualification", "version": "1"}, "capabilities": map[string]any{"experimentalApi": true}})
				c.WriteJSON(map[string]any{"method": "initialized"})
				return r
			}
			a := dial()
			defer a.c.Close()
			b := dial()
			defer b.c.Close()
			threadIDForVerification := ""
			bridge := &cloudBridge{ctx: ctx, deps: cloudStdioDependencies{harnessTimeout: time.Second}}
			verification := &cloudHarness{b: bridge, prefix: "cq-installed-runtime/", calls: make(map[string]chan cloudMessage)}
			bridge.local = &cloudLocal{input: cloudTestWriter{write: func(raw []byte) (int, error) {
				var request cloudMessage
				if json.Unmarshal(raw, &request) != nil || (request.method() != "mcpServerStatus/list" && request.method() != "experimentalFeature/list") {
					t.Fatal("runtime verifier changed native operation")
				}
				result := a.call(request.method(), cloudHarnessObject(request["params"]))
				verification.observe(cloudHarnessRaw(cloudMessage{"id": request["id"], "result": cloudHarnessRaw(result)}))
				return len(raw), nil
			}}}
			verify := func(desired, previous cloudMessage, before map[string]cloudHarnessMCPRuntime, wantIssues []string, wantTransition bool) {
				t.Helper()
				issues, transition := verification.verifyMCPRuntime(threadIDForVerification, desired, previous, before)
				if !cloudHarnessPluginEqual(issues, wantIssues) || transition != wantTransition {
					t.Fatalf("runtime verification issues=%v transition=%t, want %v %t", issues, transition, wantIssues, wantTransition)
				}
			}

			features := a.call("experimentalFeature/list", map[string]any{})
			var featureRows []struct {
				Name    string
				Enabled bool
			}
			json.Unmarshal(features["data"], &featureRows)
			featureFound := false
			for _, f := range featureRows {
				if f.Name == "code_mode_host" {
					featureFound = true
					if f.Enabled != codeMode {
						t.Fatal("native code_mode_host did not match the fixture")
					}
					t.Logf("code_mode_host native enabled=%t requested=%t", f.Enabled, codeMode)
				}
			}
			if !featureFound {
				t.Fatal("native code_mode_host feature unavailable")
			}
			started := a.call("thread/start", map[string]any{"cwd": cmd.Dir, "model": "glm-5.3", "modelProvider": "fixture"})
			var thread struct{ ID string }
			json.Unmarshal(started["thread"], &thread)
			if thread.ID == "" {
				t.Fatal("fixture start identity")
			}
			threadIDForVerification = thread.ID
			turn := func(label string) {
				text := "CQ_QUALIFICATION_STEP_" + label
				if label == "full-first" {
					text = "CQ_QUALIFICATION_HISTORY"
				}
				a.call("turn/start", map[string]any{"threadId": thread.ID, "input": []any{map[string]any{"type": "text", "text": text}}})
				for {
					var ev struct {
						Method string
						Params json.RawMessage
					}
					if err := a.c.ReadJSON(&ev); err != nil {
						t.Fatal("fixture turn notification")
					}
					if ev.Method == "turn/completed" {
						break
					}
				}
				request := <-observed
				raw, _ := json.Marshal(request)
				if !strings.Contains(string(raw), "CQ_QUALIFICATION_HISTORY") {
					t.Fatal("same-ID reconfiguration lost original historical marker")
				}
				tools, _ := request["tools"].([]any)
				t.Logf("%s native-provider tools=%d current-history-marker=%t skill-markers=%d", label, len(tools), strings.Contains(string(raw), "CQ_QUALIFICATION_HISTORY"), strings.Count(string(raw), "CQ_QUALIFICATION_SKILL_MARKER"))
			}
			status := func(label string, pluginsEnabled bool) bool {
				v := a.call("mcpServerStatus/list", map[string]any{"threadId": thread.ID, "detail": "full"})
				var data []struct {
					Name              string
					Tools             map[string]any
					Resources         []json.RawMessage
					ResourceTemplates []json.RawMessage
					RuntimeStatus     *string
					ToolsError        *string
				}
				json.Unmarshal(v["data"], &data)
				has := false
				tools := 0
				for _, s := range data {
					if s.Name == "probe" {
						has = true
						tools += len(s.Tools)
						state := "absent"
						if s.RuntimeStatus != nil {
							state = *s.RuntimeStatus
						}
						t.Logf("%s native MCP state=%s tools_error_present=%t resources=%d templates=%d", label, state, s.ToolsError != nil && *s.ToolsError != "", len(s.Resources), len(s.ResourceTemplates))
					}
				}
				actualPlugins, err := verification.readPluginRuntime(thread.ID)
				if err != nil || actualPlugins != pluginsEnabled {
					t.Fatal("thread plugin runtime did not match its actual assembly")
				}
				t.Logf("%s native thread plugins.enabled=%t via production runtime reader", label, actualPlugins)
				t.Logf("%s mcp_probe=%t probe_tools=%d server_count=%d", label, has, tools, len(data))
				return has && tools > 0
			}
			turn("full-first")
			if !status("full-first", true) {
				t.Fatal("full fixture MCP absent")
			}
			beforeFull, err := verification.readMCPRuntime(thread.ID, map[string]bool{"probe": false})
			if err != nil || beforeFull["probe"].Exposed != 1 {
				t.Fatal("initial thread-scoped MCP count unavailable")
			}
			b.call("thread/resume", map[string]any{"threadId": thread.ID})
			minimal := map[string]any{"skills.include_instructions": false, "features.plugins": false, "mcp_servers.probe.enabled": false}
			unsub := a.call("thread/unsubscribe", map[string]any{"threadId": thread.ID})
			var unsubStatus string
			json.Unmarshal(unsub["status"], &unsubStatus)
			t.Logf("primary unsubscribe with second subscriber: status=%s", unsubStatus)
			loaded := func(label string) bool {
				result := a.call("thread/loaded/list", map[string]any{})
				var ids []string
				json.Unmarshal(result["data"], &ids)
				found := false
				for _, id := range ids {
					found = found || id == thread.ID
				}
				t.Logf("%s loaded=%t total_loaded=%d", label, found, len(ids))
				return found
			}
			if !loaded("after-primary-unsubscribe-second-retained") {
				t.Fatal("second subscriber did not retain loaded chat")
			}
			t.Logf("primary unsub closed-notifications=%d", a.closed)
			a.call("thread/resume", map[string]any{"threadId": thread.ID, "config": minimal})
			retained := status("second-subscriber-kept-loaded", true)
			turn("second-subscriber-kept-loaded")
			if !retained {
				t.Fatal("second subscriber did not retain the prior assembly")
			}
			verify(cloudMessage{"mcp_servers.probe.enabled": cloudHarnessRaw(false)}, cloudMessage{"mcp_servers.probe.enabled": cloudHarnessRaw(true)}, beforeFull, []string{"native_mcp_runtime_retained:probe"}, false)
			b.call("thread/unsubscribe", map[string]any{"threadId": thread.ID})
			a.call("thread/unsubscribe", map[string]any{"threadId": thread.ID})
			loaded("after-all-subscribers-release-before-resume")
			t.Logf("both unsub closed-notifications primary=%d secondary=%d", a.closed, b.closed)
			a.call("thread/resume", map[string]any{"threadId": thread.ID, "config": minimal})
			if status("all-subscribers-released-minimal", false) {
				t.Error("fully released minimal resume retained standalone MCP")
			}
			turn("all-subscribers-released-minimal")
			verify(cloudMessage{"mcp_servers.probe.enabled": cloudHarnessRaw(false)}, cloudMessage{"mcp_servers.probe.enabled": cloudHarnessRaw(true)}, beforeFull, nil, true)
			beforeMinimal, err := verification.readMCPRuntime(thread.ID, map[string]bool{"probe": false})
			if err != nil || beforeMinimal["probe"].Exposed != 0 {
				t.Fatal("minimal thread-scoped MCP count unavailable")
			}
			a.call("thread/unsubscribe", map[string]any{"threadId": thread.ID})
			a.call("thread/resume", map[string]any{"threadId": thread.ID, "config": map[string]any{"skills.include_instructions": true, "features.plugins": true, "mcp_servers.probe.enabled": true}})
			if !status("sole-subscriber-full-restored", true) {
				t.Error("fully released full restore lost standalone MCP")
			}
			turn("sole-subscriber-full-restored")
			verify(cloudMessage{"mcp_servers.probe.enabled": cloudHarnessRaw(true)}, cloudMessage{"mcp_servers.probe.enabled": cloudHarnessRaw(false)}, beforeMinimal, nil, true)
		})
	}
}
