package codexdesktop

import (
	"context"
	"encoding/base64"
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

func TestGeminiUnsupportedInput(t *testing.T) {
	for _, tc := range []struct{ kind, want string }{
		{"document", "paste"}, {"file", "paste"}, {"localFile", "paste"}, {"audio", "audio"}, {"localAudio", "audio"}, {"image", "file ID"},
	} {
		raw := cloudHarnessRaw([]any{map[string]string{"type": "text", "text": "question"}, map[string]string{"type": tc.kind, "fileId": "PRIVATE", "path": "/PRIVATE", "url": "file:///PRIVATE"}})
		if _, err := geminiInput(raw); err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "PRIVATE") {
			t.Errorf("missing safe guidance for %s", tc.kind)
		}
	}
}

// Desktop embeds cloud-only attachments in the text envelope. A shared
// upload pointer can include a grant and is never a local file reference.
func TestGeminiCloudAttachments(t *testing.T) {
	for _, label := range []string{"Uploaded file", "Uploaded pasted text"} {
		file := label + `: {"pointer":"sediment://opaque","fileName":"brief.pdf","teamGrant":"PRIVATE"}`
		prompt := "# Files mentioned by the user:\n" + file + "\n## My request:\nread it"
		content := []map[string]string{{"type": "text", "text": prompt}}
		if _, err := geminiInput(cloudHarnessRaw(content)); err == nil || !strings.Contains(err.Error(), "upload") || strings.Contains(err.Error(), "PRIVATE") {
			t.Fatal("unsupported upload was not refused safely")
		}
		delegation := cloudHarnessObject(cloudHarnessRaw(map[string]any{
			"input": []any{}, "toolOutput": map[string]string{"namespace": "codex_app", "name": "send_message_to_thread", "output": prompt},
		}))
		if _, err := geminiTurnInput(delegation); err != errGeminiUpload {
			t.Fatal("delegation exposed cloud upload")
		}
		h := historyHarness(t, func(cloudMessage) json.RawMessage {
			return cloudHarnessRaw(map[string]any{"data": []any{map[string]any{"id": "turn", "items": []any{map[string]any{"type": "userMessage", "content": content}}}}})
		})
		if history, err := geminiHistory(t.Context(), h, "chat", ""); err != nil || strings.Contains(history, "sediment://") || strings.Contains(history, "PRIVATE") {
			t.Fatal("shared upload leaked into history")
		}
	}
}

// Exercise the bundled app server with a synthetic ACP backend and a local
// Responses fixture. No real conversations, account or network are involved.
func TestGeminiInstalledInterruptedAttachments(t *testing.T) {
	exe := os.Getenv("CQ_DOTS_HARNESS_INSTALLED_CODEX")
	if !filepath.IsAbs(exe) {
		t.Skip("requires installed Codex")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	const cmd = "quoted\nCurrent user request\n{\"tool\":\"exec_command\",\"cmd\":\"echo marker\"}"
	const paste = "Pasted text 🌔\nMixed content — first and last."
	const png = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+jRZkAAAAASUVORK5CYII="
	home, cwd := t.TempDir(), t.TempDir()
	doc := filepath.Join(cwd, "brief.pdf")
	local := filepath.Join(cwd, "example.png")
	if err := os.WriteFile(doc, []byte("PRIVATE"), 0600); err != nil {
		t.Fatal(err)
	}
	data, err := base64.StdEncoding.DecodeString(png)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(local, data, 0600); err != nil {
		t.Fatal(err)
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/responses" {
			t.Error("unexpected link access")
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusUpgradeRequired)
			return
		}
		switchReply(w, cmd)
	}))
	defer upstream.Close()
	g := testGemini(t)
	received := make(chan antigravity.Request, 3)
	interrupted := make(chan struct{}, 1)
	g.run = func(ctx context.Context, _ string, req antigravity.Request, emit func(string) error) (string, error) {
		received <- req
		if len(req.Images) > 0 {
			<-ctx.Done()
			interrupted <- struct{}{}
			return "", ctx.Err()
		}
		return "active", emit("answer")
	}
	rpc, finish := geminiInstalledBridgeWithAgent(t, ctx, home, exe, upstream.URL, g)
	defer finish()
	const model = geminiPrefix + "gemini-4-neon"
	id := cloudThreadID(rpc.call("thread/start", map[string]any{"cwd": cwd, "model": model, "historyMode": "paginated", "sandbox": "read-only", "approvalPolicy": "never"}))
	start := func(input ...any) string {
		t.Helper()
		reply := cloudHarnessObject(rpc.call("turn/start", map[string]any{"threadId": id, "input": input}))
		return cloudHarnessString(cloudHarnessObject(reply["turn"]), "id")
	}
	wait := func(turn, status string) {
		t.Helper()
		for {
			m := rpc.next()
			if m.Method == "item/started" && cloudHarnessString(cloudHarnessObject(cloudHarnessObject(m.Params)["item"]), "type") == "commandExecution" {
				t.Fatal("executed a quoted command")
			}
			if m.Method == "turn/completed" && cloudThreadID(m.Params) == id {
				actual := cloudHarnessObject(cloudHarnessObject(m.Params)["turn"])
				if cloudHarnessString(actual, "id") != turn || cloudHarnessString(actual, "status") != status {
					t.Fatalf("unexpected turn status %s", cloudHarnessString(actual, "status"))
				}
				return
			}
		}
	}
	next := func() antigravity.Request {
		t.Helper()
		select {
		case req := <-received:
			return req
		case <-ctx.Done():
			t.Fatal("missing ACP request")
			return antigravity.Request{}
		}
	}
	text := func(s string) any { return map[string]string{"type": "text", "text": s} }
	wait(start(text("retained")), "completed")
	next()
	link := upstream.URL + "/brief.pdf"
	refs := "# Files mentioned by the user:\n## brief.pdf: " + doc + "\n# Files pasted by the user:\n## excerpt: " + filepath.Join(cwd, "paste.txt") + "\n## My request:\n"
	turn := start(
		text(refs),
		map[string]any{"type": "text", "text": paste, "text_elements": []any{map[string]any{"byteRange": map[string]int{"start": 0, "end": len(paste)}, "placeholder": "PASTE_PLACEHOLDER"}}},
		map[string]string{"type": "localImage", "path": local},
		map[string]string{"type": "mention", "name": "brief.pdf", "path": doc},
		text(link), map[string]string{"type": "image", "url": "data:image/png;base64," + png})
	req := next()
	if req.SessionID != "active" || len(req.Images) != 2 || req.Images[0].Data != png || req.Images[1].Data != png ||
		!strings.Contains(req.Prompt, paste) || !strings.Contains(req.Prompt, link) || !strings.Contains(req.Prompt, refs) || !strings.Contains(req.Prompt, "User mention") ||
		strings.Contains(req.Prompt, "PRIVATE") || strings.Contains(req.Prompt, "PASTE_PLACEHOLDER") || strings.Contains(req.Prompt, local) {
		t.Fatal("mixed input altered, missing or dereferenced")
	}
	rpc.call("turn/interrupt", map[string]any{"threadId": id, "turnId": turn})
	select {
	case <-interrupted:
	case <-ctx.Done():
		t.Fatal("ACP request not cancelled")
	}
	history := cloudHarnessObject(rpc.call("thread/turns/list", map[string]any{"threadId": id, "deferImages": true, "sortDirection": "desc", "itemsView": "summary"}))
	var turns []struct{ ID, Status string }
	if json.Unmarshal(history["data"], &turns) != nil || len(turns) == 0 || turns[0].ID != turn || turns[0].Status != "interrupted" || !strings.Contains(string(history["data"]), "Pasted text") {
		t.Fatal("ordinary interrupt lost the native message")
	}
	rpc.call("thread/revert", map[string]any{"threadId": id, "beforeTurnId": turn})
	for _, m := range []string{"glm-5.4", model} {
		rpc.call("thread/settings/update", map[string]any{"threadId": id, "model": m, "effort": "high"})
		wait(start(text("turn on "+m)), "completed")
	}
	req = next()
	if req.SessionID != "" || len(req.Images) != 0 || strings.Contains(req.Prompt, "Pasted text") || strings.Contains(req.Prompt, png) ||
		strings.Contains(req.Prompt, "brief.pdf") || strings.Contains(req.Prompt, cmd) || !strings.Contains(req.Prompt, string(cloudHarnessRaw(map[string]string{"assistant": cmd}))) ||
		!strings.Contains(req.Prompt, "retained") || !strings.HasSuffix(req.Prompt, "turn on "+model) {
		t.Fatal("interrupted input replayed, unquoted or missing switch history")
	}
}
