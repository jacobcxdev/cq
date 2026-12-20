package dots

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestGeminiContextUsesOnlyExplicitSettings(t *testing.T) {
	for _, source := range []string{"user", "project", "sessionFlags", "enterpriseManaged", "packagedDefaults", "system", "mdm", ""} {
		t.Run(source, func(t *testing.T) {
			data := cloudMessage{
				"origins": cloudHarnessRaw(map[string]any{"developer_instructions": map[string]any{"name": map[string]string{"type": source}, "version": "v"}}),
				"config":  cloudHarnessRaw(map[string]any{"developer_instructions": "use the configured style", "other": "hidden", "features": map[string]bool{"omit_skill_descriptions": false}, "skills": map[string]int{"max_context_tokens": 2500}}),
			}
			got := geminiSettings(data)
			if (got.instructions == "use the configured style") != (source == "user" || source == "project") || !got.descriptions || got.skillChars != 10000 {
				t.Fatal("wrong context selection")
			}
			data["config"] = cloudHarnessRaw(map[string]any{"developer_instructions": "-----BEGIN PRIVATE KEY-----", "skills": map[string]int{"max_context_tokens": 10001}})
			if unsafe := geminiSettings(data); unsafe.instructions != "" || unsafe.descriptions || unsafe.skillChars != 8000 {
				t.Fatal("unsafe or invalid configuration accepted")
			}
		})
	}
}

func TestGeminiSkillInventoryPrefersLocations(t *testing.T) {
	path := filepath.Join(t.TempDir(), strings.Repeat("plugins/", 15), "SKILL.md")
	skills := []geminiSkill{{Name: "alpha", Path: path, Description: "first description", Enabled: true}, {Name: "beta", Path: path, Description: "second description", Enabled: true}, {Name: "disabled", Path: path}}
	opts := geminiSettings(nil)
	check := func(wantDescription bool) {
		t.Helper()
		got := opts.skillIndex(skills)
		if !strings.Contains(got, " alpha ") || !strings.Contains(got, " beta ") || !strings.Contains(got, "SKILL.md") || strings.Contains(got, "disabled") || strings.Contains(got, "first description") != wantDescription {
			t.Fatalf("bad skill metadata %q", got)
		}
	}
	check(false)
	opts.descriptions = true
	check(true)
	skills[0].Description = strings.Repeat("x ", 4500)
	check(false)
	opts.skillChars = 1
	if !strings.Contains(opts.skillIndex(skills), "codex_skills") {
		t.Fatal("missing discovery fallback")
	}
}
