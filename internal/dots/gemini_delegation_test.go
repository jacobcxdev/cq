package dots

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/antigravity"
)

func TestGeminiInstalledIncomingDelegation(t *testing.T) {
	exe := os.Getenv("CQ_DOTS_HARNESS_INSTALLED_CODEX")
	if !filepath.IsAbs(exe) {
		t.Skip("requires installed Codex")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	g := testGemini(t)
	g.run = func(ctx context.Context, _ string, req antigravity.Request, emit func(string) error) (string, error) {
		if !strings.Contains(req.Prompt, "fixture-marker") || strings.Contains(req.Prompt, "unrelated-data") {
			return "", errors.New("missing or unrelated delegated content")
		}
		return "session", emit("received")
	}
	rpc, finish := geminiInstalledBridgeWithAgent(t, ctx, t.TempDir(), exe, "http://127.0.0.1:1", g)
	defer finish()
	thread := cloudThreadID(rpc.call("thread/start", map[string]any{"model": geminiPrefix + "gemini-4-neon", "cwd": t.TempDir(), "permissions": ":read-only", "approvalPolicy": "never"}))
	for _, name := range []string{"create_thread", "send_message_to_thread"} {
		tool := map[string]any{"name": name, "namespace": "codex_app", "output": "<codex_delegation>\n  <source_thread_id>fixture</source_thread_id>\n  <input>fixture-marker</input>\n</codex_delegation>", "retain": true}
		rpc.call("turn/start", map[string]any{"threadId": thread, "input": []any{}, "toolOutput": tool, "effort": "low"})
		var output strings.Builder
		for {
			ev := rpc.next()
			if ev.Method == "item/agentMessage/delta" {
				output.WriteString(cloudHarnessString(cloudHarnessObject(ev.Params), "delta"))
			}
			if ev.Method == "turn/completed" {
				break
			}
		}
		if output.String() != "received" {
			t.Fatalf("%s did not reach the agent", name)
		}
	}
}

func TestGeminiDelegationRejectsUnrelatedOutputs(t *testing.T) {
	for _, data := range []string{`{"name":"create_thread","namespace":"other","output":"unrelated-data"}`, `{"name":"arbitrary","namespace":"codex_app","output":"unrelated-data"}`, `{"name":"send_message_to_thread","namespace":"codex_app","output":[]}`, `{"name":"send_message_to_thread","namespace":"codex_app","output":"  "}`} {
		params := cloudMessage{"input": json.RawMessage("[]"), "toolOutput": json.RawMessage(data)}
		if _, err := geminiTurnInput(params); err == nil {
			t.Fatal("accepted unrelated or missing assignment")
		}
	}
}
