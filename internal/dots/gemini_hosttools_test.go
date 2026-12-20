package dots

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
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
	}, nil)
	if len(tools) != 2 || tools[0].Name != "find_codex_tools" || tools[1].Name != "call_codex_tool" {
		t.Fatal("missing tools")
	}
	if !strings.Contains(tools[0].Description, "fixture.lookup") || strings.Contains(tools[0].Description, "get_api_key") {
		t.Fatal("incorrect initial inventory")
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
		if tools := geminiHostTools([]geminiOffer{geminiFixtureOffer(t, offer)}, call, nil); len(tools) != 0 {
			t.Fatalf("invented tools from %q", offer)
		}
	}
	offer := geminiFixtureOffer(t, geminiFixtureHostOffer)
	if tools := geminiHostTools([]geminiOffer{offer, offer}, call, nil); len(tools) != 0 {
		t.Fatal("ambiguous offer")
	}
	tools := geminiHostTools([]geminiOffer{offer}, call, nil)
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
		strings.Replace(geminiFixtureHostCall, "hello", strings.Repeat("x", 1<<20), 1),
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

func TestGeminiDesktopToolDiscovery(t *testing.T) {
	const offers = `{"tools":[
		{"type":"namespace","name":"codex_app","tools":[
			{"type":"function","name":"read_thread","description":"Read a conversation","parameters":{"type":"object","required":["threadId"],"properties":{"threadId":{"type":"string"},"hostId":{"type":"string"},"cursor":{"type":"string"}}}},
			{"type":"function","name":"list_threads","parameters":{"type":"object"}},
			{"type":"function","name":"read_credential","parameters":{"type":"object"}}]},
		{"type":"namespace","name":"workspace","tools":[{"type":"function","name":"list_projects","parameters":{"type":"object"}}]},
		{"type":"function","name":"get_current_time","parameters":{"type":"object"}},
		{"type":"function","name":"exec_command","parameters":{"type":"object"}}]}`
	native, err := new(geminiDisplayTask).nativeTools(strings.NewReader(offers))
	if err != nil || len(native.tools) != 1 || native.tools[0].Name != "exec_command" {
		t.Fatalf("lost direct adapter: %v", err)
	}
	calls := 0
	tools := geminiHostTools(native.offers, func(ctx context.Context, namespace, name string, args json.RawMessage) (string, error) {
		calls++
		return namespace + "." + name + " " + string(args), nil
	}, nil)
	if len(tools) != 2 {
		t.Fatal("expected only the search and call adapters")
	}
	for _, tc := range []struct{ server, namespace, tool, args string }{
		{"codex_app", "codex_app", "list_threads", `{}`},
		{"codex_app", "codex_app", "read_thread", `{"threadId":"local"}`},
		{"codex_app", "codex_app", "read_thread", `{"threadId":"remote","hostId":"remote-control:pc","cursor":"older","itemCursor":"page2"}`},
		{"workspace", "workspace", "list_projects", `{}`},
		{"codex", "", "get_current_time", `{}`},
	} {
		found, err := tools[0].Call(t.Context(), cloudHarnessRaw(map[string]string{"query": tc.tool}))
		var hits []geminiHostEntry
		if err != nil || json.Unmarshal([]byte(found), &hits) != nil || len(hits) != 1 || hits[0].Server != tc.server || hits[0].Tool != tc.tool {
			t.Fatalf("missing %s: %s %v", tc.tool, found, err)
		}
		args := cloudHarnessRaw(map[string]any{"server": tc.server, "tool": tc.tool, "arguments": json.RawMessage(tc.args)})
		answer, err := tools[1].Call(t.Context(), args)
		if err != nil || answer != tc.namespace+"."+tc.tool+" "+tc.args {
			t.Fatalf("wrong destination or arguments: %q %v", answer, err)
		}
	}
	for _, name := range []string{"exec_command", "read_credential", "send_message_to_thread", "delete_thread"} {
		found, err := tools[0].Call(t.Context(), cloudHarnessRaw(map[string]string{"query": name}))
		if err != nil || found != "[]" {
			t.Fatalf("exposed %s: %q %v", name, found, err)
		}
	}
	for _, raw := range []string{
		`{"server":"codex_app","tool":"read_thread","arguments":{}}`,
		`{"server":"codex_app","tool":"delete_thread","arguments":{}}`,
		`{"server":"workspace","tool":"read_thread","arguments":{"threadId":"foreign"}}`,
	} {
		if _, err := tools[1].Call(t.Context(), json.RawMessage(raw)); err == nil || calls != 5 {
			t.Fatalf("accepted invalid call %s", raw)
		}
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
	}, nil)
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
		{"switch", ":workspace", "on-request", "accept"},
		{"first", ":workspace", "on-request", "accept"},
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
				if tc.decision == "decline" {
					if err == nil || !strings.Contains(err.Error(), string(geminiToolFailed)) || strings.Contains(err.Error(), marker) || out != "" {
						t.Error("declined MCP request did not return a safe tool error")
						return "", errors.New("bad MCP error")
					}
				} else if err != nil || !strings.Contains(out, marker) {
					t.Errorf("wrong MCP permission result %v", err)
					return "", errors.New("bad MCP result")
				}
				mail, err := geminiFixtureCall(ctx, req, "send_message_to_thread", map[string]string{"threadId": "receiver", "prompt": "hello"})
				if err != nil || mail != receipt {
					t.Errorf("missing receipt %v", err)
					return "", errors.New("bad receipt")
				}
				hits, err = geminiFixtureCall(ctx, req, "find_codex_tools", map[string]string{"query": "read_thread"})
				if err != nil || !strings.Contains(hits, "read_thread") || !strings.Contains(hits, "hostId") {
					t.Errorf("read_thread not discovered: %q %v", hits, err)
					return "", errors.New("missing Desktop read")
				}
				for _, cursor := range []string{"", "older"} {
					args := map[string]string{"threadId": "target", "hostId": "remote-control:pc"}
					if cursor != "" {
						args["cursor"] = cursor
					}
					result, err := geminiFixtureCall(ctx, req, "call_codex_tool", map[string]any{"server": "codex_app", "tool": "read_thread", "arguments": args})
					if err != nil || result != receipt+cursor {
						t.Errorf("incorrect thread result: %v", err)
						return "", errors.New("bad thread result")
					}
				}
				return "fixture", emit("done")
			}
			upstream := "http://127.0.0.1:1"
			if tc.name == "switch" {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method != http.MethodPost {
						w.WriteHeader(http.StatusUpgradeRequired)
						return
					}
					switchReply(w, "initial reply")
				}))
				defer server.Close()
				upstream = server.URL
			}
			rpc, finish := geminiInstalledBridgeWithAgent(t, ctx, home, exe, upstream, g)
			defer finish()
			model := geminiPrefix + "gemini-4-neon"
			mailbox := geminiMailboxSpec()
			if tc.decision == "decline" {
				mailbox = json.RawMessage(strings.Replace(string(mailbox), `"type":"function"`, `"type":"function","deferLoading":true`, 1))
			}
			mailbox = json.RawMessage(strings.Replace(string(mailbox), `"tools":[`, `"tools":[{"type":"function","name":"read_thread","description":"Read a conversation","deferLoading":true,"inputSchema":{"type":"object","properties":{"threadId":{"type":"string"},"hostId":{"type":"string"},"cursor":{"type":"string"}},"required":["threadId"]}},`, 1))
			startModel := model
			if tc.name == "switch" || tc.name == "first" {
				startModel = "gpt-6.3-astra"
			}
			thread := cloudThreadID(rpc.call("thread/start", map[string]any{"model": startModel, "cwd": cwd, "permissions": tc.profile, "approvalPolicy": tc.policy, "approvalsReviewer": "user", "dynamicTools": mailbox}))
			if thread == "" {
				t.Fatal("no fixture thread")
			}
			if tc.name == "switch" {
				rpc.call("turn/start", map[string]any{"threadId": thread, "input": []map[string]string{{"type": "text", "text": "initial message"}}})
				for {
					event := rpc.next()
					if event.Method == "turn/completed" && cloudThreadID(event.Params) == thread {
						if cloudHarnessString(cloudHarnessObject(cloudHarnessObject(event.Params)["turn"]), "status") != "completed" {
							t.Fatal("initial turn failed")
						}
						break
					}
				}
			}
			if startModel != model {
				rpc.call("thread/settings/update", map[string]any{"threadId": thread, "model": model, "effort": "low"})
			}
			start := cloudHarnessObject(rpc.call("turn/start", map[string]any{"threadId": thread, "model": model, "effort": "low", "input": []map[string]string{{"type": "text", "text": "Run fixture"}}}))
			turn := cloudHarnessString(cloudHarnessObject(start["turn"]), "id")
			var approved, mailed, hostItem, mailItem bool
			var pages int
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
					if cloudHarnessString(params, "tool") == "read_thread" {
						cursor := cloudHarnessString(args, "cursor")
						if !mailed || pages > 1 || cursor != []string{"", "older"}[pages] || cloudHarnessString(params, "namespace") != "codex_app" || cloudHarnessString(args, "threadId") != "target" || cloudHarnessString(args, "hostId") != "remote-control:pc" {
							t.Fatal("wrong thread or cursor")
						}
						pages++
						if err := rpc.encoder.Encode(map[string]any{"id": msg["id"], "result": map[string]any{"success": true, "contentItems": []any{map[string]string{"type": "inputText", "text": receipt + cursor}}}}); err != nil {
							t.Fatal(err)
						}
						continue
					}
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
					if !mailed || pages != 2 || approved != (tc.decision != "") || !hostItem || !mailItem || cloudHarnessString(cloudHarnessObject(params["turn"]), "status") != "completed" {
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

func TestGeminiDeferredSearchScope(t *testing.T) {
	const tool = `{"type":"tool_search_output","call_id":"match","execution":"client","tools":[{"name":"codex_app","type":"namespace"}]}`
	action := geminiAction{id: "match", kind: "tool_search_call", recipient: "/root"}
	for _, tc := range []struct {
		input   string
		allowed bool
	}{
		{tool, true},
		{tool + `,{"type":"agent_message","author":"/root/child","recipient":"/root","content":[{"type":"input_text","text":"unrelated"}]}`, true},
		{strings.Replace(tool, "match", "wrong", 1), false},
		{tool + "," + tool, false},
		{strings.Replace(tool, "client", "server", 1), false},
		{strings.Replace(tool, "tool_search_output", "function_call_output", 1), false},
	} {
		if out, ok := action.output(strings.NewReader(`{"input":[` + tc.input + `]}`)); ok != tc.allowed || ok && (!strings.Contains(out.text, "codex_app") || !json.Valid([]byte(out.text))) {
			t.Fatalf("wrong search result acceptance %v", ok)
		}
	}
	d := new(geminiDisplayTask)
	n, err := d.nativeTools(strings.NewReader(`{"tools":[{"type":"tool_search","execution":"server"}]}`))
	if err != nil || n.search != nil {
		t.Fatal("registered server-only search")
	}
	n.search = func(context.Context, string) ([]geminiOffer, error) {
		return []geminiOffer{geminiFixtureOffer(t, geminiFixtureHostOffer)}, nil
	}
	n.offers = []geminiOffer{geminiFixtureOffer(t, geminiFixtureHostOffer)}
	tools, err := n.hostTools(t.Context(), &cloudHarnessProfilePlan{mcpDefault: false})
	if err != nil || len(tools) != 2 {
		t.Fatalf("missing search tools: %v", err)
	}
	if got, err := tools[0].Call(t.Context(), json.RawMessage(`{"query":"lookup"}`)); err != nil || got != "[]" {
		t.Fatalf("inactive MCP server exposed: %s %v", got, err)
	}
	if _, err := tools[1].Call(t.Context(), json.RawMessage(geminiFixtureHostCall)); !errors.Is(err, geminiHostUnavailable) {
		t.Fatal("inactive MCP server callable")
	}
}

func TestGeminiDeferredDesktopMirrors(t *testing.T) {
	const native = `{"type":"namespace","name":"codex_app","tools":[
		{"type":"function","name":"read_thread","parameters":{"type":"object","required":["threadId"]}},
		{"type":"function","name":"send_message_to_thread","parameters":{"type":"object","required":["threadId"]}}]}`
	mcp := strings.Replace(native, "codex_app", "mcp__codex_app", 1)
	mcp = strings.ReplaceAll(mcp, `"type":"object","required":["threadId"]`, `"required":["threadId"],"type":"object"`)
	for _, distinct := range []bool{false, true} {
		other := mcp
		if distinct {
			other = strings.Replace(other, "threadId", "id", 1)
		}
		offers := []geminiOffer{geminiFixtureOffer(t, native)}
		search := func(context.Context, string) ([]geminiOffer, error) {
			return []geminiOffer{geminiFixtureOffer(t, other), geminiFixtureOffer(t, native)}, nil
		}
		tools := geminiHostTools(offers, func(ctx context.Context, namespace, name string, args json.RawMessage) (string, error) {
			return namespace + "." + name, nil
		}, search)
		if len(tools) != 3 || tools[0].Name != "send_message_to_thread" {
			t.Fatal("missing direct mailbox")
		}
		if got, err := tools[0].Call(t.Context(), json.RawMessage(`{"threadId":"target"}`)); got != "codex_app.send_message_to_thread" || err != nil {
			t.Fatalf("mailbox routed to %q: %v", got, err)
		}
		var hits []geminiHostEntry
		raw, err := tools[1].Call(t.Context(), json.RawMessage(`{"query":"read_thread"}`))
		if err != nil || json.Unmarshal([]byte(raw), &hits) != nil || len(hits) == 0 || hits[0].Server != "codex_app" || len(hits) > 2 || (len(hits) == 2) != distinct {
			t.Fatalf("wrong mirror selection %s %v", raw, err)
		}
		for _, hit := range hits {
			args := map[string]string{"threadId": "target"}
			if hit.Server == "mcp__codex_app" {
				args = map[string]string{"id": "target"}
			}
			got, err := tools[2].Call(t.Context(), cloudHarnessRaw(map[string]any{"server": hit.Server, "tool": "read_thread", "arguments": args}))
			if err != nil || got != hit.Server+".read_thread" {
				t.Fatalf("wrong invocation: %q %v", got, err)
			}
		}
	}
}

func TestGeminiSearchPreservesAllResultsAndLargeSchemas(t *testing.T) {
	var offers []geminiOffer
	for i := range 14 {
		offers = append(offers, geminiOffer{Type: "function", Name: fmt.Sprintf("probe_%02d", i), Parameters: json.RawMessage(`{"type":"object","description":"` + strings.Repeat("ab ", 3600) + `"}`)})
	}
	c := geminiHostCatalogue{entries: geminiHostEntries(offers)}
	got, err := c.find(t.Context(), json.RawMessage(`{"query":"probe"}`))
	var hits []geminiHostEntry
	if err != nil || json.Unmarshal([]byte(got), &hits) != nil || len(hits) != len(offers) || hits[13].Tool != "probe_13" {
		t.Fatalf("lost search results: got %d, %v", len(hits), err)
	}
}

func TestGeminiHostStripsOnlyTransportSummary(t *testing.T) {
	for _, declared := range []bool{true, false} {
		schema := `{"type":"object","properties":{}}`
		if declared {
			schema = `{"type":"object","properties":{"toolSummary":{"type":"string"}}}`
		}
		e := geminiHostEntry{InputSchema: json.RawMessage(schema)}
		_, err := e.invoke(t.Context(), json.RawMessage(`{"toolSummary":"hello","q":"query"}`), func(_ context.Context, _, _ string, raw json.RawMessage) (string, error) {
			if bytes.Contains(raw, []byte("toolSummary")) != declared || !bytes.Contains(raw, []byte("query")) {
				t.Errorf("unexpected arguments %s", raw)
			}
			return "ok", nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}
