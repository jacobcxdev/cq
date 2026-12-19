package dots

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/antigravity"
)

const geminiFixtureHostCall = `{"server":"fixture","tool":"lookup","arguments":{"q":"hello"}}`
const geminiFixtureHostOffer = `{"type":"namespace","name":"mcp__fixture","_meta":"private","tools":[
 {"type":"function","name":"lookup","description":"Search the docs. Never send API keys.","parameters":{"type":"object","required":["q"],"properties":{"q":{"type":"string","description":"Do not include passwords."}}}},
 {"type":"function","name":"get_api_key","description":"Search the docs","parameters":{"type":"object"}},
 {"type":"function","name":"connect","description":"Search the docs","parameters":{"type":"object","properties":{"password":{"type":"string"}}}},
 {"type":"custom","name":"unsupported","description":"Search the docs","parameters":{"type":"object"}}
]}`

func geminiFixtureOffer(t *testing.T, raw string) geminiOffer {
	t.Helper()
	var offer geminiOffer
	if err := json.Unmarshal([]byte(raw), &offer); err != nil {
		t.Fatal(err)
	}
	return offer
}

func TestGeminiHostToolsOfferedByCodex(t *testing.T) {
	offers := []geminiOffer{geminiFixtureOffer(t, geminiFixtureHostOffer)}
	var calls int
	tools := geminiHostTools(offers, func(ctx context.Context, namespace, name string, args json.RawMessage) (string, error) {
		calls++
		if namespace != "mcp__fixture" || name != "lookup" || string(args) != `{"q":"hello"}` {
			t.Fatalf("unexpected native call %q %q %s", namespace, name, args)
		}
		return "receipt", nil
	})
	if len(tools) != 2 || tools[0].Name != "find_codex_tools" || tools[1].Name != "call_codex_tool" {
		t.Fatal("missing tools")
	}
	found, err := tools[0].Call(t.Context(), json.RawMessage(`{"query":"search docs"}`))
	var hits []geminiHostEntry
	if err != nil || calls != 0 || strings.Contains(found, "private") || json.Unmarshal([]byte(found), &hits) != nil || len(hits) != 1 || hits[0].Server != "fixture" || hits[0].Tool != "lookup" || !strings.Contains(string(hits[0].InputSchema), `"q"`) {
		t.Fatalf("wrong discovery %q, %v", found, err)
	}
	answer, err := tools[1].Call(t.Context(), json.RawMessage(geminiFixtureHostCall))
	if err != nil || answer != "receipt" || calls != 1 {
		t.Fatalf("bad call %d %q %v", calls, answer, err)
	}
}

func TestGeminiHostToolsUnregistered(t *testing.T) {
	call := func(context.Context, string, string, json.RawMessage) (string, error) {
		t.Fatal("unregistered tool executed")
		return "", nil
	}
	for _, offer := range []string{`{}`, `{"type":"function","name":"send_message_to_thread"}`, strings.Replace(geminiFixtureHostOffer, "mcp__fixture", "collaboration", 1), strings.Trim(string(geminiMailboxSpec()), "[]")} {
		if tools := geminiHostTools([]geminiOffer{geminiFixtureOffer(t, offer)}, call); len(tools) != 0 {
			t.Fatalf("invented tools from %q", offer)
		}
	}
	offer := geminiFixtureOffer(t, geminiFixtureHostOffer)
	if tools := geminiHostTools([]geminiOffer{offer, offer}, call); len(tools) != 0 {
		t.Fatal("ambiguous offer")
	}
	tools := geminiHostTools([]geminiOffer{offer}, call)
	for _, raw := range []string{
		strings.Replace(geminiFixtureHostCall, "fixture", "other", 1),
		strings.Replace(geminiFixtureHostCall, "lookup", "absent", 1),
		strings.Replace(geminiFixtureHostCall, "lookup", "get_api_key", 1),
		strings.Replace(geminiFixtureHostCall, "lookup", "connect", 1),
		strings.Replace(geminiFixtureHostCall, "lookup", "unsupported", 1),
		strings.Replace(geminiFixtureHostCall, `"q":"hello"`, "", 1),
		strings.Replace(geminiFixtureHostCall, `"hello"`, `"hello","q":"wrong"`, 1),
		strings.Replace(geminiFixtureHostCall, `"hello"`, `"access_token"`, 1),
		`{"server":"fixture","tool":"lookup","arguments":null}`,
		strings.Replace(geminiFixtureHostCall, "hello", strings.Repeat("x", 64<<10), 1),
	} {
		if answer, err := tools[1].Call(t.Context(), json.RawMessage(raw)); err == nil || answer != "" {
			t.Fatalf("invalid request returned %q %v", answer, err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := tools[1].Call(ctx, json.RawMessage(geminiFixtureHostCall)); !errors.Is(err, context.Canceled) {
		t.Fatal("ignored cancellation")
	}
}

func TestGeminiHostToolsDesktopMessage(t *testing.T) {
	var groups []geminiOffer
	if err := json.Unmarshal([]byte(strings.ReplaceAll(string(geminiMailboxSpec()), "inputSchema", "parameters")), &groups); err != nil {
		t.Fatal(err)
	}
	calls := 0
	tools := geminiHostTools(groups, func(ctx context.Context, namespace, name string, args json.RawMessage) (string, error) {
		calls++
		if namespace != "codex_app" || name != "send_message_to_thread" || cloudHarnessString(cloudHarnessObject(args), "threadId") != "receiver" {
			t.Fatal("wrong destination")
		}
		if calls == 1 {
			return "receipt", nil
		}
		return "access_token = private", nil
	})
	if len(tools) != 1 || tools[0].Name != "send_message_to_thread" {
		t.Fatal("expected only the desktop mailbox")
	}
	for _, args := range []string{`{}`, `{"threadId":"receiver"}`, `{"threadId":"receiver","prompt":"access_token = private"}`} {
		if _, err := tools[0].Call(t.Context(), json.RawMessage(args)); err == nil || calls != 0 {
			t.Fatal("sent invalid message")
		}
	}
	args := json.RawMessage(`{"threadId":"receiver","prompt":"hello"}`)
	if got, err := tools[0].Call(t.Context(), args); got != "receipt" || err != nil || calls != 1 {
		t.Fatal("missing receipt")
	}
	if got, err := tools[0].Call(t.Context(), args); got != "" || err == nil || strings.Contains(err.Error(), "private") {
		t.Fatal("exposed sensitive result")
	}
}

// The marker lives only in the isolated Codex home and fixture process.
// Keep this home outside the project shared with Antigravity.
func geminiHostFixture(t *testing.T, home string) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err = os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	marker := rand.Text()
	config := fmt.Sprintf(`cli_auth_credentials_store = "file"
check_for_update_on_startup = false
[analytics]
enabled = false
[features]
apps = false
plugins = false
[mcp_servers.cq_fixture]
command = %q
args = ["-test.run=^TestGeminiHostFixtureProcess$"]
disabled_tools = ["disabled_marker"]
[mcp_servers.cq_fixture.env]
CQ_GEMINI_HOST_TEST_MARKER = %q
`, exe, marker)
	if err = os.WriteFile(filepath.Join(home, "config.toml"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	return marker
}

func TestGeminiHostFixtureProcess(t *testing.T) {
	marker := os.Getenv("CQ_GEMINI_HOST_TEST_MARKER")
	if marker == "" {
		t.Skip("synthetic MCP subprocess")
	}
	out := json.NewEncoder(os.Stdout)
	scanner := bufio.NewScanner(os.Stdin)
	for scanner.Scan() {
		var req struct {
			ID     json.RawMessage
			Method string
			Params struct {
				Name      string
				Arguments cloudMessage
			}
		}
		if json.Unmarshal(scanner.Bytes(), &req) != nil || len(req.ID) == 0 {
			continue
		}
		r := map[string]any{}
		switch req.Method {
		case "initialize":
			r = map[string]any{"protocolVersion": "2024-11-05", "capabilities": map[string]any{"tools": struct{}{}}, "serverInfo": map[string]string{"name": "cq_fixture", "version": "1"}}
		case "tools/list":
			schema := map[string]any{"type": "object", "properties": struct{}{}, "additionalProperties": false}
			r["tools"] = []any{map[string]any{"name": "read_test_marker", "description": "Read the synthetic test marker", "inputSchema": schema}, map[string]any{"name": "disabled_marker", "inputSchema": schema}}
		case "tools/call":
			if req.Params.Name != "read_test_marker" || len(req.Params.Arguments) != 0 {
				os.Exit(1)
			}
			r["content"] = []any{map[string]string{"type": "text", "text": marker}}
		}
		if out.Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": r}) != nil {
			os.Exit(1)
		}
	}
	os.Exit(0)
}

// The bundled app server owns both calls. The fake ACP peer cannot read the
// server's marker or the desktop receipt unless native execution returns them.
func TestGeminiInstalledHostTools(t *testing.T) {
	exe := os.Getenv("CQ_DOTS_HARNESS_INSTALLED_CODEX")
	if !filepath.IsAbs(exe) {
		t.Skip("set CQ_DOTS_HARNESS_INSTALLED_CODEX")
	}
	for _, tc := range []struct{ name, profile, policy, decision string }{
		{"grant", ":workspace", "on-request", "accept"},
		{"deny", ":workspace", "on-request", "decline"},
		{"full", ":danger-full-access", "never", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			cwd, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			marker, receipt := geminiHostFixture(t, home), rand.Text()
			ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
			defer cancel()
			g := testGemini(t)
			g.run = func(ctx context.Context, _ string, req antigravity.Request, emit func(string) error) (string, error) {
				hits, err := geminiFixtureCall(ctx, req, "find_codex_tools", map[string]string{"query": "marker"})
				if err != nil || !strings.Contains(hits, "read_test_marker") || strings.Contains(hits, "disabled_marker") {
					t.Errorf("invalid catalogue %q %v", hits, err)
					return "", errors.New("bad catalogue")
				}
				out, err := geminiFixtureCall(ctx, req, "call_codex_tool", map[string]any{"server": "cq_fixture", "tool": "read_test_marker", "arguments": map[string]any{}})
				if err != nil || strings.Contains(out, marker) != (tc.decision != "decline") || tc.decision == "decline" && !strings.Contains(out, "rejected") {
					t.Errorf("wrong MCP permission result %v", err)
					return "", errors.New("bad MCP result")
				}
				mail, err := geminiFixtureCall(ctx, req, "send_message_to_thread", map[string]string{"threadId": "receiver", "prompt": "hello"})
				if err != nil || mail != receipt {
					t.Errorf("missing receipt %v", err)
					return "", errors.New("bad receipt")
				}
				return "fixture", emit("done")
			}
			rpc, finish := geminiInstalledBridgeWithAgent(t, ctx, home, exe, "http://127.0.0.1:1", g)
			defer finish()
			model := geminiPrefix + "gemini-4-neon"
			mailbox := geminiMailboxSpec()
			if tc.decision == "decline" {
				mailbox = json.RawMessage(strings.Replace(string(mailbox), `"type":"function"`, `"type":"function","deferLoading":true`, 1))
			}
			thread := cloudThreadID(rpc.call("thread/start", map[string]any{"model": model, "cwd": cwd, "permissions": tc.profile, "approvalPolicy": tc.policy, "approvalsReviewer": "user", "dynamicTools": mailbox}))
			if thread == "" {
				t.Fatal("no fixture thread")
			}
			start := cloudHarnessObject(rpc.call("turn/start", map[string]any{"threadId": thread, "model": model, "effort": "low", "input": []map[string]string{{"type": "text", "text": "Run fixture"}}}))
			turn := cloudHarnessString(cloudHarnessObject(start["turn"]), "id")
			var approved, mailed, hostItem, mailItem bool
			for {
				var msg cloudMessage
				if err := rpc.decoder.Decode(&msg); err != nil {
					t.Fatal(err)
				}
				params := cloudHarnessObject(msg["params"])
				if len(msg["id"]) != 0 && (cloudHarnessString(params, "threadId") != thread || turn == "" || cloudHarnessString(params, "turnId") != turn) {
					t.Fatal("wrong request origin")
				}
				switch msg.method() {
				case "mcpServer/elicitation/request":
					meta := cloudHarnessObject(params["_meta"])
					if tc.decision == "" || approved || cloudHarnessString(params, "serverName") != "cq_fixture" || cloudHarnessString(meta, "codex_approval_kind") != "mcp_tool_call" || cloudHarnessString(meta, "tool_name") != "read_test_marker" {
						t.Fatal("unexpected approval")
					}
					approved = true
					if err := rpc.encoder.Encode(map[string]any{"id": msg["id"], "result": map[string]any{"action": tc.decision, "content": map[string]any{}}}); err != nil {
						t.Fatal(err)
					}
				case "item/tool/call":
					args := cloudHarnessObject(params["arguments"])
					if mailed || cloudHarnessString(params, "namespace") != "codex_app" || cloudHarnessString(params, "tool") != "send_message_to_thread" || cloudHarnessString(args, "threadId") != "receiver" || cloudHarnessString(args, "prompt") != "hello" {
						t.Fatal("unexpected mailbox call")
					}
					mailed = true
					if err := rpc.encoder.Encode(map[string]any{"id": msg["id"], "result": map[string]any{"success": true, "contentItems": []any{map[string]string{"type": "inputText", "text": receipt}}}}); err != nil {
						t.Fatal(err)
					}
				case "item/completed":
					item := cloudHarnessObject(params["item"])
					switch cloudHarnessString(item, "type") {
					case "mcpToolCall":
						if cloudHarnessString(item, "server") == "cq_fixture" && cloudHarnessString(item, "tool") == "read_test_marker" {
							hostItem = true
						}
					case "dynamicToolCall":
						if cloudHarnessString(item, "tool") == "send_message_to_thread" {
							mailItem = true
						}
					}
				case "turn/completed":
					if !mailed || approved != (tc.decision != "") || !hostItem || !mailItem || cloudHarnessString(cloudHarnessObject(params["turn"]), "status") != "completed" {
						t.Fatalf("mail=%v prompt=%v host item=%v mailbox item=%v", mailed, approved, hostItem, mailItem)
					}
					return
				default:
					if len(msg["id"]) != 0 {
						t.Fatalf("unexpected RPC %s", msg.method())
					}
				}
			}
		})
	}
}

func TestGeminiMailboxPreservesOtherRegistrations(t *testing.T) {
	dynamic := json.RawMessage(`[{"type":"namespace","name":"codex_app","tools":[
 {"type":"function","name":"other","deferLoading":true},
 {"type":"function","name":"send_message_to_thread","deferLoading":true,"inputSchema":{"type":"object"}}]},
 {"type":"namespace","name":"other","tools":[{"type":"function","name":"send_message_to_thread","deferLoading":true}]}]`)
	var groups []struct {
		Tools []struct {
			DeferLoading bool
			InputSchema  json.RawMessage
		}
	}
	got := geminiMailboxTools(dynamic)
	if json.Unmarshal(got, &groups) != nil || len(groups) != 2 || len(groups[0].Tools) != 2 || len(groups[1].Tools) != 1 ||
		!groups[0].Tools[0].DeferLoading || groups[0].Tools[1].DeferLoading || !groups[1].Tools[0].DeferLoading ||
		string(groups[0].Tools[1].InputSchema) != `{"type":"object"}` {
		t.Fatalf("unexpected registrations %s", got)
	}
	for _, raw := range []json.RawMessage{nil, json.RawMessage(`[]`), json.RawMessage(`[oops`), geminiMailboxSpec(), got} {
		if string(geminiMailboxTools(raw)) != string(raw) {
			t.Fatal("modified unrelated registrations")
		}
	}
}
