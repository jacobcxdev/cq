package dots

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
