package codexdesktop

import (
	"bytes"
	"encoding/json"
	"github.com/jacobcxdev/cq/internal/antigravity"
	"testing"
)

func TestGeminiWindowIsScopedAndRestored(t *testing.T) {
	g := testGemini(t)
	g.display = testGeminiDisplay(t)
	var out bytes.Buffer
	b := &cloudBridge{ctx: t.Context(), output: &out}
	const model = geminiPrefix + "gemini-4-neon"
	g.threads = map[string]geminiThread{"A": {model: model, turn: "current", provider: "openai", ticket: "ticket"}}
	turn := geminiTurn{g: g, b: b, thread: "A", turn: "old"}
	u := antigravity.Usage{Used: 970, Size: 1000}
	turn.usage(model, "low", u)
	if out.Len() != 0 {
		t.Fatal("accepted stale turn")
	}
	turn.turn = "current"
	turn.usage(model, "low", u)
	u.Used = 225
	u.Turn = &antigravity.TurnUsage{InputTokens: 1450, OutputTokens: 50, ThoughtTokens: 17, TotalTokens: 1500}
	turn.usage(model, "low", u)
	got := g.threads["A"].usage
	if got == nil || got.Last.Tokens != 225 || got.Total.Tokens != 1500 || got.Total.Reasoning != 17 || got.Window != 1000 {
		t.Fatalf("incorrect post-compaction usage %+v", got)
	}
	g.observe([]byte(`{"method":"turn/completed","params":{"threadId":"A","turn":{"id":"current","status":"completed"}}}`))
	g.threads = nil
	if _, _, err := geminiPrepare(t, g, b, `{"id":2,"method":"thread/resume","params":{"threadId":"A"}}`); err != nil {
		t.Fatal(err)
	}
	reply := g.observe([]byte(`{"id":2,"result":{"thread":{"id":"A"},"modelProvider":"openai"}}`))
	lines := bytes.Split(bytes.TrimSpace(reply), []byte("\n"))
	if len(lines) != 2 || !json.Valid(lines[0]) || !bytes.Equal(lines[1], cloudHarnessRaw(got.notification("A", "current"))) {
		t.Fatalf("missing restored window: %s", reply)
	}
	g.track("3", geminiRPC{thread: "A", method: "thread/settings/update", model: "gpt-test", provider: "openai"})
	g.observe([]byte(`{"id":3,"result":{}}`))
	if g.threads["A"].usage != nil {
		t.Fatal("another model inherited Gemini usage")
	}
}

func TestGeminiWindowIgnoresPreviousModelWhileTurnFinishes(t *testing.T) {
	g := testGemini(t)
	var out bytes.Buffer
	const model = geminiPrefix + "gemini-4-neon"
	g.threads = map[string]geminiThread{"A": {model: model, turn: "current", provider: "openai", ticket: "ticket"}}
	turn := geminiTurn{g: g, b: &cloudBridge{ctx: t.Context(), output: &out}, thread: "A", turn: "current"}
	report := turn.usageFor("gemini-4-neon-low")
	snapshot := antigravity.Usage{Used: 970, Size: 1000}
	report(snapshot)
	if out.Len() == 0 {
		t.Fatal("missing initial measurement")
	}
	g.track("1", geminiRPC{method: "thread/settings/update", thread: "A", model: geminiPrefix + "gemini-4-carbon", provider: "openai"})
	g.observe([]byte(`{"id":1,"result":{}}`))
	out.Reset()
	snapshot.Turn = &antigravity.TurnUsage{InputTokens: 960, OutputTokens: 10, TotalTokens: 970}
	report(snapshot)
	if g.threads["A"].usage != nil || out.Len() != 0 {
		t.Fatal("a late Neon report reached Carbon")
	}
}

func TestGeminiMeterInterruptionAndEffortChange(t *testing.T) {
	for _, change := range []string{"effort", "interrupt"} {
		t.Run(change, func(t *testing.T) {
			g := testGemini(t)
			g.display = testGeminiDisplay(t)
			var out bytes.Buffer
			const model = geminiPrefix + "gemini-4-neon"
			thread := geminiThread{model: model, effort: "low", turn: "pending", lastTurn: "known", provider: "openai", ticket: "ticket"}
			g.threads = map[string]geminiThread{"chat": thread}
			if err := g.saveDesktopSelection("chat", thread.selection()); err != nil {
				t.Fatal(err)
			}
			turn := geminiTurn{g: g, b: &cloudBridge{output: &out}, thread: "chat", turn: "pending"}
			report := turn.usageFor("gemini-4-neon-low")
			report(antigravity.Usage{Used: 1, Size: 1000, Turn: &antigravity.TurnUsage{TotalTokens: 1210}})
			report(antigravity.Usage{Used: 920, Size: 1000})
			if change == "effort" {
				g.track("1", geminiRPC{method: "thread/settings/update", thread: "chat", model: model, effort: "high", provider: "openai"})
				g.observe([]byte(`{"id":1,"result":{}}`))
			} else {
				g.observe([]byte(`{"method":"turn/completed","params":{"threadId":"chat","turn":{"id":"pending","status":"interrupted"}}}`))
			}
			out.Reset()
			report(antigravity.Usage{Used: 945, Size: 1000})
			active := g.threads["chat"]
			if out.Len() != 0 || active.usage == nil || active.usage.Window != 0 || active.usage.Last.Tokens != 0 || active.usage.Total.Tokens != 1210 {
				t.Fatalf("stale provider reading or lost totals: %+v", active.usage)
			}
			delete(g.threads, "chat")
			saved, ok, err := g.desktopThread("thread/resume", "chat")
			if err != nil || !ok || saved.lastTurn != "known" || saved.usage == nil || *active.usage != *saved.usage {
				t.Fatal("resumed with a stale meter or advanced the cursor")
			}
		})
	}
}

func TestGeminiResumedChildAncestry(t *testing.T) {
	const model = geminiPrefix + "gemini-helium"
	for _, tc := range []struct {
		path, parent string
		invalid      bool
	}{{"", "owner", false}, {"/root/worker", "owner", false}, {"", "child", true}, {"", "", true}} {
		g := testGemini(t)
		reply := func(parent string) []byte {
			g.track("1", geminiRPC{method: "thread/resume", thread: "child", model: model, provider: "openai", lastTurn: "previous"})
			spawn := map[string]string{"parent_thread_id": parent, "agent_path": tc.path}
			thread := map[string]any{"id": "child", "source": map[string]any{"subAgent": map[string]any{"thread_spawn": spawn}}}
			return g.observe(cloudHarnessRaw(map[string]any{"id": 1, "result": map[string]any{"thread": thread, "modelProvider": "openai", "model": model}}))
		}
		if rejected := len(cloudHarnessObject(reply(tc.parent))["error"]) > 0; rejected != tc.invalid {
			t.Fatalf("unexpected rejection=%t on parent %q", rejected, tc.parent)
		}
		if tc.invalid {
			continue
		}
		if current := g.threads["child"]; current.parent != tc.parent || current.path != tc.path || current.lastTurn != "previous" {
			t.Fatal("resume lost native child identity or cursor")
		}
		if len(cloudHarnessObject(reply("other"))["error"]) == 0 || g.threads["child"].parent != tc.parent {
			t.Fatal("accepted changed ancestry")
		}
		g.observe([]byte(`{"method":"thread/reverted","params":{"threadId":"child"}}`))
		if current := g.threads["child"]; current.parent != tc.parent || current.lastTurn != "" || !current.needsHistory {
			t.Fatal("reverted child kept discarded history")
		}
	}
}

func TestGeminiDeferredUsage(t *testing.T) {
	const model = geminiPrefix + "gemini-4-neon"
	for _, when := range []string{"active", "completed", "next", "failed", "retired", "closed", "compacted", "different effort"} {
		t.Run(when, func(t *testing.T) {
			g := testGemini(t)
			g.display = testGeminiDisplay(t)
			var out bytes.Buffer
			b := &cloudBridge{ctx: t.Context(), output: &out}
			s := &geminiSession{}
			g.warm = map[string]*geminiSession{"A": s}
			defer delete(g.warm, "A")
			g.threads = map[string]geminiThread{"A": {model: model, effort: "low", turn: "current", ticket: "ticket", provider: "openai"}}
			turn := geminiTurn{g: g, b: b, thread: "A", turn: "current", warm: s}
			report := turn.deferredUsageFor("gemini-4-neon-low")
			complete := func() {
				g.observe([]byte(`{"method":"turn/completed","params":{"threadId":"A","turn":{"id":"current","status":"completed"}}}`))
			}
			if when != "active" {
				complete()
			}
			thread := g.threads["A"]
			switch when {
			case "next":
				thread.ticket = "new"
			case "failed":
				thread.lastTurn = "prior"
			case "retired":
				delete(g.warm, "A")
			case "closed":
				g.closed = true
			case "compacted":
				thread.lastTurn = "compact"
			case "different effort":
				thread.effort = "high"
			}
			g.threads["A"] = thread
			u := antigravity.Usage{Used: 79, Size: 400, Turn: &antigravity.TurnUsage{TotalTokens: 51}}
			report(u)
			report(u)
			if when == "active" {
				complete()
			}
			got := g.threads["A"].usage
			if when != "active" && when != "completed" {
				if got != nil || out.Len() != 0 {
					t.Fatal("late meter affected a different turn")
				}
				return
			}
			if got == nil || got.Total.Tokens != 51 || got.Last.Tokens != 79 || bytes.Count(out.Bytes(), []byte("tokenUsage/updated")) != 1 {
				t.Fatal("meter lost or counted twice")
			}
			g.threads = nil
			if _, _, err := geminiPrepare(t, g, b, `{"id":2,"method":"thread/resume","params":{"threadId":"A"}}`); err != nil {
				t.Fatal(err)
			}
			raw := g.observe([]byte(`{"id":2,"result":{"thread":{"id":"A"},"modelProvider":"openai"}}`))
			if !bytes.Contains(raw, cloudHarnessRaw(got.notification("A", "current"))) {
				t.Fatal("lost late meter on restart")
			}
		})
	}
}
