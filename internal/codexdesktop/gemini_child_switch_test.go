package codexdesktop

import (
	"context"
	"crypto/rand"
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

func TestGeminiChildLargeEarlyAssignment(t *testing.T) {
	g := testGemini(t)
	g.display = testGeminiDisplay(t)
	g.nativeParents = map[string]geminiThread{"parent": {turn: "P", provider: "openai"}}
	g.observe([]byte(`{"method":"turn/started","params":{"threadId":"child","turn":{"id":"C"}}}`))
	text := "first " + strings.Repeat("🏁", 256<<10) + "last"
	content := []map[string]string{{"type": "text", "text": text}}
	g.observe(cloudHarnessRaw(map[string]any{"method": "item/completed", "params": map[string]any{
		"threadId": "child", "turnId": "C", "item": map[string]any{"type": "userMessage", "content": content},
	}}))
	if g.earlyChildren["child"].prompt != text || len(g.threads) != 0 {
		t.Fatal("lost large user input or bound before parent confirmation")
	}
}

func TestGeminiChildCompactStart(t *testing.T) {
	g := testGemini(t)
	g.display = testGeminiDisplay(t)
	c := &geminiCompact{ready: make(chan struct{})}
	g.threads = map[string]geminiThread{"child": {parent: "parent", path: "/root/child", model: geminiPrefix + "gemini-4-neon", nativeAssignment: true, compact: c, ticket: "compact-ticket"}}
	g.startTurn("child", "C")
	g.startTurn("child", "other")
	select {
	case <-c.ready:
	default:
		t.Fatal("child compaction did not receive native turn")
	}
	if c.turn != "C" || g.threads["child"].ticket != "compact-ticket" || len(g.display.children.active) != 0 {
		t.Fatal("child compact was rebound as a new assignment")
	}
}

func TestGeminiDirectChildTicket(t *testing.T) {
	const model = geminiPrefix + "gemini-4-neon"
	g := testGemini(t)
	d := testGeminiDisplay(t)
	g.display = d
	b := &cloudBridge{ctx: t.Context()}
	d.bindBridge(b)
	child := geminiThread{model: model, provider: "openai", parent: "parent"}
	rpc := geminiRPC{method: "turn/start", thread: "child", model: model, provider: "openai", effort: "low"}
	msg := cloudHarnessObject([]byte(`{"id":1,"method":"turn/start"}`))
	if _, _, err := g.prepareAgentTurn(cloudHarnessID(msg["id"]), msg, cloudMessage{}, child, rpc, "gemini-4-neon-low", geminiTask{Prompt: "direct"}, b); err != nil {
		t.Fatal(err)
	}
	ticket := g.threads["child"].ticket
	g.observe([]byte(`{"id":1,"result":{"turn":{"id":"C"}}}`))
	g.observe([]byte(`{"method":"turn/started","params":{"threadId":"child","turn":{"id":"C"}}}`))
	request := func() *http.Request {
		r := geminiDisplayRequest(t, d.baseURL(), "child", ticket)
		r.Header.Set("X-Codex-Parent-Thread-Id", "parent")
		r.Header.Set("X-Codex-Turn-Metadata", string(cloudHarnessRaw(map[string]string{
			"thread_id": "child", "parent_thread_id": "parent", "subagent_kind": "thread_spawn", "turn_id": "C", "model": model, "cq_acp_task": ticket,
		})))
		return r
	}
	for _, parents := range [][]string{nil, {"other"}, {"parent", "other"}} {
		r := request()
		r.Header.Del("X-Codex-Parent-Thread-Id")
		for _, parent := range parents {
			r.Header.Add("X-Codex-Parent-Thread-Id", parent)
		}
		geminiDisplayResponse(t, r, http.StatusNotFound)
	}
	for _, key := range []string{"parent_thread_id", "thread_id", "turn_id", "model", "subagent_kind", "cq_acp_task"} {
		r := request()
		meta := cloudHarnessObject([]byte(r.Header.Get("X-Codex-Turn-Metadata")))
		meta[key] = cloudHarnessRaw("different")
		r.Header.Set("X-Codex-Turn-Metadata", string(cloudHarnessRaw(meta)))
		geminiDisplayResponse(t, r, http.StatusNotFound)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.tasks[ticket] == nil || d.tasks[ticket].started || d.children.active["child"].ticket != ticket {
		t.Fatal("unrelated request consumed a direct child ticket")
	}
}

func TestGeminiChildSwitchEligibility(t *testing.T) {
	child := geminiThread{parent: "parent", provider: "openai", path: "/root/child"}
	rpc := geminiRPC{method: "turn/start", thread: "child", provider: child.provider}
	route := &cloudHarnessThread{id: rpc.thread, owned: true, subscriptions: map[string]bool{"stdio": true}, settings: cloudMessage{"modelProvider": cloudHarnessRaw(rpc.provider)}}
	h := &cloudHarness{b: &cloudBridge{ctx: t.Context()}, calls: make(map[string]chan cloudMessage), prefix: "cq-harness/child/", threads: map[string]*cloudHarnessThread{rpc.thread: route}}
	spawn := map[string]string{"parent_thread_id": child.parent, "agent_path": child.path}
	info := map[string]any{"id": rpc.thread, "modelProvider": rpc.provider, "ephemeral": false, "status": map[string]string{"type": "idle"},
		"source": map[string]any{"subAgent": map[string]any{"thread_spawn": spawn}}}
	h.b.local = &cloudLocal{input: cloudTestWriter{write: func(raw []byte) (int, error) {
		request := cloudHarnessObject(raw)
		if request.method() != "thread/read" || cloudThreadID(request["params"]) != rpc.thread {
			t.Fatal("unexpected mutation or lookup")
		}
		h.observe(cloudHarnessRaw(map[string]any{"id": request["id"], "result": map[string]any{"thread": info}}))
		return len(raw), nil
	}}}
	if !h.confirmIdleChild("stdio", rpc, child, nil) {
		t.Fatal("refused idle child")
	}
	for key, value := range map[string]any{"id": "other", "modelProvider": "other", "ephemeral": true, "status": map[string]string{"type": "active"}, "source": "vscode"} {
		before := info[key]
		info[key] = value
		if h.confirmIdleChild("stdio", rpc, child, nil) {
			t.Fatalf("ignored changed %s", key)
		}
		info[key] = before
	}
	for key, before := range spawn {
		spawn[key] = "other"
		if h.confirmIdleChild("stdio", rpc, child, nil) {
			t.Fatalf("ignored changed %s", key)
		}
		spawn[key] = before
	}
	for _, field := range []*string{&child.ticket, &child.turn, &child.assignment} {
		*field = "pending"
		if h.confirmIdleChild("stdio", rpc, child, nil) {
			t.Fatal("accepted an active child")
		}
		*field = ""
	}
	route.pendingTurns = 1
	if h.confirmIdleChild("stdio", rpc, child, nil) {
		t.Fatal("accepted pending work")
	}
	route.pendingTurns = 0
	rpc.method = "thread/resume"
	for _, params := range []string{`{"path":"other"}`, `{"history":[]}`} {
		if h.confirmIdleChild("stdio", rpc, child, cloudHarnessObject([]byte(params))) {
			t.Fatal("allowed client override of child identity")
		}
	}
}

// A selected child is a real Codex thread. Use the installed app-server with
// fake local endpoints to exercise a direct turn independently of the parent.
func TestGeminiInstalledChildModelSwitch(t *testing.T) {
	exe := os.Getenv("CQ_DOTS_HARNESS_INSTALLED_CODEX")
	if !filepath.IsAbs(exe) {
		t.Skip("requires installed Codex")
	}
	for _, tc := range []struct {
		name            string
		v2, nativeFirst bool
	}{{"v1/gemini", false, false}, {"v1/native", false, true}, {"v2", true, false}} {
		t.Run(tc.name, func(t *testing.T) {
			geminiInstalledChildModelSwitch(t, exe, tc.v2, tc.nativeFirst)
		})
	}
}

func geminiInstalledChildModelSwitch(t *testing.T, exe string, v2, nativeFirst bool) {
	const neon = geminiPrefix + "gemini-4-neon"
	const carbon = geminiPrefix + "gemini-4-carbon"
	const native = "gpt-5.6-luna"
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(fmt.Sprintf("[features]\nmulti_agent_v2=%t\n", v2)), 0600); err != nil {
		t.Fatal(err)
	}
	record := (&geminiEntry{Slug: native, Name: native, Default: "low", Efforts: []string{"low", "high"}}).native()
	record["description"] = "Native fixture"
	writeGeminiModelCache(t, filepath.Join(home, "models_cache.json"), cloudHarnessRaw(map[string]any{"models": []any{record}}))
	initial, wantCalls := neon, int32(1)
	if nativeFirst {
		initial, wantCalls = native, 2
	}
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || !strings.HasSuffix(r.URL.Path, "/responses") {
			w.WriteHeader(426)
			return
		}
		body, err := httputil.ReadBody(r.Body)
		prompt, reply := "direct native", "native receipt"
		if calls.Add(1) == 1 && nativeFirst {
			prompt, reply = "initial child", "first child receipt"
		}
		if err != nil || cloudHarnessString(cloudHarnessObject(body), "model") != native || !strings.Contains(string(body), prompt) {
			t.Error("unexpected native request")
		}
		switchReply(w, reply)
	}))
	defer upstream.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	g := testGemini(t)
	g.seal = (&proxy.Config{LocalToken: rand.Text()}).SealDesktopCompaction
	g.run = func(ctx context.Context, _ string, req antigravity.Request, emit func(string) error) (string, error) {
		switch {
		case strings.HasSuffix(req.Prompt, "start parent"):
			args := map[string]any{"message": "initial child", "fork_context": false}
			if nativeFirst {
				args["model"], args["reasoning_effort"] = native, "low"
			}
			if v2 {
				args = map[string]any{"task_name": "worker", "message": "initial child", "fork_turns": "none"}
			}
			created, err := geminiFixtureCall(ctx, req, "spawn_agent", args)
			if err != nil {
				return "", err
			}
			wait := map[string]any{"timeout_ms": 10000}
			if !v2 {
				wait["targets"] = []string{cloudHarnessString(cloudHarnessObject([]byte(created)), "agent_id")}
			}
			result, err := geminiFixtureCall(ctx, req, "wait_agent", wait)
			if err != nil || !strings.Contains(result, "child receipt") {
				return "", fmt.Errorf("child failed: %.150s %v", result, err)
			}
			return "parent", emit("parent receipt")
		case strings.HasSuffix(req.Prompt, "ask parent"):
			if _, err := geminiFixtureCall(ctx, req, "followup_task", map[string]any{"target": "/root/worker", "message": "continue working"}); err != nil {
				return "", err
			}
			result, err := geminiFixtureCall(ctx, req, "wait_agent", map[string]any{"timeout_ms": 10000})
			if err != nil || !strings.Contains(result, "child continued") {
				return "", fmt.Errorf("child follow-up failed: %.150s %v", result, err)
			}
			return "parent", emit("parent done")
		case strings.HasSuffix(req.Prompt, "continue working"):
			if req.SessionID != "child" || req.Model != "gemini-4-neon-low" {
				t.Error("rejected change broke parent follow-up")
			}
			return "child", emit("child continued")
		case strings.HasPrefix(req.Prompt, "Summarise the work"):
			if req.SessionID != "child" {
				t.Error("compacted a different conversation")
			}
			return "child", emit(string(cloudHarnessRaw(geminiCheckpoint{Goal: "collect receipts", State: "complete", Next: "done", Facts: []string{"native receipt"}})))
		case strings.HasPrefix(req.Prompt, "Keep this conversation checkpoint"):
			if req.SessionID != "" || !strings.Contains(req.Prompt, "native receipt") {
				t.Error("wrong child checkpoint")
			}
			return "short", emit(`["native receipt"]`)
		case strings.HasSuffix(req.Prompt, "after compact"):
			if req.SessionID != "short" || req.Model != "gemini-4-neon-low" {
				t.Error("did not resume the compacted child")
			}
			return "short", emit("done")
		case strings.HasSuffix(req.Prompt, "initial child"):
			return "child", emit("child receipt")
		case strings.HasSuffix(req.Prompt, "direct carbon"):
			if nativeFirst && (req.SessionID != "" || strings.Count(req.Prompt, "first child receipt") != 1) {
				t.Error("first switch to Gemini lost native child history")
			}
			if req.Model != "gemini-4-carbon-medium" || !nativeFirst && req.SessionID != "child" {
				t.Error("wrong model or lost session")
			}
			return "child", emit("carbon receipt")
		case strings.HasSuffix(req.Prompt, "direct neon"):
			if req.Model != "gemini-4-neon-low" || req.SessionID != "child" || strings.Count(req.Prompt, "native receipt") != 1 {
				t.Errorf("wrong ACP return model=%s session=%s native=%d", req.Model, req.SessionID, strings.Count(req.Prompt, "native receipt"))
			}
			// Read-only probe of native tool continuation. No subprocess is started.
			result, err := geminiFixtureCall(ctx, req, "write_stdin", map[string]any{"session_id": 999999, "chars": ""})
			if !strings.Contains(result, "999999") {
				t.Errorf("missing native response to unknown session: %.150s %v", result, err)
			}
			return "child", emit("neon receipt")
		}
		return "", fmt.Errorf("unexpected assignment")
	}
	rpc, finish := geminiInstalledBridgeWithAgent(t, ctx, home, exe, upstream.URL, g)
	defer finish()
	parent := cloudThreadID(rpc.call("thread/start", map[string]any{"model": neon, "cwd": t.TempDir(), "permissions": ":read-only", "approvalPolicy": "never"}))
	var child string
	wait := func(id, prompt string) {
		t.Helper()
		for {
			event := rpc.next()
			params := cloudHarnessObject(event.Params)
			if child == "" && event.Method == "turn/started" && cloudHarnessString(params, "threadId") != parent {
				child = cloudHarnessString(params, "threadId")
			}
			if event.Method == "turn/completed" && cloudHarnessString(params, "threadId") == id {
				result := cloudHarnessObject(params["turn"])
				if cloudHarnessString(result, "status") != "completed" {
					t.Fatalf("failed %s: %.300s", prompt, result["error"])
				}
				return
			}
		}
	}
	turn := func(id, model, effort, prompt string) {
		t.Helper()
		rpc.call("turn/start", map[string]any{"threadId": id, "model": model, "effort": effort, "input": []map[string]string{{"type": "text", "text": prompt}}})
		wait(id, prompt)
	}
	turn(parent, neon, "low", "start parent")
	if child == "" {
		t.Fatal("missing child")
	}
	reopened := rpc.call("thread/resume", map[string]any{"threadId": child, "excludeTurns": true})
	if cloudThreadID(reopened) != child || cloudHarnessString(cloudHarnessObject(reopened), "model") != initial {
		t.Fatal("lost child selection on resume")
	}
	if v2 {
		// Multi-agent v2 accepts work only from its parent. Verify Codex's
		// own rejection and that no attempted selection was committed.
		for _, step := range []struct{ method, model, effort string }{{"thread/settings/update", carbon, "medium"}, {"turn/start", carbon, "medium"}, {"turn/start", native, "low"}} {
			method := step.method
			params := map[string]any{"threadId": child, "model": step.model, "effort": step.effort}
			if method == "turn/start" {
				params["input"] = []map[string]string{{"type": "text", "text": "direct carbon"}}
			}
			rpc.id++
			if err := rpc.encoder.Encode(map[string]any{"method": method, "id": rpc.id, "params": params}); err != nil {
				t.Fatal(err)
			}
			for {
				event := rpc.next()
				if event.ID != rpc.id {
					continue
				}
				if !strings.Contains(string(event.Error), "multi-agent v2 sub-agents") {
					t.Fatalf("unexpected %s response: %s", method, event.Error)
				}
				break
			}
			g.mu.Lock()
			current := g.threads[child]
			g.mu.Unlock()
			if current.parent != parent || current.model != neon || current.ticket != "" {
				t.Fatal("rejected selection altered child")
			}
		}
		turn(parent, neon, "low", "ask parent")
		if calls.Load() != 0 {
			t.Fatal("attempted a rejected native turn")
		}
		return
	}
	for _, tc := range []struct{ model, effort, prompt string }{{carbon, "medium", "direct carbon"}, {native, "low", "direct native"}, {neon, "low", "direct neon"}} {
		rpc.call("thread/settings/update", map[string]string{"threadId": child, "model": tc.model, "effort": tc.effort})
		turn(child, tc.model, tc.effort, tc.prompt)
		g.mu.Lock()
		current := g.threads[child]
		g.mu.Unlock()
		if current.parent != parent || current.model != tc.model || current.effort != tc.effort || current.ticket != "" {
			t.Fatalf("wrong selection after %s", tc.model)
		}
	}
	rpc.call("thread/compact/start", map[string]any{"threadId": child})
	wait(child, "compact")
	turn(child, neon, "low", "after compact")
	if calls.Load() != wantCalls {
		t.Fatal("wrong native call count")
	}
}
