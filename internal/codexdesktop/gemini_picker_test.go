package codexdesktop

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestGeminiThreadPickerUsesNativeCatalogue(t *testing.T) {
	for _, tc := range []struct {
		name         string
		disconnected bool
		want         []string
	}{
		{"connected", false, []string{"gpt-6.3-astra", "cq-agy-gemini-4-neon", "cq-agy-gemini-4-carbon", "glm-5.4"}},
		{"disconnected", true, []string{"gpt-6.3-astra", "glm-5.4"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := testGemini(t)
			if tc.disconnected {
				g.binary = ""
			}
			if err := os.WriteFile(filepath.Join(g.config, "models.json"), []byte(`{"version":1,"models":[{"provider":"zai","id":"glm-5.4"}]}`), 0600); err != nil {
				t.Fatal(err)
			}
			var output bytes.Buffer
			b := &cloudBridge{ctx: t.Context(), output: &output}
			t.Cleanup(b.workers.Wait)
			forward, _, err := geminiPrepare(t, g, b, `{"id":1,"method":"model/list","params":{"modelProvider":"cq-antigravity"}}`)
			if err != nil || cloudHarnessString(cloudHarnessObject(cloudHarnessObject(forward)["params"]), "modelProvider") != "openai" {
				t.Fatalf("wrong catalogue request: %s %v", forward, err)
			}
			if g.observe([]byte(`{"id":1,"result":{"data":[{"model":"gpt-6.3-astra"},{"model":"glm-5.4"}],"nextCursor":"next"}}`)) != nil {
				t.Fatal("duplicate first page")
			}
			b.workers.Wait()
			var reply struct {
				Result struct {
					Data       []struct{ Model string }
					NextCursor string
				}
			}
			if err := json.Unmarshal(output.Bytes(), &reply); err != nil {
				t.Fatal(err)
			}
			var models []string
			for _, row := range reply.Result.Data {
				models = append(models, row.Model)
			}
			if !slices.Equal(models, tc.want) || reply.Result.NextCursor != "next" {
				t.Fatalf("unexpected first page: %v", reply.Result)
			}
		})
	}
}

func TestGeminiThreadPickerContinuation(t *testing.T) {
	g := testGemini(t)
	b := &cloudBridge{ctx: t.Context(), output: &bytes.Buffer{}}
	t.Cleanup(b.workers.Wait)
	forward, _, err := geminiPrepare(t, g, b, `{"id":2,"method":"model/list","params":{"modelProvider":"cq-antigravity","cursor":"next","limit":2,"includeHidden":true}}`)
	params := cloudHarnessObject(cloudHarnessObject(forward)["params"])
	if err != nil || cloudHarnessString(params, "modelProvider") != "openai" || cloudHarnessString(params, "cursor") != "next" ||
		string(params["limit"]) != "2" || !cloudHarnessBool(params, "includeHidden", false) {
		t.Fatalf("wrong continuation request: %s %v", forward, err)
	}
	page := []byte(`{"id":2,"result":{"data":[{"model":"other"}],"nextCursor":null}}`)
	if !bytes.Equal(g.observe(page), page) {
		t.Fatal("appended Gemini twice across pages")
	}
}
