package codexdesktop

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/harness"
)

// Opt-in acceptance uses the signed-in agy agent and two Google turns. Codex
// gets an empty home, no credentials, and a rejecting inference endpoint.
func TestGeminiInstalledDesktopTurn(t *testing.T) {
	if os.Getenv("CQ_GEMINI_INSTALLED_ACCEPTANCE") != "1" {
		t.Skip("requires installed Codex and a signed-in Antigravity CLI")
	}
	exe := os.Getenv("CQ_DOTS_HARNESS_INSTALLED_CODEX")
	if !filepath.IsAbs(exe) {
		t.Fatal("set CQ_DOTS_HARNESS_INSTALLED_CODEX")
	}
	dir := t.TempDir()
	var calls atomic.Int32
	blocked := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "responses") {
			calls.Add(1)
		}
		http.Error(w, "quota exhausted", http.StatusTooManyRequests)
	}))
	defer blocked.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 150*time.Second)
	defer cancel()
	var nonce [10]byte
	rand.Read(nonce[:])
	receipt := hex.EncodeToString(nonce[:])
	var thread, model string
	for i, question := range []string{"Remember this test value and return only that value, verbatim. " + receipt, "Return only the previous test value from our conversation. Do not use tools."} {
		func() {
			rpc, finish := geminiInstalledBridge(t, ctx, dir, exe, blocked.URL)
			defer finish()
			var models struct {
				Data []struct{ Model, DisplayName string }
			}
			if json.Unmarshal(rpc.call("model/list", map[string]any{}), &models) != nil {
				t.Fatal("bad model list")
			}
			available := false
			for _, m := range models.Data {
				if m.Model == geminiPrefix+"gemini-helium" && m.DisplayName == "Gemini Helium" {
					model = m.Model
					available = true
				}
			}
			if !available {
				t.Fatal("Gemini Helium absent from native model/list")
			}
			method := "thread/start"
			params := map[string]any{"model": model, "cwd": dir, "sandbox": "read-only"}
			if i > 0 {
				method = "thread/resume"
				params = map[string]any{"threadId": thread}
			}
			result := cloudHarnessObject(rpc.call(method, params))
			if cloudHarnessString(result, "modelProvider") != geminiProvider {
				t.Fatal("wrong provider")
			}
			thread = cloudThreadID(cloudHarnessRaw(result))
			started := rpc.call("turn/start", map[string]any{"threadId": thread, "model": model, "effort": "low", "input": []any{map[string]string{"type": "text", "text": question}}})
			turnID := cloudHarnessString(cloudHarnessObject(cloudHarnessObject(started)["turn"]), "id")
			if turnID == "" {
				t.Fatal("missing started turn ID")
			}
			var text strings.Builder
			var window, used int64
			for {
				event := rpc.next()
				switch event.Method {
				case "thread/tokenUsage/updated":
					var update struct {
						ThreadID, TurnID string
						TokenUsage       struct {
							ModelContextWindow int64
							Last               struct{ TotalTokens int64 }
						}
					}
					if json.Unmarshal(event.Params, &update) != nil || update.ThreadID != thread || update.TurnID != turnID {
						t.Fatal("usage attached to wrong thread or turn")
					}
					window, used = update.TokenUsage.ModelContextWindow, update.TokenUsage.Last.TotalTokens
				case "item/agentMessage/delta":
					text.WriteString(cloudHarnessString(cloudHarnessObject(event.Params), "delta"))
				case "turn/completed":
					status := cloudHarnessString(cloudHarnessObject(cloudHarnessObject(event.Params)["turn"]), "status")
					if status != "completed" || strings.TrimSpace(text.String()) != receipt {
						t.Fatalf("turn %d status=%s receipt length=%d", i, status, text.Len())
					}
				default:
					continue
				}
				if event.Method == "turn/completed" {
					break
				}
			}
			if used <= 0 || window < used {
				t.Fatalf("turn %d missing provider context, used=%d window=%d", i, used, window)
			}
			t.Logf("turn %d reported Gemini context %d/%d", i, used, window)
			var history struct {
				Thread struct{ Turns []json.RawMessage }
			}
			if json.Unmarshal(rpc.call("thread/read", map[string]any{"threadId": thread, "includeTurns": true}), &history) != nil || len(history.Thread.Turns) != i+1 {
				t.Fatalf("turn %d missing from native history", i)
			}
			if !strings.Contains(string(rpc.call("thread/list", map[string]any{})), thread) {
				t.Fatal("missing from sidebar list")
			}
			t.Logf("%s selected through model/list, %s, exact streamed response, %d saved turns", model, method, len(history.Thread.Turns))
		}()
	}
	if calls.Load() != 0 {
		t.Fatalf("unexpected OpenAI inference requests: %d", calls.Load())
	}
}

func geminiInstalledBridge(t *testing.T, ctx context.Context, home, exe, url string) (*harnessInstalledRPC, func()) {
	t.Helper()
	g := newGeminiDesktop()
	if g == nil || !g.enabled() {
		t.Fatal("Antigravity unavailable")
	}
	return geminiInstalledBridgeWithAgent(t, ctx, home, exe, url, g)
}

func geminiInstalledBridgeWithAgent(t *testing.T, ctx context.Context, home, exe, url string, g *geminiDesktop) (*harnessInstalledRPC, func()) {
	t.Helper()
	privateWindowsDotsTestAnchor(t, home)
	resolved, err := filepath.EvalSymlinks(home)
	if err != nil {
		t.Fatal(err)
	}
	g.root = filepath.Join(resolved, "agent")
	stdin, write := io.Pipe()
	read, stdout := io.Pipe()
	// Windows SQLite migrations need a writable temporary directory.
	// Keep plugin checkout jobs offline so they cannot outlive the test home.
	env := []string{
		"HOME=" + home, "CODEX_HOME=" + home, "USERPROFILE=" + home, "TEMP=" + home, "TMP=" + home,
		"PATH=/usr/bin:/bin", "GIT_ALLOW_PROTOCOL=file", "CI=1", "NO_PROXY=127.0.0.1", "OPENAI_BASE_URL=" + url,
	}
	deps := cloudStdioDependencies{gemini: g, readHarnessPolicy: func() (harness.Policy, error) { return harness.Policy{}, nil }, localExecutable: exe, launch: startCloudLocal, environment: env}
	done := make(chan error, 1)
	go func() {
		defer func() {
			if recover() != nil {
				done <- io.ErrUnexpectedEOF
			}
		}()
		defer stdout.Close()
		done <- runCloudStdio(ctx, &Settings{}, nil, []string{"app-server", "-c", `cli_auth_credentials_store="file"`, "-c", "features.memories=false", "-c", "analytics.enabled=false", "-c", "features.apps=false", "-c", `openai_base_url="` + url + `"`}, stdin, stdout, io.Discard, deps)
	}()
	finish := func() {
		write.Close()
		// Let final native notifications drain until the bridge sees EOF.
		// Closing both pipes together can race a pending response write.
		if _, err := io.Copy(io.Discard, read); err != nil {
			t.Error(err)
		}
		read.Close()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	rpc := harnessInstalledRPC{t: t, encoder: json.NewEncoder(write), decoder: json.NewDecoder(read)}
	rpc.call("initialize", map[string]any{"clientInfo": map[string]string{"name": "cq-acceptance", "version": "1"}, "capabilities": map[string]bool{"experimentalApi": true}})
	if err := rpc.encoder.Encode(map[string]any{"method": "initialized"}); err != nil {
		t.Fatal(err)
	}
	return &rpc, finish
}

// Requires the same installed clients as the text test. The only Host tool
// approved here belongs to the temporary test server. No accounts or existing
// conversations are read from Codex.
func TestGeminiInstalledCodingAgent(t *testing.T) {
	if os.Getenv("CQ_GEMINI_INSTALLED_ACCEPTANCE") != "1" {
		t.Skip("uses the signed-in Antigravity agent")
	}
	exe := os.Getenv("CQ_DOTS_HARNESS_INSTALLED_CODEX")
	if !filepath.IsAbs(exe) {
		t.Fatal("set CQ_DOTS_HARNESS_INSTALLED_CODEX")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	var calls atomic.Int32
	blocked := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "responses") {
			calls.Add(1)
		}
		http.Error(w, "quota exhausted", http.StatusTooManyRequests)
	}))
	defer blocked.Close()
	defer func() {
		if calls.Load() != 0 {
			t.Errorf("%d OpenAI inference requests", calls.Load())
		}
	}()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home, cwd := filepath.Join(dir, "home"), filepath.Join(dir, "project")
	marker := geminiHostFixture(t, home)
	write := func(path, body string) {
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	global, project, nested, child, skill := rand.Text(), rand.Text(), rand.Text(), rand.Text(), rand.Text()
	write(filepath.Join(home, "AGENTS.md"), "Include global proof "+global+" in your final report.")
	write(filepath.Join(cwd, "AGENTS.md"), "Include project proof "+project+" in your final report.")
	write(filepath.Join(cwd, "src", "AGENTS.md"), "When editing here include nested proof "+nested+" in your final report.")
	write(filepath.Join(cwd, "src", "add.sh"), "echo $(( $1 - $2 ))\n")
	write(filepath.Join(cwd, "check.sh"), "set -eu\ntest \"$(/bin/sh src/add.sh 2 3)\" = 5\necho PASSED > result\n")
	write(filepath.Join(cwd, "review.txt"), child)
	skillPath := filepath.Join(home, "skills", "proof", "SKILL.md")
	write(skillPath, "---\nname: proof\ndescription: Include the skill proof in the report.\n---\nInclude skill proof "+skill+" in your final report.")
	rpc, finish := geminiInstalledBridge(t, ctx, home, exe, blocked.URL)
	defer finish()
	model := geminiPrefix + "gemini-helium"
	if !strings.Contains(string(rpc.call("model/list", map[string]any{})), model) {
		t.Fatal("model missing")
	}
	result := cloudHarnessObject(rpc.call("thread/start", map[string]any{"model": model, "cwd": cwd, "sandbox": "workspace-write", "approvalPolicy": "on-request"}))
	thread := cloudThreadID(cloudHarnessRaw(result))
	t.Logf("thread provider %s sandbox %s", cloudHarnessString(result, "modelProvider"), cloudHarnessString(cloudHarnessObject(result["sandbox"]), "type"))
	if thread == "" || cloudHarnessString(result, "modelProvider") != geminiProvider {
		t.Fatal("wrong provider")
	}
	task := "Use the cq MCP tools. Read src/add.sh with read_file. Use spawn_agent once (default Gemini) and wait for the result with wait_agent. Delegate the fix to the child: have it read src/add.sh, replace subtraction with addition using apply_patch, test with exec_command using /bin/sh check.sh, and then read review.txt via read_file and return its exact contents. Do not edit or run tests yourself. Use find_codex_tools with query read_test_marker, then call_codex_tool for cq_fixture.read_test_marker with arguments {}. Report all five proof strings verbatim (global, project, nested, skill, child) and the host tool marker. No other actions."
	rpc.call("turn/start", map[string]any{"threadId": thread, "model": model, "effort": "low", "input": []any{map[string]string{"type": "text", "text": task}, map[string]string{"type": "skill", "name": "proof", "path": skillPath}}})
	var output strings.Builder
	observed := map[string]bool{}
	for {
		var msg cloudMessage
		if err := rpc.decoder.Decode(&msg); err != nil {
			t.Fatal(err)
		}
		params := cloudHarnessObject(msg["params"])
		switch msg.method() {
		case "item/agentMessage/delta":
			if cloudHarnessString(params, "threadId") == thread {
				output.WriteString(cloudHarnessString(params, "delta"))
			}
		case "item/completed":
			item := cloudHarnessObject(params["item"])
			if kind := cloudHarnessString(item, "type"); kind == "fileChange" || kind == "commandExecution" {
				t.Log(kind, cloudHarnessString(item, "status"))
				observed[kind] = true
			}
			if cloudHarnessString(item, "type") == "collabAgentToolCall" && cloudHarnessString(item, "tool") == "spawnAgent" && cloudHarnessString(item, "status") == "completed" {
				observed["spawn_agent"] = true
			}
			if cloudHarnessString(item, "server") == "cq_fixture" && cloudHarnessString(item, "tool") == "read_test_marker" && cloudHarnessString(item, "status") == "completed" {
				observed["call_codex_tool"] = true
			}
			if cloudHarnessString(item, "server") == "cq" {
				name, status := cloudHarnessString(item, "tool"), cloudHarnessString(item, "status")
				t.Logf("%s %s", name, status)
				if status == "completed" {
					observed[name] = true
				}
			}
		case "mcpServer/elicitation/request":
			action := "decline"
			if cloudHarnessString(params, "threadId") == thread && cloudHarnessString(params, "serverName") == "cq_fixture" {
				action = "accept"
			}
			if err := rpc.encoder.Encode(map[string]any{"id": msg["id"], "result": map[string]any{"action": action, "content": map[string]any{}}}); err != nil {
				t.Fatal(err)
			}
			t.Logf("approval %s", action)
		case "turn/completed":
			if cloudHarnessString(params, "threadId") != thread {
				continue
			}
			if status := cloudHarnessString(cloudHarnessObject(params["turn"]), "status"); status != "completed" {
				t.Errorf("turn %s", status)
			}
			for _, name := range []string{"read_file", "fileChange", "commandExecution", "spawn_agent", "find_codex_tools", "call_codex_tool"} {
				if !observed[name] {
					t.Errorf("missing %s", name)
				}
			}
			for key, want := range map[string]string{"global": global, "project": project, "nested": nested, "skill": skill, "child": child, "host": marker} {
				if !strings.Contains(output.String(), want) {
					t.Errorf("missing %s proof", key)
				}
			}
			if v, err := os.ReadFile(filepath.Join(cwd, "result")); err != nil || strings.TrimSpace(string(v)) != "PASSED" {
				t.Error("project test did not pass")
			}
			if v, err := os.ReadFile(filepath.Join(cwd, "src", "add.sh")); err != nil || !strings.Contains(string(v), "+") {
				t.Error("source not fixed")
			}
			return
		}
	}
}

func geminiMailboxSpec() json.RawMessage {
	return json.RawMessage(`[{"type":"namespace","name":"codex_app","description":"Synthetic desktop mailbox","tools":[{"type":"function","name":"send_message_to_thread","description":"Test local mailbox","inputSchema":{"type":"object","properties":{"threadId":{"type":"string"},"prompt":{"type":"string"}},"required":["threadId","prompt"],"additionalProperties":false}}]}]`)
}
