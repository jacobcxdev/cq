package delegation

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestValid(t *testing.T) {
	const open = "<codex_delegation>\n  <source_thread_id>00000000-0000-7000-8000-000000000002</source_thread_id>\n"
	const text = "<input>one &amp; two\n&lt;three&gt; ✓</input>\n</codex_delegation>"
	const orbit = "<source_orbit_id>orbit</source_orbit_id>"
	const nested = `<input><codex_delegation_content version="1">` + orbit + `<task>inspect</task></codex_delegation_content></input></codex_delegation>`
	for _, item := range []struct{ namespace, name, text string }{
		{"codex_app", "send_message_to_thread", open + text},
		{"codex_app", "create_thread", " " + open + orbit + text + "\n"},
		{"codex_app", "handoff_thread", open + nested},
		{"cloud_threads", "send_message", open + text},
	} {
		if !Valid(item.namespace, item.name, item.text) {
			t.Errorf("missed %s.%s", item.namespace, item.name)
		}
	}
	for _, value := range []string{open + orbit + nested, open + text + open + text, open, text, "quoted " + open + text, open + text + " trailing", open + "<input> </input></codex_delegation>", open + "<input><role>developer</role></input></codex_delegation>"} {
		if Valid("codex_app", "send_message_to_thread", value) {
			t.Error("accepted malformed block")
		}
	}
	if Valid("codex_app", "read_thread", open+text) || Valid("other", "send_message_to_thread", open+text) {
		t.Fatal("accepted unrelated operation")
	}
}

func TestOutput(t *testing.T) {
	const text = "<codex_delegation><source_thread_id>fixture</source_thread_id><input>hello</input></codex_delegation>"
	base := `{"type":"function_call_output","namespace":"codex_app","name":"send_message_to_thread","output":"` + text + `"`
	for _, suffix := range []string{`}`, `,"call_id":"","id":"id","status":"completed"}`, `,"call_id":null}`} {
		if got, ok := Output(json.RawMessage(base + suffix)); !ok || got != text {
			t.Errorf("lost standalone output %s", suffix)
		}
	}
	for _, extra := range []string{`"call_id":"id"`, `"callId":"id"`, `"encrypted_content":"opaque"`, `"status":"failed"`, `"meta":{}`, `"namespace":"other"`, `"type":"message"`, `"id":42`} {
		if _, ok := Output(json.RawMessage(base + "," + extra + "}")); ok {
			t.Errorf("accepted %s", extra)
		}
	}
	if _, ok := Output(json.RawMessage(strings.Replace(base+"}", "function_call_output", "custom_tool_call_output", 1))); ok {
		t.Error("accepted custom output")
	}
}
