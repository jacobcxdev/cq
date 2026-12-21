package codexdesktop

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func TestGeminiModelDefaults(t *testing.T) {
	const stock = "native default"
	const override = "custom assignment"
	const wrapper = "<model_switch>\nThe user was previously using a different model. Please continue the conversation according to the following instructions:\n\n"
	const old = wrapper + stock + "\n</model_switch>"
	const custom = wrapper + override + "\n</model_switch>"
	g := testGemini(t)
	g.bundledDefaults = func() codexDefaults {
		return codexModelDefaults([]json.RawMessage{json.RawMessage(`{"slug":"gpt-test","base_instructions":"native default"}`)})
	}
	g.cachedDefaults = codexModelDefaults([]json.RawMessage{
		json.RawMessage(`{"slug":"gpt-new","model_messages":{"instructions_template":"cache default"}}`),
		json.RawMessage(`{"slug":"third-party","base_instructions":"custom assignment"}`),
	})
	item := func(text, kind string) string {
		return string(cloudHarnessRaw(map[string]any{
			"type": "message", "role": "developer", "content": []map[string]string{{"type": "input_text", "text": text}},
			"internal_chat_message_metadata_passthrough": map[string]any{"content_item_kinds": []string{kind}},
		}))
	}
	items := []string{
		item(stock, "model.base_instructions"), item("cache default", "model.base_instructions"),
		item(override, "model.base_instructions"), item(old, "model_switch.instructions"),
		item(custom, "model_switch.instructions"), item(stock, "application"), item(old, ""),
		item("prefix "+old, "model_switch.instructions"), item(override, "model.base_instructions"),
		`{"type":"message","role":"developer","content":[{"type":"input_text","text":"native default"},{"type":"input_text","text":"other"}],"internal_chat_message_metadata_passthrough":{"content_item_kinds":["model.base_instructions"]}}`,
	}
	n, err := new(geminiDisplayTask).nativeTools(strings.NewReader(`{"input":[` + strings.Join(items, ",") + `]}`))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{override, custom, stock, old, "prefix " + old, override, stock, "other"}
	if got := g.instructionsFor("gemini-helium-low", n.rendered); !slices.Equal(got, want) {
		t.Fatalf("unexpected projection: %q", got)
	}
	if got := g.instructionsFor("claude-test", n.rendered); len(got) != len(items)+1 || got[0] != stock || got[3] != old {
		t.Fatal("changed another provider's instructions")
	}
}

// The Windows app server uses LF around a switch but can embed a CRLF
// template in its body. Match the default without rewriting the input.
func TestGeminiWindowsSwitchDefault(t *testing.T) {
	const header = "<model_switch>\nThe user was previously using a different model. Please continue the conversation according to the following instructions:\n\n"
	const end = "\n</model_switch>"
	const stock = "first\r\nsecond\r\n"
	const custom = header + stock + "override\r\n" + end
	g := testGemini(t)
	g.cachedDefaults = codexModelDefaults([]json.RawMessage{json.RawMessage(`{"slug":"gpt-1","base_instructions":"first\nsecond\n"}`), json.RawMessage(`{"slug":"gpt-2","base_instructions":"third\r\nfourth"}`)})
	parts := []geminiInstruction{
		{text: header + stock + end, kind: "model_switch.instructions"},
		{text: "third\nfourth", kind: "model.base_instructions"},
		{text: custom, kind: "model_switch.instructions"},
		{text: stock, kind: "application"},
		{text: "first\rsecond\r", kind: "model.base_instructions"},
	}
	if got := g.instructionsFor("gemini-helium-low", parts); !slices.Equal(got, []string{custom, stock, "first\rsecond\r"}) {
		t.Fatalf("unexpected Windows projection: %q", got)
	}
}
