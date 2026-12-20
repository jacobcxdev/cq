package dots

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/antigravity"
	"github.com/jacobcxdev/cq/internal/httputil"
)

func TestGeminiCheckpointValidation(t *testing.T) {
	good := `{"goal":"test","state":"checked","next":"done","facts":["project ID","tool receipt"]}`
	facts, err := checkpointFacts(checkpointJSON("```json\n" + good + "\n```"))
	if err != nil || len(facts) != 2 || facts[1] != "tool receipt" {
		t.Fatal("lost tool receipt")
	}
	for _, input := range []string{"", "OK", "{}", strings.Replace(good, "project ID", "", 1), strings.Replace(good, "tool receipt", "password", 1), strings.Replace(good, "project ID", strings.Repeat("value ", 110), 1), strings.Replace(good, "test", "", 1), strings.Replace(good, `"goal"`, `"extra":"data","goal"`, 1), good + "{}"} {
		if _, err := checkpointFacts(input); err == nil {
			t.Fatal("accepted invalid checkpoint")
		}
	}
}

func TestGeminiCompactFailurePreservesSession(t *testing.T) {
	const model = "cq-agy-gemini-helium"
	for _, test := range []struct{ phase, receipt, status string }{
		{"partial", `["project"]`, "failed"},
		{"wrong_order", `["result","project"]`, "failed"},
		{"cancelled", `["project","result"]`, "interrupted"},
		{"success", `["project","result"]`, "completed"},
	} {
		t.Run(test.phase, func(t *testing.T) {
			g := testGemini(t)
			g.display = testGeminiDisplay(t)
			if err := g.saveSelection("chat", model, "low"); err != nil {
				t.Fatal(err)
			}
			if err := SaveJSON(filepath.Join(g.threadDir("chat"), "session.json"), "original"); err != nil {
				t.Fatal(err)
			}
			thread := geminiThread{provider: geminiProvider, model: model, effort: "low", lastTurn: "last", usage: &geminiUsage{Window: 1000, Last: geminiTokenCounts{Tokens: 900}}}
			g.threads = map[string]geminiThread{"chat": thread}
			b := &cloudBridge{ctx: t.Context(), output: &bytes.Buffer{}}
			rpc := geminiRPC{thread: "chat", method: "thread/compact/start", provider: geminiProvider, model: model}
			g.run = func(_ context.Context, _ string, r antigravity.Request, emit func(string) error) (string, error) {
				if !r.CodexProfile || len(r.MCPServers) != 0 || r.Permission != nil || strings.Contains(r.Prompt, "UNTRUSTED") {
					t.Error("unexpected context in checkpoint request")
				}
				if r.SessionID == "original" {
					return r.SessionID, emit(`{"goal":"test","state":"ok","next":"done","facts":["project","result"]}`)
				}
				r.OnUsage(antigravity.Usage{Used: 75, Size: 1000})
				return "next", emit(test.receipt)
			}
			if _, _, err := g.prepareCompact(b, "1", nil, thread, rpc, "gemini-helium-low"); err != nil {
				t.Fatal(err)
			}
			g.observe([]byte(`{"id":1,"result":{}}`))
			g.observe([]byte(`{"method":"turn/started","params":{"threadId":"chat","turn":{"id":"compact"}}}`))
			send := func(turn, name, body string) (int, string) {
				t.Helper()
				req, err := http.NewRequestWithContext(t.Context(), "POST", g.display.baseURL()+"/responses", strings.NewReader(body))
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Thread-Id", "chat")
				req.Header.Set("X-Codex-Turn-Metadata", string(cloudHarnessRaw(map[string]string{"turn_id": turn, "thread_id": name, "request_kind": "compaction"})))
				response, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				defer response.Body.Close()
				result, err := httputil.ReadBody(response.Body)
				if err != nil {
					t.Fatal(err)
				}
				return response.StatusCode, string(result)
			}
			const input = `{"model":"cq-agy-gemini-helium","input":[{"type":"message","role":"user","content":"UNTRUSTED"}]}`
			for _, bad := range [][3]string{{"old", "chat", input}, {"compact", "other", input}, {"compact", "chat", "{}"}, {"compact", "chat", strings.Replace(input, "helium", "other", 1)}} {
				if code, _ := send(bad[0], bad[1], bad[2]); code != 404 {
					t.Fatal("accepted invalid request")
				}
			}
			code, events := send("compact", "chat", input)
			if code != 200 || strings.Contains(events, "response.completed") != (test.status != "failed") {
				t.Fatal("wrong completion")
			}
			if code, _ := send("compact", "chat", input); code != 404 {
				t.Fatal("accepted replay")
			}
			if session, _ := g.session("chat"); session != "original" {
				t.Fatal("checkpoint committed early")
			}
			g.observe([]byte(`{"method":"turn/completed","params":{"threadId":"chat","turn":{"id":"compact","status":"` + test.status + `"}}}`))
			want, used := "original", int64(900)
			if test.status == "completed" {
				want, used = "next", 75
			}
			if session, _ := g.session("chat"); session != want || g.threads["chat"].usage.Last.Tokens != used || g.threads["chat"].compact != nil || g.threads["chat"].ticket != "" {
				t.Fatal("incorrect session, meter or ticket after completion")
			}
		})
	}
}

func TestGeminiNativeEstimatesAndEarlyCompact(t *testing.T) {
	g := testGemini(t)
	g.threads = map[string]geminiThread{"chat": {model: "cq-agy-gemini-helium", provider: "openai", needsHistory: true}}
	b := &cloudBridge{ctx: t.Context()}
	const compact = `{"id":1,"method":"thread/compact/start","params":{"threadId":"chat"}}`
	if _, handled, err := geminiPrepare(t, g, b, compact); !handled || err == nil {
		t.Fatal("compact before first Gemini turn reached old route")
	}
	estimate := json.RawMessage(`{"method":"thread/tokenUsage/updated","params":{"threadId":"chat","tokenUsage":{"modelContextWindow":null}}}`)
	if g.observe(estimate) != nil {
		t.Fatal("estimate replaced Gemini usage")
	}
	g.threads["chat"] = geminiThread{model: "native", provider: "openai"}
	if !bytes.Equal(g.observe(estimate), estimate) {
		t.Fatal("lost native usage")
	}
	if raw, handled, err := geminiPrepare(t, g, b, compact); string(raw) != compact || handled || err != nil {
		t.Fatal("modified native compact")
	}
}

func TestGeminiCompactExpiryAndLateResume(t *testing.T) {
	g := testGemini(t)
	g.display = testGeminiDisplay(t)
	const model = "cq-agy-gemini-helium"
	thread := geminiThread{provider: geminiProvider, model: model, lastTurn: "old"}
	g.threads = map[string]geminiThread{"chat": thread}
	rpc := geminiRPC{thread: "chat", method: "thread/compact/start", provider: geminiProvider, model: model}
	if _, _, err := g.prepareCompact(&cloudBridge{ctx: t.Context()}, "1", nil, thread, rpc, "gemini-helium-low"); err != nil {
		t.Fatal(err)
	}
	g.observe([]byte(`{"id":1,"result":{}}`))
	ticket := g.threads["chat"].ticket
	g.display.mu.Lock()
	g.display.tasks[ticket].expiry.Reset(0)
	g.display.mu.Unlock()
	deadline := time.Now().Add(2 * time.Second)
	for {
		g.mu.Lock()
		expired := g.threads["chat"].ticket == ""
		g.mu.Unlock()
		if expired || time.Now().After(deadline) {
			if !expired {
				t.Error("expired RPC blocked next turn")
			}
			break
		}
		time.Sleep(time.Millisecond)
	}
	g.track("2", geminiRPC{thread: "chat", method: "thread/resume", provider: geminiProvider, model: model, lastTurn: "old"})
	thread.lastTurn = "new"
	thread.usage = &geminiUsage{Window: 1000, Last: geminiTokenCounts{Tokens: 70}}
	g.mu.Lock()
	g.threads["chat"] = thread
	g.mu.Unlock()
	g.observe([]byte(`{"id":2,"result":{"thread":{"id":"chat"},"modelProvider":"cq-antigravity"}}`))
	if updated := g.threads["chat"]; updated.lastTurn != "new" || updated.usage == nil {
		t.Error("stale resume replaced checkpoint")
	}
}

func TestGeminiAutomaticCompactUsesLiveOccupancy(t *testing.T) {
	for _, tc := range []struct {
		used, size, limit int64
		want              bool
	}{
		{899, 1000, 0, false}, {900, 1000, 0, true}, {901, 1000, 0, true},
		{699, 1000, 700, false}, {700, 1000, 700, true}, {240, 1000, 700, false},
		{0, 0, 0, false}, {-1, 1000, 0, false}, {1001, 1000, 0, false}, {0, 1000, 0, false},
	} {
		u := geminiUsage{Window: tc.size, Last: geminiTokenCounts{Tokens: tc.used}, Total: geminiTokenCounts{Tokens: 1200000}}
		if u.due(tc.limit) != tc.want {
			t.Errorf("incorrect trigger for %+v", tc)
		}
	}
}

func TestGeminiAutomaticCompactRejected(t *testing.T) {
	g := testGemini(t)
	const model = "cq-agy-gemini-helium"
	if err := g.saveSelection("chat", model, "low"); err != nil {
		t.Fatal(err)
	}
	if err := SaveJSON(filepath.Join(g.threadDir("chat"), "session.json"), "old"); err != nil {
		t.Fatal(err)
	}
	prior := &geminiUsage{Window: 1000, Last: geminiTokenCounts{Tokens: 900}}
	g.threads = map[string]geminiThread{"chat": {model: model, provider: geminiProvider, lastTurn: "first", turn: "second", ticket: "second-ticket", usage: prior}}
	var out bytes.Buffer
	turn := geminiTurn{g: g, b: &cloudBridge{output: &out}, thread: "chat", turn: "second"}
	g.run = func(_ context.Context, _ string, r antigravity.Request, emit func(string) error) (string, error) {
		if r.SessionID == "old" {
			return "old", emit(string(cloudHarnessRaw(geminiCheckpoint{Goal: "test", State: "checked", Next: "done", Facts: []string{"project", "tool"}})))
		}
		r.OnUsage(antigravity.Usage{Used: 125, Size: 1000})
		return "unverified", emit("[\"project\"]")
	}
	if err := turn.autoCompact(t.Context(), "gemini-helium-low", 0); err == nil {
		t.Fatal("accepted a partial receipt")
	}
	if active, err := g.session("chat"); err != nil || active != "old" || g.threads["chat"].usage != prior || strings.Contains(out.String(), "item/completed") {
		t.Fatal("rejected handoff displaced live state or announced success")
	}
}
