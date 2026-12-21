package codexdesktop

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jacobcxdev/cq/internal/antigravity"
	"github.com/jacobcxdev/cq/internal/modelregistry"
	"github.com/jacobcxdev/cq/internal/userdirs"
)

func TestDesktopPickerProviderOrder(t *testing.T) {
	for _, tc := range []struct {
		name, order string
		want        []string
	}{
		{"default", "[]", []string{"first", "second", "cq-agy-gemini-4-neon", "cq-agy-gemini-4-carbon", "z2", "z1", "grok"}},
		{"invalid order retains overlays", "false", []string{"first", "second", "cq-agy-gemini-4-neon", "cq-agy-gemini-4-carbon", "z2", "z1", "grok"}},
		{"partial", `["gemini","grok","gemini","unused"]`, []string{"cq-agy-gemini-4-neon", "cq-agy-gemini-4-carbon", "grok", "first", "second", "z2", "z1"}},
		{"absent", `["zai"]`, []string{"z2", "z1", "first", "second", "grok"}},
		{"failed", `["grok"]`, []string{"grok", "first", "second", "z2", "z1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := testGemini(t)
			if tc.name == "absent" {
				g.binary = ""
			} else if tc.name == "failed" {
				g.models = func(context.Context, string, string) ([]antigravity.Model, error) { return nil, errors.New("offline") }
			}
			cfg := `{"version":1,"model_picker_provider_order":` + tc.order + `,"models":[{"provider":"grok","id":"grok"},{"provider":"zai","id":"z1"},{"provider":"zai","id":"z2"},{"provider":"zai","id":"absent"}]}`
			if err := os.WriteFile(filepath.Join(g.config, "models.json"), []byte(cfg), 0600); err != nil {
				t.Fatal(err)
			}
			out := &bytes.Buffer{}
			b := &cloudBridge{ctx: t.Context(), output: out}
			if _, handled, err := geminiPrepare(t, g, b, `{"id":7,"method":"model/list","params":{}}`); err != nil || handled {
				t.Fatalf("prepare: %v %v", handled, err)
			}
			reply := []byte(`{"id":7,"result":{"data":[{"model":"z2"},{"model":"first","isDefault":true,"future":43},{"id":"z1"},{"model":"second"},{"model":"grok"}],"nextCursor":null}}`)
			if v := g.observe(reply); v != nil {
				t.Fatalf("unhandled: %s", v)
			}
			b.workers.Wait()
			var result struct {
				Result struct {
					Data []struct {
						ID, Model string
						IsDefault bool
						Future    int
					}
				}
			}
			if err := json.Unmarshal(out.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, m := range result.Result.Data {
				if m.Model == "first" && (!m.IsDefault || m.Future != 43) {
					t.Fatal("lost native metadata")
				}
				if m.Model != "" {
					got = append(got, m.Model)
				} else {
					got = append(got, m.ID)
				}
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("got %v want %v", got, tc.want)
			}
		})
	}
}

func TestDesktopPickerRegistryOrder(t *testing.T) {
	roots := userdirs.Roots{Config: t.TempDir(), Cache: t.TempDir()}
	const registry = `{"version":1,"models":[
		{"source":"native","id":"open","provider":"opencode-go","context_window":10000,"shared_budget":{"provider_name":"OpenCode Go"}},
		{"source":"native","id":"other","provider":"future","context_window":10000,"shared_budget":{"provider_name":"Future"}},
		{"source":"native","id":"z","provider":"zai"}
	]}`
	if err := os.WriteFile(modelregistry.CodexRegistryCachePath(roots), []byte(registry), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ config, want string }{
		{`{"model_picker_provider_order":["OpenCode"]}`, "open,gpt,z,other"},
		{`{"model_picker_provider_order":["opencode-go"]}`, "open,gpt,z,other"},
		{`{"model_picker_provider_order":false}`, "gpt,z,open,other"},
	} {
		if err := os.WriteFile(modelregistry.OverlayPath(roots), []byte(tc.config), 0o600); err != nil {
			t.Fatal(err)
		}
		var rows []json.RawMessage
		if err := json.Unmarshal([]byte(`[{"id":"other"},{"id":"z"},{"id":"open"},{"id":"gpt"}]`), &rows); err != nil {
			t.Fatal(err)
		}
		orderPicker(rows, roots)
		var ids []string
		for _, raw := range rows {
			ids = append(ids, cloudHarnessString(cloudHarnessObject(raw), "id"))
		}
		if got := strings.Join(ids, ","); got != tc.want {
			t.Fatalf("config %s: got %s, want %s", tc.config, got, tc.want)
		}
	}
}
