package dots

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
	g.threads = map[string]geminiThread{"A": {model: model, turn: "current", provider: geminiProvider, ticket: "ticket"}}
	turn := geminiTurn{g: g, b: b, thread: "A", turn: "old"}
	u := antigravity.Usage{Used: 970, Size: 1000}
	turn.usage(model, u)
	if out.Len() != 0 {
		t.Fatal("accepted stale turn")
	}
	turn.turn = "current"
	turn.usage(model, u)
	u.Used = 225
	u.Turn = &antigravity.TurnUsage{InputTokens: 1450, OutputTokens: 50, ThoughtTokens: 17, TotalTokens: 1500}
	turn.usage(model, u)
	got := g.threads["A"].usage
	if got == nil || got.Last.Tokens != 225 || got.Total.Tokens != 1500 || got.Total.Reasoning != 17 || got.Window != 1000 {
		t.Fatalf("incorrect post-compaction usage %+v", got)
	}
	g.observe([]byte(`{"method":"turn/completed","params":{"threadId":"A","turn":{"id":"current","status":"completed"}}}`))
	g.threads = nil
	if _, _, err := geminiPrepare(t, g, b, `{"id":2,"method":"thread/resume","params":{"threadId":"A"}}`); err != nil {
		t.Fatal(err)
	}
	reply := g.observe([]byte(`{"id":2,"result":{"thread":{"id":"A"},"modelProvider":"cq-antigravity"}}`))
	lines := bytes.Split(bytes.TrimSpace(reply), []byte("\n"))
	if len(lines) != 2 || !json.Valid(lines[0]) || !bytes.Equal(lines[1], cloudHarnessRaw(got.notification("A", "current"))) {
		t.Fatalf("missing restored window: %s", reply)
	}
	g.track("3", geminiRPC{thread: "A", method: "thread/settings/update", model: "gpt-test", provider: geminiProvider})
	g.observe([]byte(`{"id":3,"result":{}}`))
	if g.threads["A"].usage != nil {
		t.Fatal("another model inherited Gemini usage")
	}
}

func TestGeminiWindowIgnoresPreviousModelWhileTurnFinishes(t *testing.T) {
	g := testGemini(t)
	var out bytes.Buffer
	const model = geminiPrefix + "gemini-4-neon"
	g.threads = map[string]geminiThread{"A": {model: model, turn: "current", provider: geminiProvider, ticket: "ticket"}}
	turn := geminiTurn{g: g, b: &cloudBridge{ctx: t.Context(), output: &out}, thread: "A", turn: "current"}
	report := turn.usageFor("gemini-4-neon-low")
	snapshot := antigravity.Usage{Used: 970, Size: 1000}
	report(snapshot)
	if out.Len() == 0 {
		t.Fatal("missing initial measurement")
	}
	g.track("1", geminiRPC{method: "thread/settings/update", thread: "A", model: geminiPrefix + "gemini-4-carbon", provider: geminiProvider})
	g.observe([]byte(`{"id":1,"result":{}}`))
	out.Reset()
	snapshot.Turn = &antigravity.TurnUsage{InputTokens: 960, OutputTokens: 10, TotalTokens: 970}
	report(snapshot)
	if g.threads["A"].usage != nil || out.Len() != 0 {
		t.Fatal("a late Neon report reached Carbon")
	}
}
