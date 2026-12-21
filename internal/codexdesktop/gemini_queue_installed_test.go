package codexdesktop

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/antigravity"
)

// Desktop starts a submission automatically when the thread becomes idle.
// Exercise the native queue and its client IDs with no live provider traffic.
func TestGeminiInstalledQueue(t *testing.T) {
	exe := os.Getenv("CQ_DOTS_HARNESS_INSTALLED_CODEX")
	if !filepath.IsAbs(exe) {
		t.Skip("requires installed Codex")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	g := testGemini(t)
	g.models = func(context.Context, string, string) ([]antigravity.Model, error) {
		return []antigravity.Model{{ID: "gemini-helium-low", Name: "Gemini Helium (Low)"}}, nil
	}
	var count atomic.Int32
	release := make(chan struct{})
	g.run = func(c context.Context, _ string, r antigravity.Request, emit func(string) error) (string, error) {
		n := count.Add(1)
		if n == 1 {
			if strings.Count(r.Prompt, "first-parcel") != 1 {
				t.Error("unexpected first prompt")
			}
			if err := emit("First"); err != nil {
				return "", err
			}
			select {
			case <-release:
			case <-c.Done():
				return "", c.Err()
			}
		} else if n != 2 || strings.Count(r.Prompt, "edited-parcel") != 1 || strings.Contains(r.Prompt, "deleted-parcel") || r.SessionID != "queue-session" {
			t.Errorf("unexpected queued prompt %d", n)
		}
		return "queue-session", emit("Done")
	}
	rpc, finish := geminiInstalledBridgeWithAgent(t, ctx, t.TempDir(), exe, "http://127.0.0.1:1", g)
	defer finish()
	id := cloudThreadID(rpc.call("thread/start", map[string]any{"model": geminiPrefix + "gemini-helium", "cwd": t.TempDir(), "permissions": ":read-only", "approvalPolicy": "never"}))
	input := func(s string) any { return []map[string]string{{"type": "text", "text": s}} }
	add := func(client, prompt string) string {
		row := cloudHarnessObject(rpc.call("thread/queue/add", map[string]any{"threadId": id, "clientUserMessageId": client, "input": input(prompt)}))
		queued := cloudHarnessObject(row["queuedSubmission"])
		if cloudHarnessString(queued, "clientUserMessageId") != client {
			t.Fatal("wrong queued submission")
		}
		return cloudHarnessString(queued, "id")
	}
	add("first", "first-parcel")
	var clients []string
	for completed := 0; completed < 2; {
		ev := rpc.next()
		params := cloudHarnessObject(ev.Params)
		switch ev.Method {
		case "item/completed":
			if item := cloudHarnessObject(params["item"]); cloudHarnessString(item, "type") == "userMessage" {
				clients = append(clients, cloudHarnessString(item, "clientId"))
			}
		case "item/agentMessage/delta":
			if cloudHarnessString(params, "delta") != "First" {
				continue
			}
			deleted := add("remove", "deleted-parcel")
			second := add("second", "update-me")
			rpc.call("thread/queue/delete", map[string]any{"threadId": id, "queuedSubmissionId": deleted})
			rpc.call("thread/queue/update", map[string]any{"threadId": id, "queuedSubmissionId": second, "input": input("edited-parcel")})
			close(release)
		case "turn/completed":
			if turn := cloudHarnessObject(params["turn"]); cloudHarnessString(turn, "status") != "completed" {
				t.Fatalf("queue turn failed: %.200s", turn["error"])
			}
			completed++
		}
	}
	if count.Load() != 2 || strings.Join(clients, ",") != "first,second" {
		t.Fatalf("got %d calls, clients %v", count.Load(), clients)
	}
}
