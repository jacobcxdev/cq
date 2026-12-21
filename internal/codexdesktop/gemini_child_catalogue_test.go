package codexdesktop

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestGeminiChildCatalogue(t *testing.T) {
	g := testGemini(t)
	g.modelCache = filepath.Join(g.root, "models_cache.json")
	model := func(slug string) map[string]any {
		record := (&geminiEntry{Slug: slug, Name: slug, Default: "high", Efforts: []string{"low", "high"}}).native()
		record["description"] = "Native " + slug
		return record
	}
	astra := model("gpt-6.3-astra")
	astra["model_messages"] = map[string]string{"instructions_template": "DEFAULT", "other": "Astra only"}
	astra["multi_agent_reasoning_effort"] = "persistent"
	astra["supported_reasoning_levels"] = []map[string]string{{"effort": "high"}, {"effort": "persistent"}}
	glm, grok, shared := model("glm-5-turbo"), model("grok-4.7"), model("kimi-k3")
	glm["supported_reasoning_levels"] = []string{}
	glm["base_instructions"] = "GLM only"
	hidden, disabled := model("gpt-hidden"), model("disabled")
	hidden["visibility"], disabled["supported_in_api"] = "hide", false
	check := func(want ...map[string]any) {
		t.Helper()
		if err := g.discover(t.Context()); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(filepath.Join(g.root, "models.json"))
		if err != nil {
			t.Fatal(err)
		}
		var got struct{ Models []map[string]any }
		if err := json.Unmarshal(data, &got); err != nil {
			t.Fatal(err)
		}
		entries := g.modelEntries()
		if len(entries) != 2 || len(got.Models) != len(entries)+len(want) || g.revision != 1 {
			t.Fatalf("unexpected picker, published models or discovery count: %d, %d, %d", len(entries), len(got.Models), g.revision)
		}
		for i, entry := range entries {
			if got.Models[i]["slug"] != entry.Slug || g.nativeChildModel(entry.Slug) {
				t.Fatal("cache replaced an ACP model")
			}
		}
		for i, expected := range want {
			slug := expected["slug"].(string)
			if string(cloudHarnessRaw(got.Models[len(entries)+i])) != string(cloudHarnessRaw(expected)) {
				t.Errorf("native metadata changed for %s", slug)
			}
			if !g.nativeChildModel(slug) {
				t.Errorf("wrong eligibility for %s", slug)
			}
		}
	}
	check()
	if g.nativeChildModel("gpt-6.3-astra") {
		t.Fatal("fabricated a child without a native catalogue")
	}
	if err := SaveJSON(g.modelCache, map[string]any{"models": []any{
		astra, glm, grok, shared, hidden, disabled, glm, model("cq-agy-gemini-4-neon"), model(""), nil,
	}}); err != nil {
		t.Fatal(err)
	}
	check(astra, glm, grok, shared)
	if g.nativeChildModel("gpt-hidden") || g.nativeChildModel("disabled") || g.nativeChildModel("unknown") || g.nativeChildModel("") {
		t.Fatal("accepted an unavailable child")
	}
	// The template is unchanged, but a model disappeared and another changed effort.
	grok["default_reasoning_level"] = "low"
	if err := SaveJSON(g.modelCache, map[string]any{"models": []any{astra, grok}}); err != nil {
		t.Fatal(err)
	}
	check(astra, grok)
	if g.nativeChildModel("glm-5-turbo") {
		t.Fatal("retained a removed model")
	}
	if err := os.Remove(g.modelCache); err != nil {
		t.Fatal(err)
	}
	check()
	if g.nativeChildModel("gpt-6.3-astra") {
		t.Fatal("missing cache retained the previous child catalogue")
	}
}

func TestGeminiChildCatalogueConcurrentRefresh(t *testing.T) {
	g := testGemini(t)
	g.modelCache = filepath.Join(g.root, "models_cache.json")
	const slug = "glm-5.4"
	child := (&geminiEntry{Slug: slug, Name: slug, Default: "max", Efforts: []string{"max"}}).native()
	if err := SaveJSON(g.modelCache, map[string]any{"models": []any{child}}); err != nil {
		t.Fatal(err)
	}
	if err := g.discover(t.Context()); err != nil {
		t.Fatal(err)
	}
	child["description"] = "Updated"
	if err := SaveJSON(g.modelCache, map[string]any{"models": []any{child}}); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if !g.nativeChildModel(slug) {
				t.Error("lost a native model during refresh")
			}
			if err := g.discover(t.Context()); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
}
