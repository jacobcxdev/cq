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
)

func TestGeminiInstalledChildSteering(t *testing.T) {
	t.Run("multi_agent_v1", func(t *testing.T) { geminiInstalledChildSteering(t, false) })
	t.Run("collaboration", func(t *testing.T) { geminiInstalledChildSteering(t, true) })
}

func geminiInstalledChildSteering(t *testing.T, collaboration bool) {
	exe := os.Getenv("CQ_DOTS_HARNESS_INSTALLED_CODEX")
	if !filepath.IsAbs(exe) {
		t.Skip("requires installed Codex app server")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 120*time.Second)
	defer cancel()
	denied := httptest.NewServer(http.NotFoundHandler())
	defer denied.Close()
	g := testGemini(t)
	childReady := make(chan struct{})
	var childRuns atomic.Int32
	expected := rand.Text()
	g.run = func(ctx context.Context, _ string, req antigravity.Request, emit func(string) error) (string, error) {
		if strings.Contains(req.Prompt, "child-input") {
			if childRuns.Add(1) != 1 {
				return "", fmt.Errorf("duplicate child")
			}
			if err := emit("CHILD-START"); err != nil {
				return "", err
			}
			close(childReady)
			select {
			case s := <-req.Steer:
				return "child", emit("received " + s.Prompt)
			case <-time.After(10 * time.Second):
				return "child", emit("no steering")
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}
		if !strings.Contains(req.Prompt, "parent-input") {
			t.Error("unwanted new session")
			return "", fmt.Errorf("duplicate")
		}
		args := map[string]any{"fork_context": false, "message": "child-input"}
		key, send := "agent_id", "send_input"
		if collaboration {
			args = map[string]any{"task_name": "worker", "message": "child-input", "fork_turns": "none"}
			key, send = "task_name", "followup_task"
		}
		spawned, err := geminiFixtureCall(ctx, req, "spawn_agent", args)
		id := cloudHarnessString(cloudHarnessObject([]byte(spawned)), key)
		if err != nil || id == "" {
			t.Errorf("no child %v %.140s", err, spawned)
			return "", fmt.Errorf("spawn failed")
		}
		select {
		case <-childReady:
		case <-time.After(15 * time.Second):
			return "", fmt.Errorf("child never started")
		case <-ctx.Done():
			return "", ctx.Err()
		}
		out, err := geminiFixtureCall(ctx, req, send, map[string]any{"target": id, "message": expected})
		if err != nil || !collaboration && cloudHarnessString(cloudHarnessObject([]byte(out)), "submission_id") == "" {
			return "", fmt.Errorf("native %s failed", send)
		}
		waitArgs := map[string]any{"timeout_ms": 30000}
		if !collaboration {
			waitArgs["targets"] = []string{id}
		}
		wait, err := geminiFixtureCall(ctx, req, "wait_agent", waitArgs)
		if err != nil {
			return "", err
		}
		return "parent", emit(wait)
	}
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(fmt.Sprintf("[features]\nmulti_agent_v2=%t\n", collaboration)), 0o600); err != nil {
		t.Fatal(err)
	}
	rpc, finish := geminiInstalledBridgeWithAgent(t, ctx, home, exe, denied.URL, g)
	defer finish()
	id := cloudThreadID(rpc.call("thread/start", map[string]any{"model": geminiPrefix + "gemini-4-neon", "cwd": t.TempDir(), "permissions": ":read-only", "approvalPolicy": "never"}))
	rpc.call("turn/start", map[string]any{"threadId": id, "effort": "low", "input": []map[string]string{{"type": "text", "text": "parent-input"}}})
	var output strings.Builder
	for {
		ev := rpc.next()
		params := cloudHarnessObject(ev.Params)
		fromParent := cloudHarnessString(params, "threadId") == id
		if fromParent && ev.Method == "item/agentMessage/delta" {
			output.WriteString(cloudHarnessString(params, "delta"))
		}
		if fromParent && ev.Method == "turn/completed" {
			break
		}
	}
	if childRuns.Load() != 1 || strings.Count(output.String(), expected) != 1 {
		t.Fatalf("child runs=%d output=%.180s", childRuns.Load(), output.String())
	}
}

func TestGeminiChildSteerOnlyNativeParent(t *testing.T) {
	d := testGeminiDisplay(t)
	d.bindBridge(&cloudBridge{ctx: t.Context()})
	ticket, err := d.register("receiver", func(context.Context, func(string) error, geminiNative) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	d.children.active["receiver"] = geminiChildBinding{parent: "parent", turn: "current", model: geminiPrefix + "gemini-4-neon", ticket: ticket}
	item := cloudHarnessObject([]byte(`{"id":"call","senderThreadId":"parent","receiverThreadIds":["receiver"],"status":"completed","tool":"sendInput","prompt":"new"}`))
	q := &d.tasks[ticket].steering
	// A completed send_input can arrive after an idle receiver has
	// already started a fresh turn from the very same message.
	binding := d.children.active["receiver"]
	delete(d.children.active, "receiver")
	d.childSteer("parent", item, true)
	d.children.active["receiver"] = binding
	d.childSteer("parent", item, false)
	if len(q.pending) > 0 {
		t.Fatal("new assignment was also steered into its own turn")
	}
	d.childSteer("parent", item, true)
	for key, value := range map[string]any{"id": "", "senderThreadId": "other", "receiverThreadIds": []string{"other"}, "status": "failed", "tool": "wait", "prompt": " "} {
		bad := cloudHarnessClone(item)
		bad[key] = cloudHarnessRaw(value)
		d.childSteer("parent", bad, false)
	}
	d.childSteer("other", item, false)
	if len(q.pending) > 0 {
		t.Fatal("foreign or incomplete steering accepted")
	}
	d.childSteer("parent", item, false)
	d.childSteer("parent", item, false)
	if len(q.pending) != 1 || q.receive("stale", "") || !q.receive("current", "") || len(q.input) != 1 || (<-q.input).Prompt != "new" {
		t.Fatal("native child input duplicated or lost")
	}
	d.childSteer("parent", item, false)
	if len(q.pending) != 0 {
		t.Fatal("native input replayed")
	}
}
