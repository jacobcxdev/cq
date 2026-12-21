package codexdesktop

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jacobcxdev/cq/internal/antigravity"
	"github.com/jacobcxdev/cq/internal/testutil"
)

func testGemini(t *testing.T) *geminiDesktop {
	t.Helper()
	home := t.TempDir()
	privateWindowsDotsTestAnchor(t, home)
	g := &geminiDesktop{root: filepath.Join(home, "agent"), config: t.TempDir(), binary: "test-agy", models: func(ctx context.Context, binary, dir string) ([]antigravity.Model, error) {
		return []antigravity.Model{{ID: "gemini-4-neon-high", Name: "Gemini Neon (High)"}, {ID: "gemini-4-neon-low", Name: "Gemini Neon (Low)"}, {ID: "gemini-4-carbon-medium", Name: "Gemini Carbon (Medium)"}}, nil
	}}
	t.Cleanup(g.close)
	return g
}

func TestGeminiPicker(t *testing.T) {
	g := testGemini(t)
	if err := g.discover(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(g.entries) != 2 {
		t.Fatalf("models = %v", g.entries)
	}
	m := g.entries[0]
	if m.Name != "Gemini Neon" || m.Slug != "cq-agy-gemini-4-neon" || m.Default != "high" || !slices.Equal(m.Efforts, []string{"low", "high"}) {
		t.Fatalf("first entry %#v", m)
	}
	if m.variants["low"] != "gemini-4-neon-low" {
		t.Fatal("lost provider model ID")
	}
	if err := os.WriteFile(filepath.Join(g.config, "gemini-account"), []byte("disconnected\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if g.enabled() {
		t.Fatal("removed account still active")
	}
}

func TestGeminiTaskIsolation(t *testing.T) {
	g := testGemini(t)
	captured := []antigravity.Request{}
	g.run = func(ctx context.Context, binary string, req antigravity.Request, emit func(string) error) (string, error) {
		captured = append(captured, req)
		return "session-a", emit("OK")
	}
	for _, thread := range []string{"A", "A", "B"} {
		if err := g.saveSelection(thread, geminiPrefix+"gemini-4-neon", "low"); err != nil {
			t.Fatal(err)
		}
		if err := g.execute(t.Context(), thread, antigravity.Request{Model: "gemini-4-neon-low", Prompt: "hello"}, "", func(s string) error { return nil }); err != nil {
			t.Fatal(err)
		}
	}
	if captured[0].SessionID != "" || captured[1].SessionID != "session-a" || captured[2].SessionID != "" || captured[0].Dir == captured[2].Dir || captured[0].Dir != captured[1].Dir {
		t.Fatalf("wrong session %+v", captured)
	}
}

func TestGeminiFirstTurnRetryAndReselection(t *testing.T) {
	g := testGemini(t)
	if err := g.saveSelection("chat", geminiPrefix+"gemini-4-neon", "low"); err != nil {
		t.Fatal(err)
	}
	failed := errors.New("failed first attempt")
	calls := 0
	g.run = func(_ context.Context, _ string, req antigravity.Request, emit func(string) error) (string, error) {
		calls++
		if calls == 1 {
			return "", failed
		}
		if calls == 2 && req.SessionID != "" || calls == 3 && req.SessionID != "saved" {
			t.Fatal("incorrect session on retry or reselection")
		}
		return "saved", emit("OK")
	}
	run := func() error {
		return g.execute(t.Context(), "chat", antigravity.Request{}, "", func(string) error { return nil })
	}
	if !errors.Is(run(), failed) {
		t.Fatal("lost initial error")
	}
	if err := run(); err != nil {
		t.Fatal(err)
	}
	if err := g.saveSelection("chat", geminiPrefix+"gemini-4-carbon", "medium"); err != nil {
		t.Fatal(err)
	}
	if err := run(); err != nil || calls != 3 {
		t.Fatalf("reselection failed: %v, calls=%d", err, calls)
	}
}

func TestGeminiLostSessionStopsResumedChat(t *testing.T) {
	g := testGemini(t)
	b := &cloudBridge{ctx: t.Context()}
	if _, _, err := geminiPrepare(t, g, b, `{"id":1,"method":"thread/start","params":{"model":"cq-agy-gemini-4-neon"}}`); err != nil {
		t.Fatal(err)
	}
	g.observe([]byte(`{"id":1,"result":{"thread":{"id":"chat"},"modelProvider":"cq-antigravity"}}`))
	calls := 0
	g.run = func(_ context.Context, _ string, req antigravity.Request, emit func(string) error) (string, error) {
		calls++
		return "saved", emit("OK")
	}
	run := func() error {
		return g.execute(t.Context(), "chat", antigravity.Request{Model: "gemini-4-neon-high"}, "", func(string) error { return nil })
	}
	if err := run(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(g.threadDir("chat"), "session.json")); err != nil {
		t.Fatal(err)
	}
	g.threads = nil
	if _, _, err := geminiPrepare(t, g, b, `{"id":2,"method":"thread/resume","params":{"threadId":"chat"}}`); err != nil {
		t.Fatal(err)
	}
	g.observe([]byte(`{"id":2,"result":{"thread":{"id":"chat"},"modelProvider":"cq-antigravity"}}`))
	if err := run(); !errors.Is(err, antigravity.ErrSessionUnavailable) || calls != 1 {
		t.Fatalf("resumed without saved session: %v, calls=%d", err, calls)
	}
}

func TestGeminiInput(t *testing.T) {
	for _, tc := range []struct {
		input string
		want  string
	}{
		{`[{"type":"text","text":"hello","text_elements":[]},{"type":"text","text":"there"}]`, "hello\nthere"},
		{`[{"type":"text","text":"hello"},{"type":"localImage","path":"/private/img"}]`, ""},
		{`[{"type":"skill","path":"/private/SKILL.md"}]`, ""},
		{`null`, ""}, {`[{"type":"text","text":" " }]`, ""},
	} {
		task, err := geminiInput(json.RawMessage(tc.input))
		got := task.Prompt
		if got != tc.want || (err != nil) != (tc.want == "") {
			t.Fatalf("got %q,%v for %s", got, err, tc.input)
		}
	}
}

func TestGeminiDiscoveryError(t *testing.T) {
	g := testGemini(t)
	g.models = func(context.Context, string, string) ([]antigravity.Model, error) {
		return nil, errors.New("raw diagnostic")
	}
	if err := g.discover(t.Context()); err == nil || strings.Contains(err.Error(), "diagnostic") {
		t.Fatalf("unsafe discovery result %v", err)
	}
}

func writeGeminiModelCache(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	// Windows can assign a different owner even under a private test home.
	testutil.SetMode(t, path, 0o600)
}

func TestGeminiCatalogueRefreshesForeignDefaults(t *testing.T) {
	g := testGemini(t)
	g.modelCache = filepath.Join(filepath.Dir(g.root), "models_cache.json")
	check := func(want string) {
		t.Helper()
		if err := g.discover(t.Context()); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(filepath.Join(g.root, "models.json"))
		if err != nil {
			t.Fatal(err)
		}
		var catalog struct {
			Models []struct {
				Slug     string
				Messages struct {
					Template string `json:"instructions_template"`
				} `json:"model_messages"`
			}
		}
		if json.Unmarshal(data, &catalog) != nil || len(catalog.Models) != 2 || g.revision != 1 {
			t.Fatal("re-probed the provider or lost models")
		}
		if (want != "" && !g.stockInstruction(geminiInstruction{text: want, kind: "model.base_instructions"}, g.cachedDefaults)) || (want == "" && len(g.cachedDefaults) != 0) {
			t.Fatal("stale stock defaults")
		}
		for _, m := range catalog.Models {
			if !desktopUsesACP(m.Slug) || m.Messages.Template != "" {
				t.Error("inherited a GPT default on Gemini")
			}
		}
	}
	check("")
	for _, tc := range []struct{ raw, want string }{
		{`{"models":[{"slug":"gpt-6","visibility":"list","priority":1,"base_instructions":"OLD"}]}`, "OLD"},
		{`{"models":[{"slug":"gpt-7","visibility":"list","priority":1,"model_messages":{"instructions_template":"NEW"}}]}`, "NEW"},
		{"broken", ""},
	} {
		if err := os.Remove(g.modelCache); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		writeGeminiModelCache(t, g.modelCache, []byte(tc.raw))
		check(tc.want)
	}
}
