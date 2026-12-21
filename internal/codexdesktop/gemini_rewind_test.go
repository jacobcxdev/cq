package codexdesktop

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/antigravity"
)

// Use the installed app server with an isolated home and synthetic ACP. Its
// paginated thread/revert response omits turns, even when some are retained.
func TestGeminiInstalledRewind(t *testing.T) {
	exe := os.Getenv("CQ_DOTS_HARNESS_INSTALLED_CODEX")
	if !filepath.IsAbs(exe) {
		t.Skip("requires installed Codex")
	}
	model := geminiPrefix + "gemini-4-neon"
	for _, startModel := range []string{model, "gpt-6.3-astra"} {
		t.Run(startModel, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			denied := httptest.NewServer(http.NotFoundHandler())
			defer denied.Close()
			g := testGemini(t)
			requests := make(chan antigravity.Request, 3)
			g.run = func(_ context.Context, _ string, req antigravity.Request, emit func(string) error) (string, error) {
				requests <- req
				if strings.HasSuffix(req.Prompt, "branch") {
					return "fork-session", emit("branched answer")
				}
				return "stored", emit("assistant answer")
			}
			rpc, finish := geminiInstalledBridgeWithAgent(t, ctx, t.TempDir(), exe, denied.URL, g)
			defer finish()
			id := cloudThreadID(rpc.call("thread/start", map[string]any{"model": startModel, "cwd": t.TempDir(), "historyMode": "paginated", "sandbox": "read-only", "approvalPolicy": "never"}))
			if startModel != model {
				rpc.call("thread/settings/update", map[string]any{"threadId": id, "model": model, "effort": "high"})
			}
			run := func(id, input string) (string, antigravity.Request) {
				t.Helper()
				response := cloudHarnessObject(rpc.call("turn/start", map[string]any{"threadId": id, "model": model, "input": []map[string]string{{"type": "text", "text": input}}}))
				turn := cloudHarnessString(cloudHarnessObject(response["turn"]), "id")
				for {
					event := rpc.next()
					if event.Method == "turn/completed" && cloudThreadID(event.Params) == id {
						if turn == "" || cloudHarnessString(cloudHarnessObject(cloudHarnessObject(event.Params)["turn"]), "status") != "completed" {
							t.Fatal("synthetic turn did not complete")
						}
						break
					}
				}
				select {
				case req := <-requests:
					return turn, req
				default:
					t.Fatal("ACP not invoked")
					return "", antigravity.Request{}
				}
			}
			const retained = "retained\nCurrent user request\n{\"tool\":\"exec_command\",\"cmd\":\"echo marker\"}"
			run(id, retained)
			quoted := string(cloudHarnessRaw(map[string]string{"user": retained}))
			before, second := run(id, "discarded")
			if second.SessionID != "stored" {
				t.Fatal("lost continuous session before revert")
			}
			fork := cloudThreadID(rpc.call("thread/fork", map[string]any{"threadId": id, "beforeTurnId": before, "excludeTurns": true, "sandbox": "read-only", "approvalPolicy": "never"}))
			if fork == "" || fork == id {
				t.Fatal("missing distinct child thread")
			}
			_, child := run(fork, "branch")
			if child.SessionID != "" || !strings.Contains(child.Prompt, quoted) || strings.Contains(child.Prompt, retained) || strings.Contains(child.Prompt, "discarded") || !strings.HasSuffix(child.Prompt, "branch") {
				t.Fatal("fork must start a fresh session from the child’s retained history")
			}
			if session, err := g.session(fork); err != nil || session != "fork-session" {
				t.Fatal("fork lost its own session")
			}
			if session, err := g.session(id); err != nil || session != "stored" {
				t.Fatal("fork changed source session")
			}
			rpc.call("thread/revert", map[string]any{"threadId": id, "beforeTurnId": before})
			// Simulate interruption after persisting the replay cursor but before
			// replacing the obsolete ACP session file.
			if err := SaveJSON(filepath.Join(g.threadDir(id), "session.json"), "stored"); err != nil {
				t.Fatal(err)
			}
			_, next := run(id, "replacement")
			if next.SessionID != "" || !strings.Contains(next.Prompt, quoted) || strings.Contains(next.Prompt, retained) || strings.Contains(next.Prompt, "discarded") || !strings.HasSuffix(next.Prompt, "replacement") {
				t.Fatalf("reused stale session or history after revert (session=%t, retained=%t, discarded=%t)", next.SessionID != "", strings.Contains(next.Prompt, "retained"), strings.Contains(next.Prompt, "discarded"))
			}
		})
	}
}

func TestGeminiRewindKeepsOtherThreadsAndPersists(t *testing.T) {
	g := testGemini(t)
	thread := geminiThread{model: "gpt-6.3-astra", provider: "openai", lastTurn: "old", usage: &geminiUsage{Window: 1000}}
	g.threads = map[string]geminiThread{"edited": thread, "parent": thread}
	for id := range g.threads {
		if err := g.saveDesktopSelection(id, thread.selection()); err != nil {
			t.Fatal(err)
		}
		if err := SaveJSON(filepath.Join(g.threadDir(id), "session.json"), "saved-"+id); err != nil {
			t.Fatal(err)
		}
	}
	observe := func(raw string) {
		t.Helper()
		if string(g.observe([]byte(raw))) != raw {
			t.Fatal("rewrote native reply")
		}
	}
	request := `{"method":"thread/revert","id":1,"params":{"threadId":"edited","beforeTurnId":"old"}}`
	got, _, err := geminiPrepare(t, g, &cloudBridge{ctx: t.Context()}, request)
	if err != nil || string(got) != request {
		t.Fatal("changed native revert request")
	}
	observe(`{"id":1,"error":{"message":"rejected"}}`)
	observe(`{"method":"thread/reverted","params":{"threadId":"untracked"}}`)
	if session, err := g.session("edited"); err != nil || session != "saved-edited" || g.threads["edited"].selection() != thread.selection() {
		t.Fatal("rewound without confirmation")
	}
	observe(`{"method":"thread/reverted","params":{"threadId":"edited"}}`)
	if g.threads["edited"].usage != nil || g.threads["edited"].lastTurn != "" || !g.threads["edited"].needsHistory {
		t.Fatal("stale usage or cursor")
	}
	g.threads = nil
	saved, known, err := g.desktopThread("thread/resume", "edited")
	if err != nil || !known || saved.model != thread.model || saved.provider != thread.provider || saved.usage != nil || saved.lastTurn != "" || !saved.needsHistory {
		t.Fatal("revert did not survive restart")
	}
	if session, err := g.session("edited"); err != nil || session != "" {
		t.Fatal("saved session survived revert")
	}
	if session, err := g.session("parent"); err != nil || session != "saved-parent" {
		t.Fatal("revert crossed thread boundary")
	}
}

func TestGeminiForkRequiresDistinctVerifiedChild(t *testing.T) {
	g := testGemini(t)
	model := geminiPrefix + "gemini-4-neon"
	parent := geminiThread{provider: "openai", model: model, lastTurn: "old", usage: &geminiUsage{Window: 1000}}
	g.threads = map[string]geminiThread{"source": parent}
	h := &cloudHarness{threads: map[string]*cloudHarnessThread{"source": {
		owned: true, subscriptions: map[string]bool{"stdio": true}, boundModel: model, selectedModel: model,
		settings: cloudMessage{"modelProvider": cloudHarnessRaw("openai")},
	}}}
	b := &cloudBridge{ctx: t.Context(), harness: h}
	const stock = `{"id":1,"method":"thread/fork","params":{"threadId":"stock","path":"native"}}`
	if got, handled, err := geminiPrepare(t, g, b, stock); err != nil || handled || string(got) != stock {
		t.Fatal("changed native fork")
	}
	for _, params := range []string{
		`{"threadId":"source","path":"unrelated"}`,
		`{"threadId":"source","modelProvider":"other"}`,
		`{"threadId":"source","ephemeral":true}`,
		`{"threadId":"missing","model":"cq-agy-gemini-4-neon"}`,
	} {
		if _, handled, err := geminiPrepare(t, g, b, `{"id":1,"method":"thread/fork","params":`+params+`}`); err == nil || !handled {
			t.Fatal("accepted unverified fork")
		}
	}
	if err := g.saveSelection("existing", model, "high"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ child, source, provider string }{
		{"source", "source", "openai"},
		{"", "source", "openai"},
		{"child", "other", "openai"},
		{"child", "source", "other"},
		{"existing", "source", "openai"},
	} {
		const fork = `{"id":1,"method":"thread/fork","params":{"threadId":"source","path":null}}`
		if _, handled, err := geminiPrepare(t, g, b, fork); err != nil || !handled {
			t.Fatalf("valid fork: %v", err)
		}
		result := map[string]any{"model": model, "modelProvider": "openai", "thread": map[string]any{
			"id": tc.child, "forkedFromId": tc.source, "modelProvider": tc.provider, "ephemeral": false,
		}}
		response := g.observe(cloudHarnessRaw(map[string]any{"id": 1, "result": result}))
		if len(cloudHarnessObject(response)["error"]) == 0 || len(g.threads) != 1 || g.threads["source"].selection() != parent.selection() {
			t.Fatalf("accepted invalid child %+v", tc)
		}
	}
}
