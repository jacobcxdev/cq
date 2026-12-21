package codexdesktop

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/antigravity"
)

// Use the installed Codex app server, an isolated home and a deterministic
// ACP caller. Only the tool can know the file contents. Nothing in the
// final assistant message can supply the missing history.
func TestGeminiInstalledToolReceipts(t *testing.T) {
	exe := os.Getenv("CQ_DOTS_HARNESS_INSTALLED_CODEX")
	if !filepath.IsAbs(exe) {
		t.Skip("requires installed Codex")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	home, cwd := geminiCommandHome(t), t.TempDir()
	content := "begin-872:" + strings.Repeat("é", 5000) + ":end-915"
	if err := os.WriteFile(filepath.Join(cwd, "receipt.txt"), []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	upstream := httptest.NewServer(http.NotFoundHandler())
	defer upstream.Close()
	g := testGemini(t)
	type receipt struct {
		name   string
		args   map[string]string
		text   string
		failed bool
	}
	received := make(chan []receipt, 1)
	g.run = func(ctx context.Context, _ string, r antigravity.Request, emit func(string) error) (string, error) {
		var all []receipt
		call := func(name string, args map[string]string) string {
			text, err := geminiFixtureCall(ctx, r, name, args)
			if err != nil {
				text = strings.TrimPrefix(err.Error(), name+": ")
			}
			all = append(all, receipt{name, args, text, err != nil})
			return text
		}
		call("list_directory", map[string]string{"path": "."})
		page := call("read_file", map[string]string{"path": "receipt.txt"})
		for range 6 {
			_, hint, ok := strings.Cut(page, "[More output: read_tool_result ")
			if !ok {
				break
			}
			var args map[string]string
			if json.Unmarshal([]byte(strings.TrimSuffix(hint, "]")), &args) != nil {
				t.Error("invalid continuation")
				break
			}
			page = call("read_tool_result", args)
		}
		call("read_file", map[string]string{"path": "missing.txt"})
		call("codex_skills", map[string]string{"query": "no-such-skill"})
		call("find_codex_tools", map[string]string{"query": "read_thread"})
		received <- all
		return "saved", emit("done")
	}
	rpc, finish := geminiInstalledBridgeWithAgent(t, ctx, home, exe, upstream.URL, g)
	defer func() { finish() }()
	const model = geminiPrefix + "gemini-4-neon"
	id := cloudThreadID(rpc.call("thread/start", map[string]any{"model": model, "cwd": cwd, "sandbox": "read-only", "approvalPolicy": "never"}))
	rpc.call("turn/start", map[string]any{"threadId": id, "model": model, "effort": "low", "input": []map[string]string{{"type": "text", "text": "inspect fixture"}}})
	var live []cloudMessage
	started := map[string]string{}
	for {
		event := rpc.next()
		p := cloudHarnessObject(event.Params)
		if event.Method == "turn/completed" {
			if cloudHarnessString(cloudHarnessObject(p["turn"]), "status") != "completed" {
				t.Fatal("turn did not complete")
			}
			break
		}
		item := cloudHarnessObject(p["item"])
		if cloudHarnessString(item, "type") != "mcpToolCall" {
			continue
		}
		switch event.Method {
		case "item/started":
			started[cloudHarnessString(item, "id")] = string(item["arguments"])
		case "item/completed":
			live = append(live, item)
		}
	}
	want := <-received
	if len(want) < 6 || !strings.Contains(want[0].text, "receipt.txt") ||
		!strings.Contains(want[1].text, "begin-872") || want[2].name != "read_tool_result" ||
		!strings.Contains(want[len(want)-4].text, "end-915") || !want[len(want)-3].failed ||
		want[len(want)-2].failed || want[len(want)-1].failed {
		for _, v := range want {
			t.Logf("%s failed=%t len=%d", v.name, v.failed, len(v.text))
		}
		t.Fatal("ACP missing tool receipt")
	}
	check := func(source string, items []cloudMessage) {
		t.Helper()
		if len(items) != len(want) {
			t.Errorf("%s got %d MCP records for %d calls", source, len(items), len(want))
		}
		for i, item := range items {
			if i >= len(want) {
				break
			}
			w := want[i]
			var result struct{ Content []struct{ Type, Text string } }
			status := "completed"
			if w.failed {
				status = "failed"
			}
			key := cloudHarnessString(item, "id")
			if key == "" || cloudHarnessString(item, "server") != receiptServer || cloudHarnessString(item, "tool") != w.name ||
				cloudHarnessString(item, "status") != status || string(item["arguments"]) != string(cloudHarnessRaw(w.args)) ||
				started[key] != string(item["arguments"]) || json.Unmarshal(item["result"], &result) != nil ||
				len(result.Content) != 1 || result.Content[0].Type != "text" || result.Content[0].Text != w.text {
				t.Errorf("%s call %d %s differs from ACP reply, args=%d bytes result=%d bytes status=%s", source, i, w.name, len(item["arguments"]), len(item["result"]), cloudHarnessString(item, "status"))
			}
		}
	}
	check("live", live)
	history := func(source string) {
		var got struct {
			Data []struct{ Items []cloudMessage }
		}
		if json.Unmarshal(rpc.call("thread/turns/list", map[string]any{"threadId": id, "itemsView": "full"}), &got) != nil || len(got.Data) != 1 {
			t.Fatal("missing turn")
		}
		var tools []cloudMessage
		for _, item := range got.Data[0].Items {
			if cloudHarnessString(item, "type") == "mcpToolCall" {
				tools = append(tools, item)
			}
		}
		check(source, tools)
	}
	history("saved")
	finish()
	rpc, finish = geminiInstalledBridgeWithAgent(t, ctx, home, exe, upstream.URL, testGemini(t))
	rpc.call("thread/resume", map[string]any{"threadId": id})
	history("reopened")
}

// Generate fresh test markers for each live run. Neither the prompt nor
// the assistant's answer can supply the file bodies in saved MCP results.
func TestGeminiInstalledLiveToolReceipts(t *testing.T) {
	if os.Getenv("CQ_GEMINI_INSTALLED_ACCEPTANCE") != "1" {
		t.Skip("requires signed-in Antigravity and installed Codex")
	}
	exe := os.Getenv("CQ_DOTS_HARNESS_INSTALLED_CODEX")
	if !filepath.IsAbs(exe) {
		t.Fatal("set CQ_DOTS_HARNESS_INSTALLED_CODEX")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	home, cwd := geminiCommandHome(t), t.TempDir()
	name, first, last := rand.Text()+".txt", rand.Text(), rand.Text()
	if err := os.WriteFile(filepath.Join(cwd, name), []byte("First "+first+"\n"+strings.Repeat("station 5\n", 1050)+"Last "+last+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	upstream := httptest.NewServer(http.NotFoundHandler())
	defer upstream.Close()
	rpc, finish := geminiInstalledBridge(t, ctx, home, exe, upstream.URL)
	defer finish()
	const model = geminiPrefix + "gemini-helium"
	id := cloudThreadID(rpc.call("thread/start", map[string]any{"model": model, "cwd": cwd, "sandbox": "read-only", "approvalPolicy": "never"}))
	question := "Using list_directory and read_file, find the only .txt file in this project, read it in full and report its filename, First and Last codes. Also check missing.txt and say whether it exists. Do not run commands."
	rpc.call("turn/start", map[string]any{"threadId": id, "model": model, "effort": "low", "input": []map[string]string{{"type": "text", "text": question}}})
	var reply, results strings.Builder
	seen := map[string]bool{}
	count := 0
	for {
		event := rpc.next()
		p := cloudHarnessObject(event.Params)
		if event.Method == "item/completed" {
			item := cloudHarnessObject(p["item"])
			switch cloudHarnessString(item, "type") {
			case "mcpToolCall":
				if cloudHarnessString(item, "server") != receiptServer {
					continue
				}
				count++
				if len(item["result"]) == 0 || string(item["result"]) == "null" {
					t.Fatal("missing native result")
				}
				seen[cloudHarnessString(item, "tool")] = true
				results.Write(item["result"])
			case "agentMessage":
				if cloudHarnessString(item, "phase") == "final_answer" {
					reply.WriteString(cloudHarnessString(item, "text"))
				}
			}
		}
		if event.Method == "turn/completed" {
			if cloudHarnessString(cloudHarnessObject(p["turn"]), "status") != "completed" {
				t.Fatal("Helium did not complete")
			}
			break
		}
	}
	t.Logf("native calls %d, directory %t, read %t, continuation %t", count, seen["list_directory"], seen["read_file"], seen[antigravity.ReadToolResult])
	if !seen["list_directory"] || !seen["read_file"] {
		t.Fatal("expected project tool calls")
	}
	for _, v := range []string{name, first, last} {
		if !strings.Contains(reply.String(), v) || !strings.Contains(results.String(), v) {
			t.Fatal("receipt absent from either Helium answer or native result")
		}
	}
}
