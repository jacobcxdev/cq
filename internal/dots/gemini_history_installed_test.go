package dots

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/antigravity"
	"github.com/jacobcxdev/cq/internal/httputil"
	"github.com/jacobcxdev/cq/internal/proxy"
)

// The previous provider runs a real harmless local tool. Its final answer
// deliberately omits the receipt, so a messages-only transfer cannot pass.
func TestGeminiHistoryInstalledToolHandoff(t *testing.T) {
	exe := os.Getenv("CQ_DOTS_HARNESS_INSTALLED_CODEX")
	if !filepath.IsAbs(exe) {
		t.Skip("requires installed Codex")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	home, cwd := t.TempDir(), t.TempDir()
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusUpgradeRequired)
			return
		}
		body, err := httputil.ReadBody(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		n := int(calls.Add(1))
		turn := (n + 1) / 2
		if n%2 == 0 {
			var response struct {
				Input []struct {
					Type   string
					Output json.RawMessage
				}
			}
			if json.Unmarshal(body, &response) != nil || len(response.Input) == 0 {
				t.Error("missing native response")
				return
			}
			last := response.Input[len(response.Input)-1]
			if last.Type != "function_call_output" || !strings.Contains(string(last.Output), fmt.Sprintf("receipt-%d", turn)) {
				t.Errorf("command result missing %d", turn)
			}
			switchReply(w, fmt.Sprintf("finished %d", turn))
			return
		}
		item := map[string]any{"type": "function_call", "call_id": fmt.Sprintf("call-%d", turn), "name": "exec_command", "status": "completed", "arguments": string(cloudHarnessRaw(map[string]any{"cmd": fmt.Sprintf("echo receipt-%d", turn)}))}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, ev := range []any{
			map[string]any{"type": "response.created", "response": map[string]any{"id": "exec", "status": "in_progress", "output": []any{}}},
			map[string]any{"type": "response.output_item.done", "output_index": 0, "item": item},
			map[string]any{"type": "response.completed", "response": map[string]any{"id": "exec", "status": "completed", "output": []any{item}}},
		} {
			fmt.Fprintf(w, "data: %s\n\n", cloudHarnessRaw(ev))
		}
	}))
	defer upstream.Close()
	const model = geminiPrefix + "gemini-4-neon"
	received := make(chan antigravity.Request, 2)
	cfg := &proxy.Config{LocalToken: rand.Text()}
	start := func() (*harnessInstalledRPC, func()) {
		g := testGemini(t)
		g.seal = cfg.SealDesktopCompaction
		g.run = func(_ context.Context, _ string, r antigravity.Request, emit func(string) error) (string, error) {
			if len(r.MCPServers) == 0 {
				if r.SessionID == "saved" {
					return r.SessionID, emit(`{"goal":"test","state":"ready","next":"switch","facts":["receipt-1"]}`)
				}
				if r.SessionID == "" && strings.Contains(r.Prompt, "receipt-1") {
					return "checkpoint", emit(`["receipt-1"]`)
				}
				t.Error("unexpected checkpoint")
			}
			received <- r
			if r.SessionID != "" {
				return r.SessionID, emit("resumed")
			}
			return "saved", emit("answer")
		}
		return geminiInstalledBridgeWithAgent(t, ctx, home, exe, upstream.URL, g)
	}
	rpc, finish := start()
	defer func() { finish() }()
	id := cloudThreadID(rpc.call("thread/start", map[string]any{"model": "gpt-6.3-astra", "cwd": cwd, "sandbox": "read-only", "approvalPolicy": "never", "historyMode": "paginated"}))
	wait := func(target string) string {
		t.Helper()
		for {
			m := rpc.next()
			if m.Method != "turn/completed" || cloudThreadID(m.Params) != target {
				continue
			}
			turn := cloudHarnessObject(cloudHarnessObject(m.Params)["turn"])
			if cloudHarnessString(turn, "status") != "completed" {
				t.Fatal("turn failed")
			}
			return cloudHarnessString(turn, "id")
		}
	}
	turn := func(target, prompt string) string {
		t.Helper()
		rpc.call("turn/start", map[string]any{"threadId": target, "input": []map[string]string{{"type": "text", "text": prompt}}})
		return wait(target)
	}
	next := func() antigravity.Request {
		t.Helper()
		select {
		case req := <-received:
			return req
		default:
			t.Fatal("missing Gemini handoff")
			return antigravity.Request{}
		}
	}
	var last string
	for i, slug := range []string{"gpt-6.3-astra", model, "glm-5.4", model} {
		if i != 0 {
			rpc.call("thread/settings/update", map[string]any{"threadId": id, "model": slug, "effort": "high"})
		}
		if i == 3 {
			finish()
			finish = func() {}
			rpc, finish = start()
			rpc.call("thread/resume", map[string]string{"threadId": id})
		}
		last = turn(id, fmt.Sprintf("input-%d", i))
		if i%2 == 0 {
			continue
		}
		req := next()
		if strings.Count(req.Prompt, fmt.Sprintf("receipt-%d", (i+1)/2)) != 1 || !strings.Contains(req.Prompt, fmt.Sprintf("finished %d", (i+1)/2)) ||
			strings.Contains(req.Prompt, "echo receipt") || i == 3 && (req.SessionID != "checkpoint" || strings.Contains(req.Prompt, "receipt-1") || strings.Contains(req.Prompt, "input-0")) {
			t.Errorf("tool receipt lost or private arguments sent on turn %d", i)
		}
		if i == 1 {
			rpc.call("thread/compact/start", map[string]string{"threadId": id})
			wait(id)
		}
	}
	fork := cloudThreadID(rpc.call("thread/fork", map[string]any{"threadId": id, "beforeTurnId": last, "excludeTurns": true, "sandbox": "read-only", "approvalPolicy": "never"}))
	rpc.call("thread/revert", map[string]any{"threadId": id, "beforeTurnId": last})
	for _, target := range []string{fork, id} {
		turn(target, "replacement")
		req := next()
		if req.SessionID != "" || strings.Contains(req.Prompt, "input-3") || strings.Contains(req.Prompt, "echo receipt") || strings.Count(req.Prompt, "receipt-2") != 1 {
			t.Errorf("bad retained history after branch or revert, old session=%t, removed=%t, exposed=%t, restored=%d", req.SessionID != "", strings.Contains(req.Prompt, "input-3"), strings.Contains(req.Prompt, "echo receipt"), strings.Count(req.Prompt, "receipt-2"))
		}
	}
	if calls.Load() != 4 {
		t.Fatal("unexpected upstream replay")
	}
}
