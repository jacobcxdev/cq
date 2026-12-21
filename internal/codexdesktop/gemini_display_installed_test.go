package codexdesktop

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/antigravity"
)

// Gate each fragment on its receipt from the native app-server. A stream
// buffered until message or turn completion cannot pass this test.
func TestGeminiInstalledStreaming(t *testing.T) {
	exe := os.Getenv("CQ_DOTS_HARNESS_INSTALLED_CODEX")
	if !filepath.IsAbs(exe) {
		t.Skip("requires the installed Codex app server")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	received := make(chan string, 1)
	progress := make(chan struct{})
	g := testGemini(t)
	g.run = func(ctx context.Context, _ string, req antigravity.Request, emit func(string) error) (string, error) {
		if req.OnTool == nil || req.OnMessageBoundary == nil {
			return "", fmt.Errorf("missing stream boundary callback")
		}
		for _, delta := range []string{"Checking", " files."} {
			if err := emit(delta); err != nil {
				return "", err
			}
			select {
			case got := <-received:
				if got != delta {
					return "", fmt.Errorf("received %q, expected %q", got, delta)
				}
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}
		req.OnTool(antigravity.ToolUpdate{ID: "local", Status: "pending"})
		select {
		case <-progress:
			if err := emit("Both checks passed."); err != nil {
				return "", err
			}
			select {
			case <-received:
			case <-ctx.Done():
				return "", ctx.Err()
			}
			req.OnMessageBoundary()
			return "session", emit("Finished.")
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	rpc, finish := geminiInstalledBridgeWithAgent(t, ctx, t.TempDir(), exe, "http://127.0.0.1:1", g)
	defer finish()
	id := cloudThreadID(rpc.call("thread/start", map[string]any{"model": geminiPrefix + "gemini-4-neon", "cwd": t.TempDir(), "permissions": ":read-only", "approvalPolicy": "never"}))
	rpc.call("turn/start", map[string]any{"threadId": id, "input": []map[string]string{{"type": "text", "text": "start"}}, "effort": "low"})
	var messages []string
	for {
		ev := rpc.next()
		params := cloudHarnessObject(ev.Params)
		switch ev.Method {
		case "item/agentMessage/delta":
			select {
			case received <- cloudHarnessString(params, "delta"):
			default:
				t.Fatal("unexpected extra delta")
			}
		case "item/completed":
			item := cloudHarnessObject(params["item"])
			if cloudHarnessString(item, "type") == "agentMessage" {
				messages = append(messages, cloudHarnessString(item, "phase")+":"+cloudHarnessString(item, "text"))
				if len(messages) == 1 {
					close(progress)
				}
			}
		case "turn/completed":
			if cloudHarnessString(cloudHarnessObject(params["turn"]), "status") != "completed" || len(messages) != 3 || messages[0] != "commentary:Checking files." || messages[1] != "commentary:Both checks passed." || messages[2] != "final_answer:Finished." {
				t.Fatalf("wrong streamed messages %q", messages)
			}
			return
		}
	}
}
