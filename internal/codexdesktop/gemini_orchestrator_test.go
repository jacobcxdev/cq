package codexdesktop

import (
	"context"
	"path/filepath"
	"slices"
	"testing"

	"github.com/jacobcxdev/cq/internal/antigravity"
)

func TestGeminiOrchestratorProjection(t *testing.T) {
	const base = "gemini-pro-orchestrator"
	const executor = "gemini-4-hydrogen-high"
	families := []struct {
		planner, slug, name string
		levels              []string
	}{
		{"gemini-4-neon", base + "-neon", "Orchestrator (Neon)", []string{"low", "medium", "high", "xhigh"}},
		{"gemini-4-carbon", base, "Orchestrator (Carbon)", []string{"low", "medium", "high"}},
		{"claude-opus-5-5", base + "-opus", "Orchestrator (Opus)", []string{"low", "medium", "high"}},
	}
	models := []antigravity.Model{{ID: base + "-neon", Name: families[0].name}, {ID: base, Name: families[1].name}, {ID: executor, Name: "Gemini Hydrogen"}}
	var pairs []antigravity.OrchestratorVariant
	for _, f := range families {
		for _, level := range f.levels {
			id := f.planner + "-" + level
			models = append(models, antigravity.Model{ID: id, Name: f.planner})
			pairs = append(pairs, antigravity.OrchestratorVariant{Planner: id, Executor: executor})
		}
	}
	g := testGemini(t)
	g.entries = geminiOrchestratorEntries(models, pairs)
	if len(g.entries) != 7 {
		t.Fatalf("catalogue size = %d", len(g.entries))
	}
	var received []antigravity.Request
	g.run = func(_ context.Context, _ string, r antigravity.Request, _ func(string) error) (string, error) {
		received = append(received, r)
		return "session", nil
	}
	for i, f := range families {
		e := g.entries[i]
		if e.Name != f.name || e.Slug != geminiPrefix+f.slug || e.Default != "high" || !slices.Equal(e.Efforts, f.levels) {
			t.Fatalf("wrong picker entry %+v", e)
		}
		picker := e.picker()["supportedReasoningEfforts"].([]map[string]string)
		if !slices.Contains(e.picker()["inputModalities"].([]string), "image") || !slices.Contains(e.native()["input_modalities"].([]string), "image") {
			t.Errorf("%s did not advertise image inputs in both catalogues", f.name)
		}
		native := e.native()["supported_reasoning_levels"].([]map[string]string)
		if len(picker) != len(f.levels) || len(native) != len(f.levels) {
			t.Fatal("picker/native mismatch")
		}
		for j, level := range f.levels {
			variant := f.slug + "-" + level
			slug, effort := g.variantSelection(variant)
			if slug != e.Slug || effort != level || e.variants[level] != variant || picker[j]["reasoningEffort"] != level || native[j]["effort"] != level {
				t.Fatalf("round trip %s: %s %s", variant, slug, effort)
			}
			if _, err := g.runPrompt(t.Context(), antigravity.Request{Model: variant}, nil); err != nil {
				t.Fatal(err)
			}
			got := received[len(received)-1]
			if got.Model != variant || got.Orchestrator.Planner != f.planner+"-"+level || got.Orchestrator.Executor != executor {
				t.Fatalf("%s: %+v", variant, got.Orchestrator)
			}
		}
	}
	for _, id := range []string{base, base + "-neon", executor, "claude-opus-5-5-low"} {
		if _, err := g.runPrompt(t.Context(), antigravity.Request{Model: id}, nil); err != nil || received[len(received)-1].Orchestrator != (antigravity.OrchestratorVariant{}) {
			t.Fatalf("changed original route %s", id)
		}
	}
	if g.entries[1].variants["default"] != base {
		t.Fatal("lost legacy selection")
	}
	if err := g.saveSelection("chat", geminiPrefix+base+"-opus", "high"); err != nil {
		t.Fatal(err)
	}
	if err := SaveJSON(filepath.Join(g.threadDir("chat"), "session.json"), "before"); err != nil {
		t.Fatal(err)
	}
	calls := 0
	g.run = func(_ context.Context, _ string, r antigravity.Request, emit func(string) error) (string, error) {
		calls++
		if r.Orchestrator.Planner != "claude-opus-5-5-high" || r.Orchestrator.Executor != executor {
			t.Fatalf("checkpoint %d lost roles", calls)
		}
		if calls == 1 {
			return "before", emit(`{"goal":"test","state":"ok","next":"done","facts":["receipt"]}`)
		}
		return "after", emit(`["receipt"]`)
	}
	_, _, err := (geminiTurn{g: g, thread: "chat"}).checkpoint(t.Context(), base+"-opus-high", nil, func(antigravity.Usage) {})
	if err != nil || calls != 2 {
		t.Fatalf("checkpoint: %d calls: %v", calls, err)
	}
}
