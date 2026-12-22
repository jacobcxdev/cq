package codexdesktop

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/antigravity"
)

type runtimeFixture struct {
	warm   antigravity.Request
	turns  []antigravity.Request
	closed chan struct{}
}

func (r *runtimeFixture) Prewarm(_ context.Context, _ string, req antigravity.Request) error {
	r.warm = req
	return nil
}
func (r *runtimeFixture) Run(_ context.Context, _ string, req antigravity.Request, emit func(string) error) (string, error) {
	r.turns = append(r.turns, req)
	return "session", emit("reply")
}
func (r *runtimeFixture) Close() error { close(r.closed); return nil }

func TestGeminiSessionReuse(t *testing.T) {
	g := testGemini(t)
	if err := g.discover(t.Context()); err != nil {
		t.Fatal(err)
	}
	const id = "fixture"
	const slug = "cq-agy-gemini-4-neon"
	var created []*runtimeFixture
	g.newRuntime = func() geminiRuntime {
		r := &runtimeFixture{closed: make(chan struct{})}
		created = append(created, r)
		return r
	}
	selectModel := func(model, effort string) {
		g.track("1", geminiRPC{thread: id, method: "thread/settings/update", provider: "openai", model: model, effort: effort})
		g.observe([]byte(`{"id":1,"result":{}}`))
	}
	selectModel(slug, "low")
	if len(created) != 1 {
		t.Fatal("selection did not start warmup")
	}
	first := created[0]
	b := &cloudBridge{ctx: t.Context()}
	for _, prompt := range []string{"one", "two"} {
		err := g.runTask(t.Context(), b, id, "gemini-4-neon-low", geminiScope{}, geminiTask{Prompt: prompt}, func(string) error { return nil }, geminiNative{})
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(created) != 1 || len(first.turns) != 2 || first.turns[0].SessionID != "" || first.turns[1].SessionID != "session" || first.turns[0].Instructions != first.turns[1].Instructions || first.turns[1].Prompt != "two" {
		t.Fatal("did not reuse warm conversation")
	}
	if w := first.warm; w.Prompt != "" || w.Instructions != "" || len(w.MCPServers) != 0 || w.Model != "gemini-4-neon-low" || w.Dir != first.turns[0].Dir {
		t.Fatal("warmup included turn data or selected wrong model")
	}
	selectModel(slug, "high")
	if len(created) != 2 {
		t.Fatal("effort switch did not rotate runtime")
	}
	selectModel("gpt-test", "high")
	for _, r := range created {
		select {
		case <-r.closed:
		case <-time.After(5 * time.Second):
			t.Fatal("obsolete process survived switch")
		}
	}
	if len(g.warm) != 0 {
		t.Fatal("retained runtime on native selection")
	}
}

func TestGeminiSeparateSessions(t *testing.T) {
	g := testGemini(t)
	g.newRuntime = func() geminiRuntime { return &runtimeFixture{closed: make(chan struct{})} }
	a := g.acquireSession("one", "m")
	b := g.acquireSession("two", "m")
	if a == nil || b == nil || a == b {
		t.Fatal("runtime shared across conversations")
	}
	bind := func(s *geminiSession) string {
		cfg, done, err := s.bridge.Bind(t.Context(), []antigravity.Tool{{Name: "read_test", InputSchema: map[string]any{"type": "object"}, Call: func(context.Context, json.RawMessage) (string, error) { return "", errors.New("unexpected") }}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer done()
		return cfg["url"].(string)
	}
	if bind(a) == bind(b) {
		t.Fatal("shared tool endpoint")
	}
	g.releaseSession("one", a)
	g.releaseSession("two", b)
	g.threads = map[string]geminiThread{"one": {}, "two": {}}
	g.observe([]byte(`{"method":"thread/closed","params":{"threadId":"one"}}`))
	if g.warm["one"] != nil || g.warm["two"] != b {
		t.Fatal("closed wrong conversation")
	}
	g.observe([]byte(`{"method":"thread/reverted","params":{"threadId":"two"}}`))
	if len(g.warm) != 0 {
		t.Fatal("reverted thread retained process")
	}
}
