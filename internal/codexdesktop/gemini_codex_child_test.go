package codexdesktop

import (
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
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/antigravity"
	"github.com/jacobcxdev/cq/internal/httputil"
	"github.com/jacobcxdev/cq/internal/proxy"
)

const geminiAstra = "gpt-6.3-astra"

func geminiFixtureCall(ctx context.Context, req antigravity.Request, name string, arguments any) (string, error) {
	if len(req.MCPServers) != 1 {
		return "", errors.New("missing CQ server")
	}
	url, _ := req.MCPServers[0]["url"].(string)
	if !strings.HasPrefix(url, "http://127.0.0.1:") {
		return "", errors.New("expected local CQ server")
	}
	body := cloudHarnessRaw(map[string]any{"jsonrpc": "2.0", "id": rand.Text(), "method": "tools/call", "params": map[string]any{"name": name, "arguments": arguments}})
	r, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	r.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	data, err := httputil.ReadBody(resp.Body)
	var v struct {
		Result struct {
			IsError bool
			Content []struct{ Text string }
		}
	}
	if err != nil || resp.StatusCode != 200 || json.Unmarshal(data, &v) != nil || len(v.Result.Content) != 1 {
		return "", fmt.Errorf("invalid reply to %s", name)
	}
	if v.Result.IsError {
		return "", fmt.Errorf("%s: %s", name, v.Result.Content[0].Text)
	}
	return v.Result.Content[0].Text, nil
}

func geminiFixtureSpawn(ctx context.Context, req antigravity.Request, args map[string]any) (string, error) {
	args["fork_context"] = false
	spawned, err := geminiFixtureCall(ctx, req, "spawn_agent", args)
	if err != nil {
		return "", err
	}
	id := cloudHarnessString(cloudHarnessObject([]byte(spawned)), "agent_id")
	if id == "" {
		return "", fmt.Errorf("spawn failed: %.160s", spawned)
	}
	return geminiFixtureCall(ctx, req, "wait_agent", map[string]any{"targets": []string{id}, "timeout_ms": 120000})
}

// Exercise the installed app-server with an isolated home, synthetic Gemini
// and a loopback Responses fixture. Neither provider needs a live account.
func TestGeminiInstalledAstraAndMailbox(t *testing.T) {
	exe := os.Getenv("CQ_DOTS_HARNESS_INSTALLED_CODEX")
	if !filepath.IsAbs(exe) {
		t.Skip("requires the installed Codex app server")
	}
	for _, mode := range []string{"multi_agent_v1", "collaboration"} {
		for _, child := range []struct{ model, effort string }{
			{geminiAstra, "max"}, {"gpt-5.6-luna", "high"}, {"glm-5.4", "high"}, {"grok-4.7", "xhigh"},
		} {
			t.Run(mode+"/"+child.model, func(t *testing.T) {
				geminiChildAndMailbox(t, exe, mode == "collaboration", child.model, child.effort, false, false, false)
			})
		}
	}
}

func TestGeminiInstalledChildDuringCommentary(t *testing.T) {
	exe := os.Getenv("CQ_DOTS_HARNESS_INSTALLED_CODEX")
	if !filepath.IsAbs(exe) {
		t.Skip("requires the installed Codex app server")
	}
	geminiChildAndMailbox(t, exe, true, geminiAstra, "high", true, false, false)
}

func TestGeminiInstalledNativeChildCompaction(t *testing.T) {
	exe := os.Getenv("CQ_DOTS_HARNESS_INSTALLED_CODEX")
	if !filepath.IsAbs(exe) {
		t.Skip("requires the installed Codex app server")
	}
	t.Run("same", func(t *testing.T) { geminiChildAndMailbox(t, exe, true, geminiAstra, "xhigh", false, true, false) })
	t.Run("cold", func(t *testing.T) { geminiChildAndMailbox(t, exe, true, geminiAstra, "xhigh", false, true, true) })
}

func geminiChildAndMailbox(t *testing.T, exe string, collaboration bool, child, effort string, duringCommentary, compact, cold bool) {
	childDone := make(chan struct{}, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 95*time.Second)
	defer cancel()
	home := t.TempDir()
	auth := catalogueTestDocument("child-fixture", time.Now().Add(time.Hour).Unix())
	auth["auth_mode"] = "chatgpt"
	auth["last_refresh"] = time.Now().UTC().Format(time.RFC3339)
	catalogueTestWrite(t, filepath.Join(home, "auth.json"), auth)
	wantAuth := "Bearer " + auth["tokens"].(map[string]any)["access_token"].(string)
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(fmt.Sprintf("[features]\nmulti_agent_v2=%t\n", collaboration)), 0o600); err != nil {
		t.Fatal(err)
	}
	cwd, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const hidden, disabled = "gpt-hidden", "gpt-disabled"
	var records []map[string]any
	for _, slug := range []string{geminiAstra, "gpt-5.6-luna", "glm-5.4", "grok-4.7", hidden, disabled} {
		levels := []string{"low", "medium", "high"}
		if slug == geminiAstra {
			levels = append(levels, "xhigh", "max", "ultra", "persistent")
		} else if slug == "grok-4.7" {
			levels = append(levels, "xhigh")
		}
		record := (&geminiEntry{Slug: slug, Name: slug, Default: "medium", Efforts: levels}).native()
		record["description"], record["base_instructions"] = "Fixture "+slug, "Test instructions for "+slug
		if slug == hidden {
			record["visibility"] = "hide"
		} else if slug == disabled {
			record["supported_in_api"] = false
		}
		records = append(records, record)
	}
	writeGeminiModelCache(t, filepath.Join(home, "models_cache.json"), cloudHarnessRaw(map[string]any{"models": records}))
	proof, receipt, question := rand.Text(), rand.Text(), "Run delegated test "+rand.Text()
	follow, confirmation := "Continue test "+rand.Text(), rand.Text()

	var calls, compactions atomic.Int32
	var coldReady atomic.Bool
	// The cold case fails during the initial compact, before the first
	// answer. Its first post-checkpoint reply is already the follow-up.
	finalCall := int32(3)
	if cold {
		finalCall = 2
	}
	var failedCompact atomic.Bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || !strings.HasSuffix(r.URL.Path, "/responses") {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != wantAuth {
			t.Error("native child missing the signed-in caller at the local CQ proxy")
		}
		data, err := httputil.ReadBody(r.Body)
		req := cloudHarnessObject(data)
		model := cloudHarnessString(req, "model")
		if trigger, triggerErr := proxy.DesktopCompactionTrigger(data); trigger {
			if cold && !coldReady.Load() {
				failedCompact.Store(true)
				http.NotFound(w, r)
				return
			}
			if err != nil || triggerErr != nil || !compact || calls.Load() != 1 || compactions.Add(1) != 1 || model != child || !bytes.Contains(data, []byte(question)) || bytes.Contains(data, []byte(receipt)) {
				t.Error("unexpected child compaction")
				http.Error(w, "rejected", 400)
				return
			}
			item := map[string]any{"type": "compaction", "id": "cmp_fixture", "encrypted_content": "opaque-test-checkpoint"}
			w.Header().Set("Content-Type", "text/event-stream")
			for _, event := range []any{
				map[string]any{"type": "response.created", "response": map[string]any{"id": "resp_cmp", "status": "in_progress", "output": []any{}}},
				map[string]any{"type": "response.output_item.added", "output_index": 0, "item": item},
				map[string]any{"type": "response.output_item.done", "output_index": 0, "item": item},
				map[string]any{"type": "response.completed", "response": map[string]any{"id": "resp_cmp", "status": "completed", "output": []any{item}}},
			} {
				fmt.Fprintf(w, "data: %s\n\n", cloudHarnessRaw(event))
			}
			return
		}
		level := cloudHarnessString(cloudHarnessObject(req["reasoning"]), "effort")
		if err != nil || model != child || level != effort || !bytes.Contains(data, []byte(question)) || bytes.Contains(data, []byte(receipt)) {
			t.Errorf("unexpected child request: model=%q effort=%q assignment=%t parent receipt=%t", model, level, bytes.Contains(data, []byte(question)), bytes.Contains(data, []byte(receipt)))
			http.Error(w, "rejected", 429)
			return
		}
		n := calls.Add(1)
		if compact && n > 1 && (compactions.Load() != 1 || !bytes.Contains(req["input"], []byte("opaque-test-checkpoint"))) {
			t.Error("native child lost the compaction checkpoint")
		}
		if collaboration {
			var items []struct {
				Type    string
				Content json.RawMessage
			}
			if json.Unmarshal(req["input"], &items) != nil {
				t.Error("invalid child input")
			}
			var messages []string
			for _, item := range items {
				if item.Type != "agent_message" {
					continue
				}
				var parts []struct{ Type, Text string }
				if json.Unmarshal(item.Content, &parts) != nil {
					t.Error("invalid agent message")
				}
				for _, part := range parts {
					if part.Type != "input_text" {
						t.Errorf("plain ACP assignment was labelled %q", part.Type)
					}
					messages = append(messages, part.Text)
				}
			}
			delivered := strings.Join(messages, "\n")
			if strings.Count(delivered, question) != 1 || n == finalCall && strings.Count(delivered, follow) != 1 {
				t.Error("missing clear initial assignment or follow-up")
			}
		}
		reply := proof
		if n == finalCall {
			if !bytes.Contains(data, []byte(follow)) || !cold && !bytes.Contains(data, []byte(proof)) {
				t.Error("child follow-up lost assignment or prior response")
			}
			reply = confirmation
		}
		item := map[string]any{"id": fmt.Sprint("msg_child_", n), "type": "message", "role": "assistant", "status": "completed", "content": []map[string]any{{"type": "output_text", "text": reply, "annotations": []any{}}}}
		if n == 1 {
			item = map[string]any{"id": "fc_child", "type": "custom_tool_call", "name": "apply_patch", "input": "*** Begin Patch\n*** Add File: child.txt\n+done\n*** End Patch\n", "call_id": "call_child", "status": "completed"}
		}
		id := fmt.Sprint("resp_child_", n)
		completed := map[string]any{"id": id, "status": "completed", "output": []any{item}}
		if compact && n == 1 {
			// Cross the inherited ACP display limit with synthetic usage only.
			completed["usage"] = map[string]int{"input_tokens": 1 << 30, "output_tokens": 50, "total_tokens": 1<<30 + 50}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, event := range []any{
			map[string]any{"type": "response.created", "response": map[string]any{"id": id, "status": "in_progress", "output": []any{}}},
			map[string]any{"type": "response.output_item.done", "output_index": 0, "item": item},
			map[string]any{"type": "response.completed", "response": completed},
		} {
			fmt.Fprintf(w, "data: %s\n\n", cloudHarnessRaw(event))
		}
	}))
	defer upstream.Close()
	g := testGemini(t)
	model, parentEffort := geminiPrefix+"gemini-helium", "low"
	orchestrator := collaboration && child == geminiAstra
	if orchestrator {
		model, parentEffort = geminiPrefix+"gemini-pro-orchestrator-neon", "xhigh"
	}
	g.models = func(context.Context, string, string) ([]antigravity.Model, error) {
		return []antigravity.Model{
			{ID: "gemini-helium-low", Name: "Gemini Helium (Low)"},
			{ID: "gemini-pro-orchestrator", Name: "Orchestrator (Carbon)"},
			{ID: "gemini-pro-orchestrator-neon", Name: "Orchestrator (Neon)"},
			{ID: "gemini-4-neon-xhigh", Name: "Gemini Neon (XHigh)"},
			{ID: "gemini-4-hydrogen-high", Name: "Gemini Hydrogen (High)"},
		}, nil
	}
	g.run = func(ctx context.Context, _ string, req antigravity.Request, emit func(string) error) (string, error) {
		if orchestrator && (req.Orchestrator.Planner != "gemini-4-neon-xhigh" || req.Orchestrator.Executor != "gemini-4-hydrogen-high") {
			return "", errors.New("wrong Orchestrator parent")
		}
		call := func(name string, args map[string]any) string {
			output, err := geminiFixtureCall(ctx, req, name, args)
			if err != nil {
				t.Error(err)
			}
			return output
		}
		if cold && strings.HasSuffix(req.Prompt, "Resume fixture") {
			call("followup_task", map[string]any{"target": "/root/worker", "message": follow})

			return "fixture", emit(call("wait_agent", map[string]any{"timeout_ms": 30000}))
		}
		choices := call("list_agent_models", map[string]any{})
		if !strings.Contains(choices, "`"+child+"`") || !strings.Contains(choices, "max, ultra, persistent") || strings.Contains(choices, hidden) || strings.Contains(choices, disabled) {
			t.Errorf("unexpected list_agent_models result: %.800s", choices)
			return "", errors.New("wrong model list")
		}
		args := map[string]any{"message": question, "fork_context": false}
		key, send := "agent_id", "send_input"
		if collaboration {
			args = map[string]any{"message": question, "task_name": "worker", "fork_turns": "none"}
			key, send = "task_name", "followup_task"
		}
		for _, unavailable := range []string{hidden, disabled, "missing-child"} {
			args["model"] = unavailable
			if out := call("spawn_agent", args); !strings.Contains(out, "Unknown model") || !strings.Contains(out, unavailable) {
				t.Errorf("unexpected response for unavailable child %s: %.160s", unavailable, out)
				return "", errors.New("invalid model accepted")
			}
		}
		args["model"], args["reasoning_effort"] = "gpt-5.6-luna", "max"
		if out := call("spawn_agent", args); !strings.Contains(out, "not supported") || !strings.Contains(out, "max") {
			t.Errorf("unexpected response for unsupported effort: %.160s", out)
			return "", errors.New("invalid effort accepted")
		}
		mail := call("send_message_to_thread", map[string]any{"threadId": "receiver", "prompt": "hello"})
		args["model"], args["reasoning_effort"] = child, effort
		spawned := call("spawn_agent", args)
		id := cloudHarnessString(cloudHarnessObject([]byte(spawned)), key)
		if id == "" {
			t.Errorf("spawn failed: %.180s", spawned)
			return "", errors.New("missing child")
		}
		wait := map[string]any{"timeout_ms": 30000}
		if !collaboration {
			wait["targets"] = []string{id}
		}
		var answer string
		if duringCommentary {
			// A child finishing before a public progress item causes Codex
			// to replace the open SSE stream with a mailbox continuation.
			select {
			case <-childDone:
			case <-ctx.Done():
				return "", ctx.Err()
			}
			call("report_progress", map[string]any{"message": "Checking the delegated result."})
			select {
			case reply := <-req.Steer:
				answer = reply.Prompt
			case <-ctx.Done():
				return "", ctx.Err()
			}
			if strings.Count(answer, proof) != 1 || strings.Contains(answer, question) {
				return "", errors.New("misdelivered child reply")
			}
		} else {
			answer = call("wait_agent", wait)
		}
		if cold {
			return "fixture", emit(mail + " interrupted")
		}
		if !strings.Contains(answer, proof) {
			t.Errorf("child did not complete: %.180s", answer)
			return "", errors.New("child failed")
		}
		call(send, map[string]any{"target": id, "message": follow})
		return "fixture", emit(mail + " " + answer + " " + call("wait_agent", wait))
	}
	rpc, finish := geminiInstalledBridgeWithAgent(t, ctx, home, exe, upstream.URL, g)
	defer func() { finish() }()
	start := rpc.call("thread/start", map[string]any{"model": model, "cwd": cwd, "permissions": ":workspace", "approvalPolicy": "on-request", "approvalsReviewer": "user", "dynamicTools": geminiMailboxSpec()})
	thread := cloudThreadID(start)
	if thread == "" || cloudHarnessString(cloudHarnessObject(start), "modelProvider") != "openai" {
		t.Fatal("wrong provider")
	}
	rpc.call("turn/start", map[string]any{"threadId": thread, "model": model, "effort": parentEffort, "input": []map[string]string{{"type": "text", "text": "Run fixture"}}})
	var output strings.Builder
	var mailed, spawned, approved, resumed bool
	var worker string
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
		case "item/fileChange/requestApproval":
			// Windows can require confirmation for the single fixture patch.
			// Reject any other action, a session grant, or a parent request.
			owner := cloudHarnessString(params, "threadId")
			if approved || !mailed || calls.Load() != 1 || owner == "" || owner == thread ||
				cloudHarnessString(params, "itemId") != "call_child" || cloudHarnessString(params, "grantRoot") != "" {
				t.Fatal("unexpected file approval")
			}
			approved = true
			if err := rpc.encoder.Encode(map[string]any{"id": msg["id"], "result": map[string]string{"decision": "accept"}}); err != nil {
				t.Fatal(err)
			}
		case "mcpServer/elicitation/request":
			t.Fatal("duplicate approval")
		case "item/completed":
			item := cloudHarnessObject(params["item"])
			legacy := cloudHarnessString(item, "type") == "collabAgentToolCall" && cloudHarnessString(item, "tool") == "spawnAgent" && cloudHarnessString(item, "status") == "completed"
			activity := cloudHarnessString(item, "type") == "subAgentActivity" && cloudHarnessString(item, "kind") == "started"
			if activity {
				worker = cloudHarnessString(item, "agentThreadId")
			}
			if cold && resumed && cloudHarnessString(item, "type") == "subAgentActivity" && (worker == "" || cloudHarnessString(item, "agentThreadId") != worker) {
				t.Fatal("follow-up changed child identity")
			}
			if legacy || activity {
				if spawned || cloudHarnessString(item, "model") != child || cloudHarnessString(item, "reasoningEffort") != effort {
					t.Fatal("duplicate spawn or wrong native child model or effort")
				}
				spawned = true
			}
		case "item/tool/call":
			args := cloudHarnessObject(params["arguments"])
			if mailed || cloudHarnessString(params, "threadId") != thread || cloudHarnessString(params, "namespace") != "codex_app" || cloudHarnessString(params, "tool") != "send_message_to_thread" || cloudHarnessString(args, "threadId") != "receiver" || cloudHarnessString(args, "prompt") != "hello" {
				t.Fatal("unexpected mailbox call")
			}
			mailed = true
			if err := rpc.encoder.Encode(map[string]any{"id": msg["id"], "result": map[string]any{"success": true, "contentItems": []any{map[string]string{"type": "inputText", "text": receipt}}}}); err != nil {
				t.Fatal(err)
			}
		case "turn/completed":
			if cloudHarnessString(params, "threadId") != thread {
				if duringCommentary && calls.Load() == 2 {
					childDone <- struct{}{}
				}
				continue
			}
			if cold && !resumed {
				// Reopen only the parent. Codex owns the original child, whose first
				// request after followup_task must compact before doing more work.
				if calls.Load() != 1 || !failedCompact.Load() {
					t.Fatalf("initial failure not reproduced: calls=%d compactions=%d", calls.Load(), compactions.Load())
				}
				finish()
				next := testGemini(t)
				next.models, next.run = g.models, g.run
				rpc, finish = geminiInstalledBridgeWithAgent(t, ctx, home, exe, upstream.URL, next)
				rpc.call("thread/resume", map[string]any{"threadId": thread, "model": model, "cwd": cwd})
				resumed = true
				coldReady.Store(true)
				rpc.call("turn/start", map[string]any{"threadId": thread, "model": model, "effort": parentEffort, "input": []map[string]string{{"type": "text", "text": "Resume fixture"}}})
				continue
			}
			if !mailed || !spawned || calls.Load() != finalCall || !strings.Contains(output.String(), receipt) || !cold && !strings.Contains(output.String(), proof) || !strings.Contains(output.String(), confirmation) {
				t.Fatalf("mailbox=%v spawned=%v calls=%d receipt=%v proof=%v confirmation=%v", mailed, spawned, calls.Load(), strings.Contains(output.String(), receipt), strings.Contains(output.String(), proof), strings.Contains(output.String(), confirmation))
			}
			if data, err := os.ReadFile(filepath.Join(cwd, "child.txt")); err != nil || strings.TrimSpace(string(data)) != "done" {
				t.Fatal("workspace edit missing")
			}
			return
		default:
			if len(msg["id"]) != 0 {
				t.Fatalf("unexpected RPC %s", msg.method())
			}
		}
	}
}

func TestGeminiInstalledThreadPicker(t *testing.T) {
	exe := os.Getenv("CQ_DOTS_HARNESS_INSTALLED_CODEX")
	if !filepath.IsAbs(exe) {
		t.Skip("requires installed Codex")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	defer cancel()
	rpc, finish := geminiInstalledBridgeWithAgent(t, ctx, t.TempDir(), exe, "http://127.0.0.1:1", testGemini(t))
	defer finish()
	model := geminiPrefix + "gemini-4-neon"
	rpc.call("thread/start", map[string]any{"model": model, "cwd": t.TempDir()})
	type row struct {
		Model     string
		IsDefault bool
	}
	list := func(params map[string]any) []row {
		t.Helper()
		var models struct{ Data []row }
		if json.Unmarshal(rpc.call("model/list", params), &models) != nil || len(models.Data) == 0 {
			t.Fatal("thread picker has no models")
		}
		return models.Data
	}
	native, scoped := list(map[string]any{}), list(map[string]any{"modelProvider": "openai"})
	if !slices.Equal(scoped, native) || !slices.Contains(scoped, row{Model: model}) ||
		!slices.ContainsFunc(scoped, func(m row) bool { return strings.HasPrefix(m.Model, "gpt-") }) {
		t.Fatalf("Gemini thread cannot switch across the native catalogue: scoped=%v native=%v", scoped, native)
	}
}

func TestGeminiInstalledNativeTree(t *testing.T) {
	exe := os.Getenv("CQ_DOTS_HARNESS_INSTALLED_CODEX")
	if !filepath.IsAbs(exe) {
		t.Skip("requires installed Codex")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Second)
	defer cancel()
	home := t.TempDir()
	cwd, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	g := testGemini(t)
	var received, followed atomic.Bool
	g.run = func(ctx context.Context, _ string, req antigravity.Request, emit func(string) error) (string, error) {
		switch {
		case strings.HasSuffix(req.Prompt, "leaf work"):
			return "leaf", emit("leaf result")
		case strings.HasSuffix(req.Prompt, "more work"):
			if req.SessionID != "branch" {
				t.Error("lost independent child session")
			}
			followed.Store(true)
			return "branch", emit("follow-up complete")
		case strings.HasSuffix(req.Prompt, "branch work"):
			result, err := geminiFixtureSpawn(ctx, req, map[string]any{"message": "leaf work"})
			if err != nil || !strings.Contains(result, "leaf result") {
				t.Errorf("nesting: %.200s %v", result, err)
				return "", errors.New("missing leaf")
			}
			return "branch", emit("branch result")
		case strings.HasSuffix(req.Prompt, "top work"):
			call := func(name string, args map[string]any) string {
				result, err := geminiFixtureCall(ctx, req, name, args)
				if err != nil {
					t.Error(name, err)
				}
				return result
			}
			result := call("spawn_agent", map[string]any{"message": "branch work", "fork_context": false})
			id := cloudHarnessString(cloudHarnessObject([]byte(result)), "agent_id")
			if id == "" {
				t.Errorf("missing child: %.160s", result)
				return "", errors.New("missing child")
			}
			wait := map[string]any{"targets": []string{id}, "timeout_ms": 30000}
			if result = call("wait_agent", wait); !strings.Contains(result, "branch result") {
				t.Errorf("wait: %.200s", result)
				return "", errors.New("child not finished")
			}
			received.Store(true)
			call("send_input", map[string]any{"target": id, "message": "more work"})
			if result = call("wait_agent", wait); !strings.Contains(result, "follow-up complete") {
				t.Errorf("follow-up: %.200s", result)
			}
			call("close_agent", map[string]any{"target": id})
			return "parent", emit("finished")
		default:
			t.Error("unexpected delegated input")
			return "", errors.New("unexpected input")
		}
	}
	rpc, finish := geminiInstalledBridgeWithAgent(t, ctx, home, exe, "http://127.0.0.1:1", g)
	defer finish()
	start := rpc.call("thread/start", map[string]any{"model": geminiPrefix + "gemini-4-neon", "cwd": cwd, "permissions": ":workspace", "approvalPolicy": "on-request", "config": map[string]any{"agents.max_depth": 2}})
	id := cloudThreadID(start)
	rpc.call("turn/start", map[string]any{"threadId": id, "effort": "low", "input": []map[string]string{{"type": "text", "text": "top work"}}})
	seen := map[string]bool{}
	spawned, closed := 0, false
	for {
		var msg cloudMessage
		if err := rpc.decoder.Decode(&msg); err != nil {
			t.Fatal(err)
		}
		params := cloudHarnessObject(msg["params"])
		tid := cloudHarnessString(params, "threadId")
		switch msg.method() {
		case "turn/started":
			seen[tid] = true
		case "item/completed":
			item := cloudHarnessObject(params["item"])
			if cloudHarnessString(item, "type") != "collabAgentToolCall" {
				continue
			}
			tool := cloudHarnessString(item, "tool")
			t.Logf("native %s %s", tool, cloudHarnessString(item, "status"))
			if tool == "spawnAgent" {
				spawned++
			}
			if tool == "closeAgent" {
				closed = true
			}
		case "turn/completed":
			if tid == id {
				if len(seen) != 3 || spawned != 2 || !closed || !received.Load() || !followed.Load() || cloudHarnessString(cloudHarnessObject(params["turn"]), "status") != "completed" {
					t.Fatalf("threads=%d spawned=%d closed=%t received=%t followed=%t", len(seen), spawned, closed, received.Load(), followed.Load())
				}
				return
			}
		}
	}
}

func TestGeminiNativeChildEventOrdering(t *testing.T) {
	g := testGemini(t)
	if err := g.discover(t.Context()); err != nil {
		t.Fatal(err)
	}
	g.display = testGeminiDisplay(t)
	g.display.bindBridge(&cloudBridge{ctx: t.Context()})
	ticket, err := g.display.register("parent", func(context.Context, func(string) error, geminiNative) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	g.display.tasks[ticket].waiting = &geminiAction{name: "spawn_agent"}
	g.threads = map[string]geminiThread{"parent": {turn: "P", model: geminiPrefix + "gemini-4-neon", ticket: ticket}}
	send := func(s string) {
		if !bytes.Equal(g.observe([]byte(s)), []byte(s)) {
			t.Fatal("native notification was hidden")
		}
	}
	send(`{"method":"turn/started","params":{"threadId":"child","turn":{"id":"C"}}}`)
	input := `{"method":"item/completed","params":{"threadId":"child","turnId":"C","item":{"type":"userMessage","content":[{"type":"text","text":"test"}]}}}`
	send(strings.Replace(input, `"C"`, `"other"`, 1))
	send(strings.Replace(input, `"type":"text"`, `"type":"localImage"`, 1))
	if g.earlyChildren["child"].prompt != "" {
		t.Fatal("accepted a foreign turn or a local path")
	}
	send(input)
	if len(g.threads) != 1 {
		t.Fatal("accepted unconfirmed child")
	}
	send(`{"method":"item/completed","params":{"threadId":"parent","turnId":"P","item":{"type":"collabAgentToolCall","tool":"spawnAgent","senderThreadId":"parent","receiverThreadIds":["child"],"model":"cq-agy-gemini-4-neon","reasoningEffort":"low","status":"completed"}}}`)
	first := g.threads["child"]
	if first.turn != "C" || first.ticket == "" || first.ticket == ticket {
		t.Fatal("early child start lost")
	}
	send(input)
	send(`{"method":"turn/completed","params":{"threadId":"child","turn":{"id":"stale"}}}`)
	if g.threads["child"].ticket != first.ticket {
		t.Fatal("replaced active child")
	}
	send(`{"method":"turn/completed","params":{"threadId":"child","turn":{"id":"C"}}}`)
	if g.threads["child"].ticket != "" || len(g.display.children.active) != 0 {
		t.Fatal("child task leaked")
	}
	send(`{"method":"turn/started","params":{"threadId":"cancelled","turn":{"id":"D"}}}`)
	send(`{"method":"turn/completed","params":{"threadId":"cancelled","turn":{"id":"D"}}}`)
	send(`{"method":"turn/started","params":{"threadId":"closed","turn":{"id":"E"}}}`)
	send(`{"method":"thread/closed","params":{"threadId":"closed"}}`)
	if len(g.earlyChildren) != 0 {
		t.Fatal("retained unconfirmed child after the turn ended")
	}
}

func TestGeminiCollaborationEarlyTurn(t *testing.T) {
	g := testGemini(t)
	if err := g.discover(t.Context()); err != nil {
		t.Fatal(err)
	}
	d := testGeminiDisplay(t)
	g.display = d
	d.bindBridge(&cloudBridge{ctx: t.Context()})
	ticket, err := d.register("parent", func(context.Context, func(string) error, geminiNative) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	g.threads = map[string]geminiThread{"parent": {turn: "P", model: geminiPrefix + "gemini-4-neon", ticket: ticket}}
	d.tasks[ticket].assignments = map[string]*geminiAction{
		"spawn":  {name: "spawn_agent", args: `{"message":"delegated"}`},
		"follow": {name: "followup_task", args: `{"message":"next"}`},
	}
	g.observe([]byte(`{"method":"turn/started","params":{"threadId":"child","turn":{"id":"C"}}}`))
	g.observe([]byte(`{"method":"item/completed","params":{"threadId":"parent","turnId":"P","item":{"type":"subAgentActivity","id":"unknown","kind":"started","agentThreadId":"child","agentPath":"/root/test","model":"cq-agy-gemini-4-neon","reasoningEffort":"low"}}}`))
	if len(g.threads) != 1 || len(d.children.active) != 0 {
		t.Fatal("accepted unconfirmed child")
	}
	g.observe([]byte(`{"method":"item/completed","params":{"threadId":"parent","turnId":"P","item":{"type":"subAgentActivity","id":"spawn","kind":"started","agentThreadId":"child","agentPath":"/root/test","model":"cq-agy-gemini-4-neon","reasoningEffort":"low"}}}`))
	first := d.children.active["child"]
	if first.parent != "parent" || first.turn != "C" || first.ticket == "" || first.ticket == ticket {
		t.Fatal("early collaboration start lost")
	}
	g.observe([]byte(`{"method":"turn/completed","params":{"threadId":"child","turn":{"id":"C"}}}`))
	g.observe([]byte(`{"method":"turn/started","params":{"threadId":"child","turn":{"id":"D"}}}`))
	g.observe([]byte(`{"method":"item/completed","params":{"threadId":"parent","turnId":"P","item":{"type":"subAgentActivity","id":"follow","kind":"interacted","agentThreadId":"child","agentPath":"/root/test"}}}`))
	second := d.children.active["child"]
	if second.turn != "D" || second.ticket == "" || second.ticket == first.ticket {
		t.Fatal("early follow-up lost")
	}
}

func TestGeminiAstraBoundary(t *testing.T) {
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") != "Bearer synthetic" || r.URL.Path != "/responses" {
			t.Error("unexpected request")
		}
		w.WriteHeader(200)
	}))
	defer upstream.Close()
	d := testGeminiDisplay(t)
	d.bindBridge(&cloudBridge{deps: cloudStdioDependencies{environment: []string{"OPENAI_BASE_URL=" + upstream.URL}}})
	d.children.active["child"] = geminiChildBinding{parent: "parent", turn: "T", model: geminiAstra}
	for _, tc := range []struct {
		parent, turn, model string
		status              int
	}{
		{"other", "T", geminiAstra, 404}, {"parent", "old", geminiAstra, 404}, {"parent", "T", "wrong", 400}, {"parent", "T", geminiAstra, 200},
	} {
		r := httptest.NewRequest("POST", d.path+"/responses", strings.NewReader(fmt.Sprintf(`{"model":%q}`, tc.model)))
		r.Host = d.host
		r.Header.Set("Cookie", "synthetic")
		r.Header.Set("Authorization", "Bearer synthetic")
		r.Header.Set("Thread-Id", "child")
		r.Header.Set("X-Codex-Parent-Thread-Id", tc.parent)
		r.Header.Set("X-Codex-Turn-Metadata", fmt.Sprintf(`{"model":"gpt-6.3-astra","thread_id":"child","turn_id":%q,"subagent_kind":"thread_spawn"}`, tc.turn))
		w := httptest.NewRecorder()
		if !d.serveNativeChild(w, r) || w.Code != tc.status {
			t.Fatalf("%+v status %d", tc, w.Code)
		}
	}
	if calls.Load() != 1 {
		t.Fatal("incorrect upstream count")
	}
}

func TestGeminiInstalledDesktopCollaboration(t *testing.T) {
	exe := os.Getenv("CQ_DOTS_HARNESS_INSTALLED_CODEX")
	if !filepath.IsAbs(exe) {
		t.Skip("requires installed Codex")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte("[features]\nmulti_agent_v2=true\n[agents]\nmax_depth=2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	g := testGemini(t)
	var follow atomic.Bool
	g.run = func(ctx context.Context, _ string, req antigravity.Request, emit func(string) error) (string, error) {
		call := func(tool string, args map[string]any) string {
			out, err := geminiFixtureCall(ctx, req, tool, args)
			if err != nil {
				t.Error(tool, err)
			}
			return out
		}
		spawn := func(name, msg string) bool {
			out := call("spawn_agent", map[string]any{"task_name": name, "message": msg, "fork_turns": "none"})
			if !strings.Contains(out, "/"+name) {
				t.Errorf("spawn %s: %.130s", name, out)
				return false
			}
			return true
		}
		wait := func(expect string) bool {
			result := call("wait_agent", map[string]any{"timeout_ms": 30000})
			if !strings.Contains(result, expect) {
				t.Errorf("wanted %s: %.180s", expect, result)
				return false
			}
			return true
		}
		switch {
		case strings.HasSuffix(req.Prompt, "branch work"):
			// Native v2 omits delegation tools on children. The v1 tree
			// test covers the mode in which Codex permits nesting.
			return "branch", emit("branch success")
		case strings.HasSuffix(req.Prompt, "branch followup"):
			if req.SessionID != "branch" {
				t.Error("lost child session")
			}
			follow.Store(true)
			return "branch", emit("second success")
		case strings.HasSuffix(req.Prompt, "parent work"):
			if spawn("branch", "branch work") && wait("branch success") {
				call("followup_task", map[string]any{"target": "/root/branch", "message": "branch followup"})
				if wait("second success") {
					return "parent", emit("finished")
				}
			}
		}
		return "", errors.New("assignment failed")
	}
	rpc, finish := geminiInstalledBridgeWithAgent(t, ctx, home, exe, "http://127.0.0.1:1", g)
	defer finish()
	id := cloudThreadID(rpc.call("thread/start", map[string]any{"model": geminiPrefix + "gemini-4-neon", "cwd": t.TempDir(), "permissions": ":workspace", "approvalPolicy": "on-request"}))
	rpc.call("turn/start", map[string]any{"threadId": id, "effort": "low", "input": []map[string]string{{"type": "text", "text": "parent work"}}})
	starts := 0
	for {
		var msg cloudMessage
		if err := rpc.decoder.Decode(&msg); err != nil {
			t.Fatal(err)
		}
		params := cloudHarnessObject(msg["params"])
		if msg.method() == "item/completed" {
			item := cloudHarnessObject(params["item"])
			if cloudHarnessString(item, "type") == "subAgentActivity" && cloudHarnessString(item, "kind") == "started" {
				starts++
			}
		}
		if msg.method() == "turn/completed" && cloudHarnessString(params, "threadId") == id {
			if starts != 1 || !follow.Load() || cloudHarnessString(cloudHarnessObject(params["turn"]), "status") != "completed" {
				t.Fatalf("native starts %d, follow-up %v", starts, follow.Load())
			}
			return
		}
	}
}

func TestGeminiNativeChildCompaction(t *testing.T) {
	var calls atomic.Int32
	const valid = `{"model":"gpt-6.3-astra","input":[{"type":"compaction_trigger"}]}`
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		data, err := httputil.ReadBody(r.Body)
		if r.URL.Path != "/responses" || err != nil || string(data) != valid {
			t.Error("changed compaction request")
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()
	d := testGeminiDisplay(t)
	d.bindBridge(&cloudBridge{deps: cloudStdioDependencies{environment: []string{"OPENAI_BASE_URL=" + upstream.URL}}})
	d.children.active["child"] = geminiChildBinding{parent: "parent", turn: "T", model: geminiAstra}
	for _, tc := range []struct {
		kind, turn, body string
		status           int
	}{
		{"compaction", "T", valid, 200},
		{"compaction", "T", strings.Replace(valid, geminiAstra, "other", 1), 400},
		{"compaction", "T", strings.Replace(valid, "compaction_trigger", "message", 1), 400},
		{"compaction", "old", valid, 404},
		{"turn", "T", valid, 404},
	} {
		r := httptest.NewRequest("POST", d.path+"/responses", strings.NewReader(tc.body))
		r.Host = d.host
		r.Header.Set("Thread-Id", "child")
		r.Header.Set("X-Codex-Parent-Thread-Id", "parent")
		r.Header.Set("X-Codex-Turn-Metadata", fmt.Sprintf(`{"request_kind":%q,"thread_id":"child","turn_id":%q,"subagent_kind":"thread_spawn","cq_acp_task":"parent-ticket"}`, tc.kind, tc.turn))
		w := httptest.NewRecorder()
		d.serve(w, r)
		if w.Code != tc.status {
			t.Fatalf("%+v status %d", tc, w.Code)
		}
	}
	if calls.Load() != 1 {
		t.Fatal("unexpected upstream count")
	}
}
