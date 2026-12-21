package codexdesktop

import (
	"bytes"
	"context"
	"crypto/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/jacobcxdev/cq/internal/antigravity"
)

// Only the child may fall back to HTTP. The parent must keep using its
// original socket for the tool results and the next user turn.
func TestGeminiInstalledParentWebSocket(t *testing.T) {
	exe := os.Getenv("CQ_DOTS_HARNESS_INSTALLED_CODEX")
	if !filepath.IsAbs(exe) {
		t.Skip("set CQ_DOTS_HARNESS_INSTALLED_CODEX")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 35*time.Second)
	defer cancel()
	home, cwd := t.TempDir(), t.TempDir()
	auth := catalogueTestDocument("child-ws-fixture", time.Now().Add(time.Hour).Unix())
	auth["auth_mode"] = "chatgpt"
	auth["last_refresh"] = time.Now().UTC().Format(time.RFC3339)
	catalogueTestWrite(t, filepath.Join(home, "auth.json"), auth)
	record := (&geminiEntry{Slug: geminiAstra, Name: geminiAstra, Default: "low", Efforts: []string{"low"}}).native()
	record["description"] = "Native parent"
	catalogueTestWrite(t, filepath.Join(home, "models_cache.json"), map[string]any{"models": []any{record}})
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte("[features.multi_agent_v2]\nenabled = true\nexpose_spawn_agent_model_overrides = true\n"), 0600); err != nil {
		t.Fatal(err)
	}
	private, assignment, proof, next := rand.Text(), rand.Text(), rand.Text(), rand.Text()
	spawn := geminiAction{id: "call_spawn", kind: "function_call", namespace: "collaboration", name: "spawn_agent", args: string(cloudHarnessRaw(map[string]string{
		"message": assignment, "task_name": "worker", "model": geminiPrefix + "gemini-helium", "reasoning_effort": "low", "fork_turns": "none",
	}))}
	wait := geminiAction{id: "call_wait", kind: "function_call", namespace: "collaboration", name: "wait_agent", args: `{"timeout_ms":10000}`, recipient: "/root"}
	var sockets, frames, runs atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/responses" {
			http.NotFound(w, r)
			return
		}
		if !websocket.IsWebSocketUpgrade(r) || r.Header.Get("X-Codex-Parent-Thread-Id") != "" ||
			!strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") || sockets.Add(1) != 1 {
			t.Error("expected one authenticated parent WebSocket and no upstream child requests")
			http.Error(w, "unexpected", http.StatusBadRequest)
			return
		}
		ws, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer ws.Close()
		ws.SetReadLimit(1 << 20)
		for {
			var frame cloudMessage
			if ws.ReadJSON(&frame) != nil {
				return
			}
			if cloudHarnessString(frame, "model") != geminiAstra {
				t.Error("child escaped to native socket")
				return
			}
			if string(frame["generate"]) == "false" {
				if ws.WriteJSON(map[string]any{"type": "response.completed", "response": map[string]any{"id": "pre-" + rand.Text(), "status": "completed", "output": []any{}}}) != nil {
					return
				}
				continue
			}
			events := switchEvents("done")
			action := func(call geminiAction) {
				item := call.item()
				events[1].(map[string]any)["item"] = item
				events[2].(map[string]any)["response"].(map[string]any)["output"] = []any{item}
			}
			switch frames.Add(1) {
			case 1:
				if !bytes.Contains(frame["input"], []byte(private)) {
					t.Error("missing first turn")
				}
				action(spawn)
			case 2:
				result, ok := spawn.output(bytes.NewReader(cloudHarnessRaw(frame)))
				if !ok || result.failure != "" || !strings.Contains(result.text, "/root/worker") {
					t.Error("missing child assignment result")
				}
				action(wait)
			case 3:
				result, ok := wait.output(bytes.NewReader(cloudHarnessRaw(frame)))
				if !ok || result.failure != "" || !strings.Contains(result.text, proof) {
					t.Error("missing child receipt")
				}
			case 4:
				if !bytes.Contains(frame["input"], []byte(next)) {
					t.Error("missing next parent turn")
				}
			default:
				t.Error("unexpected extra parent request")
				return
			}
			for _, event := range events {
				if err := ws.WriteJSON(event); err != nil {
					t.Error(err)
					return
				}
			}
		}
	}))
	defer upstream.Close()
	g := testGemini(t)
	g.models = func(context.Context, string, string) ([]antigravity.Model, error) {
		return []antigravity.Model{{ID: "gemini-helium-low", Name: "Gemini Helium (Low)"}}, nil
	}
	g.run = func(_ context.Context, _ string, req antigravity.Request, emit func(string) error) (string, error) {
		runs.Add(1)
		if req.Model != "gemini-helium-low" || !strings.HasSuffix(req.Prompt, assignment) ||
			strings.Contains(req.Instructions+req.Prompt+strings.Join(req.UserContext, ""), private) {
			t.Error("wrong child variant, assignment or private parent context")
		}
		return "child", emit(proof)
	}
	rpc, finish := geminiInstalledBridgeWithAgent(t, ctx, home, exe, upstream.URL, g)
	defer finish()
	rpc.call("model/list", map[string]any{"modelProvider": "openai"})
	id := cloudThreadID(rpc.call("thread/start", map[string]any{"model": geminiAstra, "cwd": cwd, "permissions": ":read-only", "approvalPolicy": "never"}))
	for _, text := range []string{private, next} {
		rpc.call("turn/start", map[string]any{"threadId": id, "input": []map[string]string{{"type": "text", "text": text}}})
		for {
			ev := rpc.next()
			if ev.Method != "turn/completed" || cloudThreadID(ev.Params) != id {
				continue
			}
			if status := cloudHarnessString(cloudHarnessObject(cloudHarnessObject(ev.Params)["turn"]), "status"); status != "completed" {
				t.Fatalf("parent turn %s", status)
			}
			break
		}
	}
	if sockets.Load() != 1 || frames.Load() != 4 || runs.Load() != 1 {
		t.Fatalf("sockets=%d parent frames=%d child runs=%d", sockets.Load(), frames.Load(), runs.Load())
	}
}
