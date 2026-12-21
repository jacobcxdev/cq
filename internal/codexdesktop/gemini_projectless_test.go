package codexdesktop

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/antigravity"
)

func TestGeminiInstalledProjectlessMailbox(t *testing.T) {
	exe := os.Getenv("CQ_DOTS_HARNESS_INSTALLED_CODEX")
	if !filepath.IsAbs(exe) {
		t.Skip("requires installed Codex")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	home := t.TempDir()
	g := testGemini(t)
	g.models = func(context.Context, string, string) ([]antigravity.Model, error) {
		return []antigravity.Model{{ID: "gemini-helium-low", Name: "Gemini Helium (Low)"}}, nil
	}
	g.run = func(ctx context.Context, _ string, r antigravity.Request, emit func(string) error) (string, error) {
		if len(r.MCPServers) != 1 || r.Permission == nil {
			t.Error("no mailbox on a chat rooted at the user home")
			return "fixture", emit("none")
		}
		for name, offered := range map[string]bool{"exec_command": true, "read_file": false, "apply_patch": true, "spawn_agent": true, "codex_skills": false} {
			raw := cloudHarnessRaw(map[string]string{"ServerName": "cq", "ToolName": name})
			if got := r.Permission(ctx, antigravity.Permission{Kind: "execute", RawInput: string(raw)}); got != offered {
				t.Errorf("projectless tool %s = %v, want %v", name, got, offered)
			}
		}
		receipt, err := geminiFixtureCall(ctx, r, "send_message_to_thread", map[string]string{"threadId": "receiver", "prompt": "hello"})
		if err != nil || receipt != "accepted" {
			t.Errorf("wrong receipt: %v", err)
		}
		return "fixture", emit("done")
	}
	rpc, finish := geminiInstalledBridgeWithAgent(t, ctx, home, exe, "http://127.0.0.1:1", g)
	defer finish()
	model := geminiPrefix + "gemini-helium"
	tools := json.RawMessage(strings.Replace(string(geminiMailboxSpec()), `"type":"function"`, `"type":"function","deferLoading":true`, 1))
	thread := cloudThreadID(rpc.call("thread/start", map[string]any{"model": model, "cwd": home, "permissions": ":read-only", "approvalPolicy": "never", "dynamicTools": tools}))
	rpc.call("turn/start", map[string]any{"threadId": thread, "model": model, "effort": "low", "input": []map[string]string{{"type": "text", "text": "send hello"}}})
	delivered := false
	for {
		var msg cloudMessage
		if err := rpc.decoder.Decode(&msg); err != nil {
			t.Fatal(err)
		}
		params := cloudHarnessObject(msg["params"])
		switch msg.method() {
		case "item/tool/call":
			args := cloudHarnessObject(params["arguments"])
			if delivered || cloudHarnessString(params, "threadId") != thread || cloudHarnessString(params, "namespace") != "codex_app" || cloudHarnessString(params, "tool") != "send_message_to_thread" || cloudHarnessString(args, "threadId") != "receiver" || cloudHarnessString(args, "prompt") != "hello" {
				t.Fatal("unexpected tool dispatch")
			}
			delivered = true
			if err := rpc.encoder.Encode(map[string]any{"id": msg["id"], "result": map[string]any{"success": true, "contentItems": []any{map[string]string{"type": "inputText", "text": "accepted"}}}}); err != nil {
				t.Fatal(err)
			}
		case "turn/completed":
			if !delivered || cloudHarnessString(cloudHarnessObject(params["turn"]), "status") != "completed" {
				t.Fatal("projectless delivery missing")
			}
			return
		}
	}
}

func TestGeminiProjectlessToolScope(t *testing.T) {
	for _, ns := range []string{"codex_app", "mcp__codex_app"} {
		offer := geminiOffer{Type: "namespace", Name: ns}
		for _, name := range []string{"read_thread", "wait_threads", "list_threads", "send_message_to_thread", "delete_thread", "spawn_agent", "read_file"} {
			offer.Tools = append(offer.Tools, geminiOffer{Type: "function", Name: name, Parameters: json.RawMessage(`{"type":"object"}`)})
		}
		unrelated := offer
		unrelated.Name = "mcp__other"
		n := geminiNative{task: new(geminiDisplayTask), offers: []geminiOffer{offer, unrelated}}
		entries := geminiHostEntries(n.offers)
		for _, tool := range offer.Tools {
			for _, server := range []string{ns, "other"} {
				if entries[geminiHostKey{server, tool.Name}].Tool != tool.Name {
					t.Fatalf("missing native offer %s.%s", server, tool.Name)
				}
			}
		}
		if ns == "mcp__codex_app" {
			tools, err := n.hostTools(t.Context(), &cloudHarnessProfilePlan{mcpDefault: false})
			if err != nil || len(tools) != 0 {
				t.Fatal("disabled server exposed")
			}
		}
	}
}
