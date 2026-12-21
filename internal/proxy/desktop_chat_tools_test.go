package proxy

import (
	"bytes"
	"net/http"
	"testing"
)

func TestDesktopChatToolGuidance(t *testing.T) {
	const methods = `[{"type":"function","name":"read_thread","description":"native read","parameters":{"type":"object","properties":{"threadId":{"type":"string"}}}},{"type":"function","name":"send_message_to_thread","description":"native permission rule","strict":true}]`
	const other = `{"type":"namespace","name":"unrelated","tools":` + methods + `}`
	const direct = `{"type":"namespace","name":"codex_app","tools":` + methods + `}`
	const remote = `{"type":"namespace","name":"mcp__codex_app","tools":` + methods + `}`
	const quoted = `{"type":"message","role":"user","content":[{"type":"input_text","text":"codex_app.read_thread and send_message_to_thread"}]}`
	for _, model := range []string{"glm-5.4", "gpt-6.3-astra", "grok-4.7", "kimi-k3"} {
		t.Run(model, func(t *testing.T) {
			for _, frame := range []string{
				`"tools":[` + direct + `,` + other + `],"input":[` + quoted + `]`,
				`"input":[` + quoted + `],"tools":[` + remote + `,` + other + `]`,
				`"tools":[` + other + `],"input":[` + quoted + `,{"type":"tool_search_output","status":"completed","execution":"client","call_id":"discovery","tools":[` + remote + `]}]`,
			} {
				body := []byte(`{"model":"` + model + `", "previous_response_id":"prev",` + frame + `}`)
				got, changed, err := normaliseCQCompactionInput(http.Header{}, body, "")
				if err != nil || !changed || bytes.Count(got, []byte("codex://threads/")) != 1 || bytes.Count(got, []byte("already authorised")) != 1 {
					t.Fatalf("missing or duplicate Desktop guidance (changed=%t, err=%v)", changed, err)
				}
				for _, want := range []string{quoted, other, "native permission rule", "native read", `"strict":true`, `"previous_response_id":"prev"`, `"threadId":{"type":"string"}`} {
					if !bytes.Contains(got, []byte(want)) {
						t.Fatalf("lost %s", want)
					}
				}
				if again, changed, err := normaliseCQCompactionInput(nil, got, ""); err != nil || changed || !bytes.Equal(got, again) {
					t.Fatal("reapplying guidance changed the request")
				}
			}
		})
	}
	for _, frame := range []string{
		`{"tools":[` + other + `],"input":[` + quoted + `]}`,
		`{"input":[{"type":"function_call_output","tools":[` + direct + `]}]}`,
		`{"tools":[` + direct + `],"tools":[]}`,
		`{"tools":[{"type":"namespace","name":"codex_app","tools":` + methods + `,"tools":[]}]}`,
	} {
		got, changed, err := normaliseCQCompactionInput(nil, []byte(frame), "")
		if err != nil || changed || string(got) != frame {
			t.Fatal("rewrote unrelated or ambiguous request")
		}
	}
}
