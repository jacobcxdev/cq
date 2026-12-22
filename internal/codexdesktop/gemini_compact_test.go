package codexdesktop

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/antigravity"
	"github.com/jacobcxdev/cq/internal/httputil"
	"github.com/jacobcxdev/cq/internal/proxy"
)

func TestGeminiCheckpointValidation(t *testing.T) {
	good := `{"goal":"test","state":"checked","next":"done","facts":["project ID","tool receipt"]}`
	facts, err := checkpointFacts(checkpointJSON("```json\n" + good + "\n```"))
	if err != nil || len(facts) != 2 || facts[1] != "tool receipt" {
		t.Fatal("lost tool receipt")
	}
	many := make([]string, 35)
	for i := range many {
		many[i] = strings.Repeat("界", 192)
	}
	long := geminiCheckpoint{Goal: "continue", State: "ready", Next: "test", Facts: many}
	if got, err := checkpointFacts(string(cloudHarnessRaw(long))); err != nil || len(got) != len(many) || got[34] != many[34] {
		t.Error("lost valid checkpoint facts")
	}
	for _, input := range []string{"", "OK", "{}", strings.Replace(good, "project ID", "", 1), strings.Replace(good, "test", "", 1), strings.Replace(good, `"goal"`, `"extra":"data","goal"`, 1), good + "{}"} {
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
		{"child", `["project","result"]`, "completed"},
		{"import", `["project","result"]`, "completed"},
		{"supplement", `["project","result"]`, "completed"},
		{"unmeasured", `["project","result"]`, "completed"},
		{"save_failure", `["project","result"]`, "completed"},
	} {
		t.Run(test.phase, func(t *testing.T) {
			g := testGemini(t)
			g.seal = (&proxy.Config{LocalToken: rand.Text()}).SealDesktopCompaction
			g.display = testGeminiDisplay(t)
			if err := g.saveSelection("chat", model, "low"); err != nil {
				t.Fatal(err)
			}
			if err := SaveJSON(filepath.Join(g.threadDir("chat"), "session.json"), "original"); err != nil {
				t.Fatal(err)
			}
			thread := geminiThread{provider: "openai", model: model, effort: "low", lastTurn: "last", usage: &geminiUsage{Window: 1000, Last: geminiTokenCounts{Tokens: 900}}}
			if test.phase == "child" {
				thread.parent = "parent"
			}
			g.threads = map[string]geminiThread{"chat": thread}
			b := &cloudBridge{ctx: t.Context(), output: &bytes.Buffer{}}
			rpc := geminiRPC{thread: "chat", method: "thread/compact/start", provider: "openai", model: model}
			if test.phase == "import" || test.phase == "supplement" {
				thread.needsHistory, rpc.needsHistory = true, true
				if test.phase == "import" {
					thread.lastTurn = ""
				}
				g.threads["chat"] = thread
				b.harness = historyHarness(t, func(cloudMessage) json.RawMessage {
					return json.RawMessage(`{"data":[{"id":"recent","items":[{"type":"agentMessage","text":"recent receipt"}]},{"id":"last","items":[{"type":"agentMessage","text":"earlier receipt"}]}]}`)
				})
			}
			g.run = func(_ context.Context, _ string, r antigravity.Request, emit func(string) error) (string, error) {
				history := strings.Join(r.UserContext, "")
				if thread.needsHistory && len(history) > 0 {
					full := test.phase == "import"
					if strings.Count(history, "recent receipt") != 1 || strings.Contains(history, "earlier receipt") != full || (r.SessionID == "") != full {
						t.Error("checkpoint imported wrong history or resumed stale session")
					}
					session := r.SessionID
					if full {
						session = "bootstrap"
					}
					return session, emit(`{"goal":"test","state":"ok","next":"done","facts":["project","result"]}`)
				}
				if thread.needsHistory && r.SessionID != "" {
					t.Error("missing history")
				}

				if !r.CodexProfile || len(r.MCPServers) != 0 || r.Permission != nil || strings.Contains(r.Prompt, "UNTRUSTED") {
					t.Error("unexpected context in checkpoint request")
				}
				if r.SessionID == "original" {
					r.OnUsage(antigravity.Usage{Used: 950, Size: 1000, Turn: &antigravity.TurnUsage{TotalTokens: 50}})
					return r.SessionID, emit(`{"goal":"test","state":"ok","next":"done","facts":["project","result"]}`)
				}
				if test.phase != "unmeasured" {
					r.OnUsage(antigravity.Usage{Used: 75, Size: 1000})
				}
				return "next", emit(test.receipt)
			}
			if _, _, err := g.prepareCompact(b, "1", nil, thread, rpc, "gemini-helium-low"); err != nil {
				t.Fatal(err)
			}
			g.observe([]byte(`{"id":1,"result":{}}`))
			g.observe([]byte(`{"method":"turn/started","params":{"threadId":"chat","turn":{"id":"compact"}}}`))
			parent := thread.parent
			metaParent := parent
			send := func(turn, name, body string) (int, string) {
				t.Helper()
				req, err := http.NewRequestWithContext(t.Context(), "POST", g.display.baseURL()+"/responses", strings.NewReader(body))
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Thread-Id", "chat")
				if parent != "" {
					req.Header.Set("X-Codex-Parent-Thread-Id", parent)
				}
				req.Header.Set("X-Codex-Turn-Metadata", string(cloudHarnessRaw(map[string]string{"turn_id": turn, "thread_id": name, "request_kind": "compaction", "parent_thread_id": metaParent})))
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
			const input = `{"model":"cq-agy-gemini-helium","input":[{"type":"message","role":"user","content":"UNTRUSTED"},{"type":"compaction_trigger"}]}`
			for _, bad := range [][3]string{{"old", "chat", input}, {"compact", "other", input}, {"compact", "chat", "{}"}, {"compact", "chat", strings.Replace(input, "compaction_trigger", "other", 1)}, {"compact", "chat", strings.Replace(input, "helium", "other", 1)}} {
				if code, _ := send(bad[0], bad[1], bad[2]); code != 404 {
					t.Fatal("accepted invalid request")
				}
			}
			parent = "foreign"
			if code, _ := send("compact", "chat", input); code != 404 {
				t.Fatal("accepted foreign parent")
			}
			parent = thread.parent
			metaParent = "foreign"
			if code, _ := send("compact", "chat", input); code != 404 {
				t.Fatal("accepted inconsistent parent metadata")
			}
			metaParent = parent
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
			if test.phase == "save_failure" {
				blockGeminiSelection(t, g)
			}
			reply := g.observe([]byte(`{"method":"turn/completed","params":{"threadId":"chat","turn":{"id":"compact","status":"` + test.status + `"}}}`))
			want, used := "original", int64(900)
			if test.phase == "save_failure" {
				if !bytes.Contains(reply, []byte(`"status":"failed"`)) {
					t.Fatal("announced success after a failed checkpoint save")
				}
			} else if test.status == "completed" {
				want, used = "next", 75
				if g.threads["chat"].needsHistory || g.threads["chat"].lastTurn != "compact" {
					t.Fatal("checkpoint not advanced")
				}
			}
			if test.phase == "unmeasured" {
				used = 0
				if u := g.threads["chat"].usage; u == nil || u.Total.Tokens != 50 || u.Window != 0 || bytes.Contains(reply, []byte("tokenUsage")) {
					t.Fatal("carried summary occupancy into the new session or lost usage totals")
				}
			}
			if session, _ := g.session("chat"); session != want || g.threads["chat"].usage.Last.Tokens != used || g.threads["chat"].compact != nil || g.threads["chat"].ticket != "" {
				t.Fatal("incorrect session, meter or ticket after completion")
			}
		})
	}
}

func blockGeminiSelection(t *testing.T, g *geminiDesktop) {
	t.Helper()
	path := filepath.Join(g.threadDir("chat"), "selection.json")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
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
	thread := geminiThread{provider: "openai", model: model, lastTurn: "old"}
	g.threads = map[string]geminiThread{"chat": thread}
	rpc := geminiRPC{thread: "chat", method: "thread/compact/start", provider: "openai", model: model}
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
	g.track("2", geminiRPC{thread: "chat", method: "thread/resume", provider: "openai", model: model, lastTurn: "old"})
	thread.lastTurn = "new"
	thread.usage = &geminiUsage{Window: 1000, Last: geminiTokenCounts{Tokens: 70}}
	g.mu.Lock()
	g.threads["chat"] = thread
	g.mu.Unlock()
	g.observe([]byte(`{"id":2,"result":{"thread":{"id":"chat"},"modelProvider":"openai"}}`))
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

func TestGeminiAutomaticCompactRetry(t *testing.T) {
	t.Run("parent", func(t *testing.T) { testGeminiCompactRetry(t, "") })
	t.Run("child", func(t *testing.T) { testGeminiCompactRetry(t, "owner") })
}

func testGeminiCompactRetry(t *testing.T, parent string) {
	g := testGemini(t)
	const model = "cq-agy-gemini-helium"
	if err := g.saveSelection("chat", model, "low"); err != nil {
		t.Fatal(err)
	}
	if err := SaveJSON(filepath.Join(g.threadDir("chat"), "session.json"), "old"); err != nil {
		t.Fatal(err)
	}
	prior := &geminiUsage{Window: 1000, Last: geminiTokenCounts{Tokens: 900}}
	g.threads = map[string]geminiThread{"chat": {parent: parent, model: model, provider: "openai", lastTurn: "first", turn: "second", ticket: "second-ticket", usage: prior}}
	var out bytes.Buffer
	turn := geminiTurn{g: g, b: &cloudBridge{output: &out}, thread: "chat", turn: "second"}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	receipts := 0
	g.run = func(_ context.Context, _ string, r antigravity.Request, emit func(string) error) (string, error) {
		if r.SessionID == "old" {
			return "old", emit(string(cloudHarnessRaw(geminiCheckpoint{Goal: "test", State: "checked", Next: "done", Facts: []string{"project", "tool"}})))
		}
		r.OnUsage(antigravity.Usage{Used: 125, Size: 1000})
		receipts++
		switch receipts {
		case 1:
			return "unverified", emit(`["project"]`)
		case 2:
			cancel()
			return "", context.Canceled
		}
		return "verified", emit(`["project","tool"]`)
	}
	seen := map[string]bool{}
	for i, attempt := range []context.Context{t.Context(), ctx, t.Context()} {
		out.Reset()
		if i == 2 {
			if err := turn.autoCompact(ctx, "gemini-helium-low", 0); err != context.Canceled || out.Len() != 0 || receipts != 2 {
				t.Fatal("started a checkpoint after cancellation")
			}
		}
		err := turn.autoCompact(attempt, "gemini-helium-low", 0)
		active, readErr := g.session("chat")
		if i < 2 {
			if err == nil || readErr != nil || active != "old" || g.threads["chat"].usage != prior || strings.Contains(out.String(), "tokenUsage") {
				t.Fatal("failed handoff displaced live state")
			}
		} else if err != nil || readErr != nil || active != "verified" {
			t.Fatal("retry did not recover")
		}
		var events []string
		var id string
		for _, line := range bytes.Split(bytes.TrimSpace(out.Bytes()), []byte{'\n'}) {
			msg := cloudHarnessObject(line)
			params := cloudHarnessObject(msg["params"])
			item := cloudHarnessObject(params["item"])
			if cloudHarnessString(item, "type") != "contextCompaction" {
				continue
			}
			action := cloudHarnessString(item, "id")
			if action == "" || seen[action] || id != "" && id != action || cloudHarnessString(params, "threadId") != "chat" || cloudHarnessString(params, "turnId") != turn.turn {
				t.Fatal("mismatched or reused checkpoint indicator")
			}
			id = action
			events = append(events, cloudHarnessString(msg, "method"))
		}
		if strings.Join(events, ",") != "item/started,item/completed" {
			t.Fatalf("attempt %d did not close its indicator exactly once: %v", i, events)
		}
		seen[id] = true
	}
}

func TestGeminiAutomaticCompactHandoff(t *testing.T) {
	const model = "cq-agy-gemini-helium"
	for _, test := range []string{"measured", "unmeasured", "next_model", "next_effort", "superseded", "save_failure"} {
		t.Run(test, func(t *testing.T) {
			g := testGemini(t)
			prior := &geminiUsage{Window: 1000, Last: geminiTokenCounts{Tokens: 900}, Total: geminiTokenCounts{Tokens: 2000}}
			thread := geminiThread{model: model, effort: "low", provider: "openai", lastTurn: "first", turn: "second", ticket: "ticket", usage: prior}
			g.threads = map[string]geminiThread{"chat": thread}
			if err := g.saveDesktopSelection("chat", thread.selection()); err != nil {
				t.Fatal(err)
			}
			if err := SaveJSON(filepath.Join(g.threadDir("chat"), "session.json"), "old"); err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			b := &cloudBridge{ctx: t.Context(), output: &out}
			calls := 0
			g.run = func(_ context.Context, _ string, r antigravity.Request, emit func(string) error) (string, error) {
				switch r.SessionID {
				case "old":
					r.OnUsage(antigravity.Usage{Used: 950, Size: 1000, Turn: &antigravity.TurnUsage{TotalTokens: 50}})
					return "old", emit(`{"goal":"test","state":"checked","next":"done","facts":["project"]}`)
				case "":
					if test != "unmeasured" {
						r.OnUsage(antigravity.Usage{Used: 75, Size: 1000})
					}
					switch test {
					case "save_failure":
						blockGeminiSelection(t, g)
					case "next_effort":
						g.track("1", geminiRPC{thread: "chat", method: "thread/settings/update", provider: "openai", model: model, effort: "high"})
						g.observe([]byte(`{"id":1,"result":{}}`))
					case "next_model":
						g.track("1", geminiRPC{thread: "chat", method: "thread/settings/update", provider: "openai", model: "gpt-6.3-astra"})
						g.observe([]byte(`{"id":1,"result":{}}`))
					case "superseded":
						thread.ticket = "replacement"
						g.threads["chat"] = thread
					}
					return "next", emit(`["project"]`)
				default:
					if r.SessionID != "next" || r.Prompt != "continue" || r.Model != "gemini-helium-low" {
						t.Fatal("changed the accepted prompt, model or session")
					}
					calls++
					return "", context.Canceled
				}
			}
			err := g.runTask(t.Context(), b, "chat", "gemini-helium-low", geminiScope{}, geminiTask{Prompt: "continue"}, func(string) error { return nil }, geminiNative{})
			session, _ := g.session("chat")
			if test == "superseded" || test == "save_failure" {
				if err == nil || session != "old" || calls != 0 || g.threads["chat"].usage != prior {
					t.Fatal("committed a superseded or failed checkpoint")
				}
				return
			}
			if err != context.Canceled || calls != 1 || session != "next" {
				t.Fatalf("accepted task not delivered exactly once after handoff: calls=%d err=%v", calls, err)
			}
			delete(g.threads, "chat")
			saved, ok, err := g.desktopThread("thread/resume", "chat")
			if err != nil || !ok || saved.lastTurn != "first" {
				t.Fatal("lost prior turn on restart")
			}
			if test == "next_effort" {
				if saved.effort != "high" || saved.usage == nil || saved.usage.Window != 0 || strings.Contains(out.String(), "tokenUsage") {
					t.Fatal("carried a stale reading across effort change")
				}
				return
			}
			if test == "next_model" {
				if saved.model != "gpt-6.3-astra" || saved.usage != nil || strings.Contains(out.String(), "tokenUsage") {
					t.Fatal("overwrote the next selection or emitted a stale meter")
				}
				return
			}
			u := saved.usage
			if u == nil || u.Total.Tokens != 2050 || u.due(0) {
				t.Fatal("lost totals or would repeat compaction after restart")
			}
			if test == "unmeasured" {
				if u.Window != 0 || u.Last.Tokens != 0 || strings.Contains(out.String(), "tokenUsage") {
					t.Fatal("carried old occupancy forward")
				}
			} else if u.Window != 1000 || u.Last.Tokens != 75 || !strings.Contains(out.String(), "tokenUsage") {
				t.Fatal("lost the replacement meter")
			}
		})
	}
}
