package codexdesktop

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Only the link and the task are in the user request. The linked thread, both
// pages, the profile, and all four markers belong to this disposable fixture.
func TestGeminiInstalledContextDiscovery(t *testing.T) {
	if os.Getenv("CQ_GEMINI_INSTALLED_ACCEPTANCE") != "1" {
		t.Skip("requires installed Codex and a signed-in Antigravity CLI")
	}
	home, cwd := t.TempDir(), t.TempDir()
	configured, project, first, last := rand.Text(), rand.Text(), rand.Text(), rand.Text()
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte("developer_instructions = 'End each reply with "+configured+".'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cwd, "AGENTS.md"), []byte("Begin every final reply with "+project+"."), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 120*time.Second)
	defer cancel()
	rpc, finish := geminiInstalledBridge(t, ctx, home, os.Getenv("CQ_DOTS_HARNESS_INSTALLED_CODEX"), "http://127.0.0.1:1")
	defer finish()
	model := geminiPrefix + "gemini-helium"
	if !strings.Contains(string(rpc.call("model/list", map[string]any{})), model) {
		t.Fatal("Helium missing")
	}
	tools := json.RawMessage(`[{"type":"namespace","name":"codex_app","description":"Desktop conversations","tools":[{"type":"function","name":"read_thread","description":"Read a page of a local or remote thread. Supply nextCursor as cursor to read older turns.","deferLoading":true,"inputSchema":{"type":"object","properties":{"threadId":{"type":"string"},"hostId":{"type":"string"},"cursor":{"type":"string"}},"required":["threadId"],"additionalProperties":false}}]}]`)
	id := cloudThreadID(rpc.call("thread/start", map[string]any{"model": model, "cwd": cwd, "permissions": ":read-only", "approvalPolicy": "never", "dynamicTools": tools}))
	const target = "01930000-0000-7000-8000-000000000008"
	task := "What were the two markers in [this chat](codex://threads/" + target + "?hostId=remote-control%3Apc) in chronological order?"
	rpc.call("turn/start", map[string]any{"threadId": id, "model": model, "effort": "low", "input": []map[string]string{{"type": "text", "text": task}}})
	var reply, commentary string
	pages := 0
	for {
		var msg cloudMessage
		if err := rpc.decoder.Decode(&msg); err != nil {
			t.Fatal(err)
		}
		p := cloudHarnessObject(msg["params"])
		switch msg.method() {
		case "item/tool/call":
			args := cloudHarnessObject(p["arguments"])
			if cloudHarnessString(p, "threadId") != id || cloudHarnessString(p, "namespace") != "codex_app" || cloudHarnessString(p, "tool") != "read_thread" || cloudHarnessString(args, "threadId") != target || cloudHarnessString(args, "hostId") != "remote-control:pc" || pages >= 2 || cloudHarnessString(args, "cursor") != []string{"", "older"}[pages] {
				t.Fatal("wrong link, host or page")
			}
			data := map[string]any{"turns": []string{"Marker " + last}, "nextCursor": "older"}
			if pages == 1 {
				data = map[string]any{"turns": []string{"Marker " + first}, "nextCursor": nil}
			}
			pages++
			if err := rpc.encoder.Encode(map[string]any{"id": msg["id"], "result": map[string]any{"success": true, "contentItems": []any{map[string]string{"type": "inputText", "text": string(cloudHarnessRaw(data))}}}}); err != nil {
				t.Fatal(err)
			}
		case "item/completed":
			item := cloudHarnessObject(p["item"])
			if cloudHarnessString(p, "threadId") == id && cloudHarnessString(item, "type") == "agentMessage" {
				switch cloudHarnessString(item, "phase") {
				case "final_answer":
					reply += cloudHarnessString(item, "text")
				case "commentary":
					commentary += cloudHarnessString(item, "text")
				}
			}
		case "turn/completed":
			if cloudHarnessString(p, "threadId") != id {
				continue
			}
			if pages != 2 || cloudHarnessString(cloudHarnessObject(p["turn"]), "status") != "completed" {
				t.Fatalf("link read failed, pages=%d", pages)
			}
			t.Logf("marker mentioned before final answer: %t", strings.Contains(commentary, first) || strings.Contains(commentary, last))
			pos := -1
			for _, m := range []struct{ name, marker string }{{"project", project}, {"older", first}, {"newer", last}, {"user configuration", configured}} {
				next := strings.Index(reply, m.marker)
				if next <= pos {
					t.Fatalf("missing or misplaced %s marker after %d pages", m.name, pages)
				}
				pos = next
			}
			return
		default:
			if len(msg["id"]) != 0 {
				t.Fatal("unexpected request")
			}
		}
	}
}
