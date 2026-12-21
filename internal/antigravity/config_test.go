package antigravity

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

type configWriter struct{ bytes.Buffer }

func (*configWriter) Close() error { return nil }

// Feed the real RPC loop a new or loaded session without starting agy.
func configClient(t *testing.T, session string, results ...string) (*client, *configWriter, error) {
	t.Helper()
	in := make(chan message, len(results)+1)
	for i, result := range append([]string{`{"protocolVersion":1,"agentCapabilities":{"loadSession":true}}`}, results...) {
		in <- message{ID: json.RawMessage(fmt.Sprint(i + 1)), Result: json.RawMessage(result)}
	}
	close(in)
	wire := &configWriter{}
	c := &client{ctx: t.Context(), in: wire, incoming: in}
	return c, wire, c.initialise(Request{Dir: t.TempDir(), SessionID: session})
}

func configSession(model, mode, level string) string {
	return fmt.Sprintf(`{"sessionId":"active","configOptions":[
		{"id":"unrelated","type":"boolean","currentValue":true},
		{"id":"permissions","type":"select","category":"mode","currentValue":%q,"options":[{"value":"auto","name":"Auto"},{"value":"default","name":"Default"}]},
		{"id":"family","category":"model","type":"select","currentValue":%q,"options":[
			{"group":"first","name":"First","options":[{"value":"claude","name":"Claude"},{"value":"gemini-neon","name":"Gemini Neon"}]},
			{"group":"second","name":"Second","options":[{"value":"gemini-carbon","name":"Gemini Carbon"},{"value":"gemini-bad","name":"Other"}]}]},
		{"id":"reason","category":"thought_level","type":"select","currentValue":%q,"options":[
			{"value":"low","name":"Low"},{"value":"high","name":"High"},{"value":"max","name":"Maximum"}]}
	]}`, mode, model, level)
}

func TestConfigOnlySession(t *testing.T) {
	c, _, err := configClient(t, "", configSession("gemini-neon", "default", "high"))
	if err != nil {
		t.Fatal(err)
	}
	if want := []Model{{ID: "claude", Name: "Claude"}, {ID: "gemini-neon", Name: "Gemini Neon"}, {ID: "gemini-carbon", Name: "Gemini Carbon"}, {ID: "gemini-bad", Name: "Other"}}; !reflect.DeepEqual(c.models, want) {
		t.Fatalf("models = %+v, want %+v", c.models, want)
	}
}

func TestConfigOnlyDiscoveryUsesSelectedModelLevels(t *testing.T) {
	c, _, err := configClient(t, "", configSession("gemini-neon", "default", "high"))
	if err != nil {
		t.Fatal(err)
	}
	want := []Model{{ID: "claude", Name: "Claude"}, {ID: "gemini-neon-high", Name: "Gemini Neon", Effort: "high"}, {ID: "gemini-neon-low", Name: "Gemini Neon", Effort: "low"}, {ID: "gemini-neon-max", Name: "Gemini Neon", Effort: "max"}, {ID: "gemini-carbon", Name: "Gemini Carbon"}, {ID: "gemini-bad", Name: "Other"}}
	if got := c.pickerModels(); !reflect.DeepEqual(got, want) {
		t.Fatalf("picker = %+v, want %+v", got, want)
	}
}

func TestConfigOnlyResumeRefreshesDependentOptions(t *testing.T) {
	carbon := func(level string) string {
		return strings.Replace(configSession("gemini-carbon", "default", level), "\"reason\"", "\"depth\"", 1)
	}
	c, wire, err := configClient(t, "active", configSession("gemini-neon", "auto", "high"), configSession("gemini-neon", "default", "high"), carbon("low"), carbon("high"))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.selectModel("gemini-carbon-high"); err != nil {
		t.Fatal(err)
	}
	decoder := json.NewDecoder(wire)
	for _, step := range []struct{ method, key, value string }{
		{"initialize", "", ""},
		{"session/load", "", ""},
		{"session/set_config_option", "permissions", "default"},
		{"session/set_config_option", "family", "gemini-carbon"},
		{"session/set_config_option", "depth", "high"},
	} {
		var msg struct {
			Method string
			Params struct{ SessionID, ConfigID, Value string }
		}
		if err := decoder.Decode(&msg); err != nil {
			t.Fatal(err)
		}
		if msg.Method != step.method || msg.Params.ConfigID != step.key || msg.Params.Value != step.value || msg.Method != "initialize" && msg.Params.SessionID != "active" {
			t.Fatalf("request %+v, want %+v", msg, step)
		}
	}
	if decoder.More() {
		t.Fatal("unexpected write")
	}
}

func TestConfigOnlyRejectsUnsupportedOrUnsafeSelections(t *testing.T) {
	base := configSession("gemini-neon", "default", "low")
	for _, tc := range []struct {
		name, start, model string
		replies            []string
		want               error
	}{
		{"unsupported level", base, "gemini-neon-xhigh", nil, ErrModelUnavailable},
		{"unknown spelling", base, "gemini-neon-unknown", nil, ErrModelUnavailable},
		{"unavailable model", base, "gemini-missing", nil, ErrModelUnavailable},
		{"missing response state", base, "gemini-carbon", []string{"{}"}, errProtocol},
		{"ignored switch", base, "gemini-carbon", []string{base}, errProtocol},
		{"changed mode", base, "gemini-carbon", []string{configSession("gemini-carbon", "auto", "low")}, ErrPermissionDenied},
		{"no default mode", strings.ReplaceAll(base, "default", "auto"), "gemini-neon", nil, ErrPermissionDenied},
		{"model changed during effort", base, "gemini-neon-high", []string{configSession("gemini-carbon", "default", "high")}, ErrModelUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _, err := configClient(t, "", append([]string{tc.start}, tc.replies...)...)
			if err != nil {
				t.Fatal(err)
			}
			if err := c.selectModel(tc.model); !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
		})
	}
}

func TestConfigExactVariantAndLegacyPrecedence(t *testing.T) {
	plain := `{"sessionId":"active","configOptions":[{"id":"model","type":"select","currentValue":"gemini-neon-low","options":[{"value":"gemini-neon-low","name":"Gemini Neon (Low)"}]}]}`
	c, _, err := configClient(t, "", plain)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.selectModel("gemini-neon-low"); err != nil {
		t.Fatal(err)
	}
	mixed := `{"sessionId":"active","models":{"availableModels":[{"modelId":"gemini-neon-low","name":"Gemini Neon (Low)"}]},"configOptions":[{"id":"model","type":"unsupported"}]}`
	c, wire, err := configClient(t, "", mixed, "{}", "{}")
	if err != nil {
		t.Fatal(err)
	}
	if err := c.selectModel("gemini-neon-low"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(wire.String(), "session/set_mode") || !strings.Contains(wire.String(), "session/set_model") || strings.Contains(wire.String(), "set_config_option") {
		t.Fatalf("legacy request sequence = %s", wire.String())
	}
}

func TestConfigProviderDefinedEffort(t *testing.T) {
	const id = "gemini-neon-very-high"
	session := func(current string) string {
		return strings.ReplaceAll(configSession("gemini-neon", "default", current), `"max"`, `"very-high"`)
	}
	c, wire, err := configClient(t, "", session("low"), session("very-high"))
	if err != nil {
		t.Fatal(err)
	}
	if !hasModel(c.pickerModels(), id) {
		t.Fatal("missing advertised effort")
	}
	if err := c.selectModel(id); err != nil || !strings.Contains(wire.String(), `"value":"very-high"`) {
		t.Fatalf("provider effort not selected: %v", err)
	}
}
