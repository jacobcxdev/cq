package codexdesktop

import (
	"os"
	"testing"

	"github.com/jacobcxdev/cq/internal/modelregistry"
	"github.com/jacobcxdev/cq/internal/userdirs"
)

func TestDesktopNeedsRebind(t *testing.T) {
	const neon = "cq-agy-gemini-4-neon"
	for _, tc := range []struct {
		old, next string
		want      bool
	}{
		{"", neon, false},
		{neon, "", false},
		{"unknown", "unknown", false},
		{neon, "cq-agy-gemini-4-carbon", false},
		{neon, "gpt-6.3-astra", true},
		{"gpt-6.3-astra", "glm-5.4", true},
		{"glm-5.4", "grok-4.7", true},
		{"grok-4.7", "kimi-k3", true},
		{"kimi-k3", "deepseek-v4", true},
		{"gpt-6.3-astra", "o3", false},
		{"codex-mini", "gpt-6.2-sol", false},
		{"glm-5.4", "GLM-5.3[1M]", false},
		{"grok-4.7", "grok-4.6", false},
	} {
		for _, order := range [][2]string{{tc.old, tc.next}, {tc.next, tc.old}} {
			if got := desktopNeedsRebind(order[0], order[1], userdirs.Roots{}); got != tc.want {
				t.Errorf("%q → %q: got %v, want %v", order[0], order[1], got, tc.want)
			}
		}
	}
}

func TestDesktopNeedsRebindCatalogue(t *testing.T) {
	roots := userdirs.Roots{Cache: t.TempDir(), Config: t.TempDir()}
	const registry = `{"version":1,"models":[
		{"source":"native","id":"native","provider":"zai"},
		{"source":"native","id":"glm-a","provider":"opencode-go","context_window":10000,"shared_budget":{"provider_name":"OpenCode Go"}},
		{"source":"native","id":"glm-b","provider":"opencode-go","context_window":10000,"shared_budget":{"provider_name":"OpenCode Go"}},
		{"source":"native","id":"glm-c","provider":"zai"}
	],"shared_budget_models":{"glm-c":[
		{"source":"native","id":"glm-c","provider":"future","context_window":10000,"shared_budget":{"provider_name":"Future"}}
	]}}`
	const overlays = `{"version":1,"models":[{"id":"gpt-overlay","provider":"zai"},{"id":"native","provider":"grok"}]}`
	if err := os.WriteFile(modelregistry.CodexRegistryCachePath(roots), []byte(registry), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(modelregistry.OverlayPath(roots), []byte(overlays), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		old, next string
		want      bool
	}{
		{"native", "GPT-overlay[1m]", false},
		{"gpt-overlay", "gpt-6.3-astra", true},
		{"glm-a", "glm-b", true},
		{"glm-a", "glm-a[1m]", false},
		{"glm-c", "native", true},
	} {
		if got := desktopNeedsRebind(tc.old, tc.next, roots); got != tc.want {
			t.Errorf("%q → %q: got %v, want %v", tc.old, tc.next, got, tc.want)
		}
	}
}

func TestDirectDesktopTools(t *testing.T) {
	h := &cloudHarness{b: &cloudBridge{deps: cloudStdioDependencies{environment: []string{"OPENAI_BASE_URL=http://127.0.0.1:12345"}}}}
	const dotted = "features.code_mode.direct_only_tool_namespaces"
	for _, tc := range []struct {
		model, config, want string
	}{
		{"glm-5.4", `{"features.code_mode.direct_only_tool_namespaces":["other"]}`, `{"features.code_mode.direct_only_tool_namespaces":["other","codex_app"]}`},
		{"grok-4.7", `{"features":{"code_mode":{"enabled":false,"direct_only_tool_namespaces":["other"]},"a":true}}`, `{"features":{"code_mode":{"enabled":false,"direct_only_tool_namespaces":["other","codex_app"]},"a":true}}`},
		{"kimi-k3", `{"features.code_mode":{"direct_only_tool_namespaces":[]},"unrelated":9007199254740993}`, `{"features.code_mode":{"direct_only_tool_namespaces":["codex_app"]},"unrelated":9007199254740993}`},
		{"glm-5.4", `{"features.code_mode.direct_only_tool_namespaces":["codex_app"]}`, ""},
		{"glm-5.4", `{"features":{"code_mode":42}}`, ""},
		{"glm-5.4", `{"features.code_mode.direct_only_tool_namespaces":{}}`, ""},
		{"gpt-6.3-astra", "{}", ""},
		{"cq-agy-gemini-helium", "{}", ""},
		{"", "{}", ""},
	} {
		params := cloudMessage{"model": cloudHarnessRaw(tc.model), "config": []byte(tc.config)}
		changed := h.directDesktopTools(params)
		want := tc.want
		if want == "" {
			want = tc.config
		}
		if changed != (tc.want != "") || cloudHarnessID(params["config"]) != cloudHarnessID([]byte(want)) {
			t.Errorf("%q config %s became %s", tc.model, tc.config, params["config"])
		}
		if changed && h.directDesktopTools(params) {
			t.Errorf("duplicate rewrite for %s", tc.model)
		}
	}
	params := cloudMessage{"model": cloudHarnessRaw("glm-5.4"), "modelProvider": cloudHarnessRaw("external"), "config": cloudHarnessRaw(cloudMessage{dotted: []byte("[]")})}
	if h.directDesktopTools(params) {
		t.Fatal("changed an unrelated provider")
	}
}
