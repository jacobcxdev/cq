package proxy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gorilla/websocket"
)

const (
	legacyGeminiDiscoveryID = "call_ABCDEFGHIJKLMNOPQRSTUVWXYZ"
	geminiSwitchItem        = `{"type":"message","role":"developer","content":[{"type":"input_text","text":"<model_switch>\nThe user was previously using a different model. Please continue the conversation according to the following instructions:\n\nAntigravity owns this turn.\n</model_switch>"}]}`
	geminiInitialItem       = `{"type":"message","role":"developer","content":[{"type":"input_text","text":"Antigravity owns this turn."}]}`
	geminiSearchItem        = `{"type":"tool_search_call","execution":"client","status":"completed","call_id":"call_ABCDEFGHIJKLMNOPQRSTUVWXYZ","arguments":{"limit":20,"query":"spawn_agent send_input wait_agent resume_agent close_agent list_agents send_message followup_task interrupt_agent send_message_to_thread"}}`
	geminiSearchResult      = `{"type":"tool_search_output","execution":"client","status":"completed","call_id":"call_ABCDEFGHIJKLMNOPQRSTUVWXYZ","tools":[{"type":"function","name":"spawn_agent"}]}`
	geminiDiscoveryPair     = geminiSearchItem + "," + geminiSearchResult
	geminiNextItem          = `{"type":"message","role":"user","content":[{"type":"input_text","text":"continue"}]}`
)

func TestGeminiOutboundCleanup(t *testing.T) {
	const prefix = `{ "model": "gpt-test", "flag":9007199254740993, "input": [`
	const suffix = `], "metadata":{"retain":"Antigravity owns this turn."}}`
	fresh := strings.ReplaceAll(geminiDiscoveryPair, legacyGeminiDiscoveryID, "call_cq_discovery_ABCDEFGHIJKLMNOPQRSTUVWXYZ")
	for _, tc := range []struct{ name, remove string }{
		{"switch", geminiSwitchItem},
		{"historical", geminiInitialItem + "," + geminiDiscoveryPair},
		{"repeated", geminiSwitchItem + "," + fresh + "," + geminiSwitchItem + "," + geminiDiscoveryPair},
		{"dedicated", fresh},
		{"native_metadata", strings.ReplaceAll(fresh, `"execution"`, `"internal_chat_message_metadata_passthrough":null,"id":"fixture","execution"`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const retained = `{"type":"message","role":"assistant","content":"prior reply"},{"type":"message","role":"user","content":"Antigravity owns this turn."},`
			input := []byte(prefix + retained + tc.remove + "," + geminiNextItem + suffix)
			got, changed, err := normaliseCQCompactionInput(input, "")
			if err != nil || !changed || string(got) != prefix+retained+geminiNextItem+suffix {
				t.Fatal("lost history or left a CQ wrapper")
			}
			again, changed, err := normaliseCQCompactionInput(got, "")
			if err != nil || changed || !bytes.Equal(again, got) {
				t.Fatal("cleanup is not idempotent")
			}
		})
	}
}

func TestGeminiOutboundPreservesLookalikes(t *testing.T) {
	for name, item := range map[string]string{
		"user":                  strings.Replace(geminiSwitchItem, "developer", "user", 1),
		"quoted":                strings.Replace(geminiSwitchItem, "<model_switch>", "example: <model_switch>", 1),
		"developer":             geminiInitialItem,
		"multipart":             strings.Replace(geminiSwitchItem, `"content":[`, `"content":[{"type":"input_text","text":"rules"},`, 1),
		"duplicate":             strings.Replace(geminiSwitchItem, `"role"`, `"role":"user","role"`, 1),
		"unpaired":              geminiInitialItem + "," + geminiSearchItem,
		"legacy_without_marker": geminiDiscoveryPair,
		"mismatch":              geminiInitialItem + "," + geminiSearchItem + "," + strings.Replace(geminiSearchResult, legacyGeminiDiscoveryID, "other", 1),
		"failed":                geminiInitialItem + "," + strings.Replace(geminiDiscoveryPair, "completed", "failed", 1),
		"other_query":           geminiInitialItem + "," + strings.Replace(geminiDiscoveryPair, "spawn_agent", "my_custom_search", 1),
		"other_call":            geminiInitialItem + "," + strings.ReplaceAll(geminiDiscoveryPair, legacyGeminiDiscoveryID, "ordinary"),
		"nested":                `{"type":"function_call_output","call_id":"outer","output":[` + geminiSwitchItem + `]} `,
		"duplicate_input":       geminiSwitchItem + `], "input":[` + geminiSwitchItem,
		"duplicate_model":       geminiSwitchItem + `], "model":"gpt-test","other":[` + geminiSwitchItem,
		"mismatched_limit":      geminiInitialItem + "," + strings.Replace(geminiDiscoveryPair, "20", "30", 1),
	} {
		t.Run(name, func(t *testing.T) {
			body := []byte(`{ "model":"glm-5.3-flash","input":[` + item + ", " + geminiNextItem + "] }")
			got, changed, err := normaliseCQCompactionInput(body, "")
			if err != nil || changed || !bytes.Equal(got, body) {
				t.Fatal("altered input without verified CQ wrapper")
			}
		})
	}
}

func TestGeminiOutboundTransport(t *testing.T) {
	item := zaiCodecItem(t, "Retained checkpoint")
	for _, compact := range []bool{false, true} {
		t.Run(fmt.Sprintf("http_compact_%t", compact), func(t *testing.T) {
			capture := &cqCompactionCapturingHTTP{}
			s := &Server{Config: &Config{LocalToken: zaiCodecTestToken}, CodexNativeHTTP: capture}
			body := []byte(`{"model":"gpt-test","input":[` + string(item) + "," + geminiSwitchItem + "," + geminiDiscoveryPair + "," + geminiNextItem + "]}")
			path, serve := "/v1/responses", s.handleCodexResponsesRoute
			if compact {
				path += "/compact"
				serve = s.handleCodexCompactResponsesRoute
			}
			r := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(encodeCodexZstd(t, body)))
			r.Header.Set("Content-Encoding", "zstd")
			w := httptest.NewRecorder()
			serve(w, r)
			if w.Code != http.StatusNoContent || capture.encoding != "" || !strings.Contains(capture.body, "Retained checkpoint") || strings.Contains(capture.body, "Antigravity") || strings.Contains(capture.body, "tool_search") {
				t.Errorf("failed to restore clean input (%d)", w.Code)
			}
		})
	}
	t.Run("websocket", func(t *testing.T) {
		const prefix = `{"type":"response.create","model":"gpt-test","input":[`
		s := &Server{
			Config: &Config{}, Catalog: zaiTestCatalog(),
			CodexWebSocketBroker: &zaiCapturingCodexWebSocket{t: t, want: prefix + geminiNextItem + "]}"},
			CodexRouting:         &CodexRoutingRuntime{WebSocket: CodexModeStatus{Configured: CodexRoutingEnforce, Effective: CodexRoutingEnforce}},
		}
		c := openZAITestWebSocket(t, s, nil)
		if err := c.WriteMessage(websocket.TextMessage, []byte(prefix+geminiSwitchItem+","+geminiDiscoveryPair+","+geminiNextItem+"]}")); err != nil {
			t.Fatal(err)
		}
		readZAITestCompletion(t, c)
	})
	t.Run("zai_after_prewarm", func(t *testing.T) {
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var request struct{ Input []json.RawMessage }
			if json.NewDecoder(r.Body).Decode(&request) != nil || len(request.Input) != 2 || !bytes.Contains(request.Input[0], []byte("prior")) || !bytes.Contains(request.Input[1], []byte("continue")) {
				t.Error("lost prewarm or retained Gemini adapter history")
			}
			writeZAITestSSE(w, "reply", nil)
		}))
		defer upstream.Close()
		s := &Server{Config: &Config{}, Catalog: zaiTestCatalog(), ZAIUpstream: upstream.URL, ZAIAPIKey: func() (string, error) { return "fixture", nil }}
		c := openZAITestWebSocket(t, s, nil)
		const prefix = `{"type":"response.create","model":"glm-5.3-flash",`
		if err := c.WriteMessage(websocket.TextMessage, []byte(prefix+`"generate":false,"input":[{"role":"user","content":"prior"}]}`)); err != nil {
			t.Fatal(err)
		}
		id := readZAITestCompletion(t, c).Response.ID
		turn := fmt.Sprintf(prefix+`"previous_response_id":%q,"input":[%s,%s,%s]}`, id, geminiInitialItem, geminiDiscoveryPair, geminiNextItem)
		if err := c.WriteMessage(websocket.TextMessage, []byte(turn)); err != nil {
			t.Fatal(err)
		}
		if readZAITestCompletion(t, c).Response.ID != "reply" {
			t.Fatal("no Z.ai reply")
		}
	})
	t.Run("gemini", func(t *testing.T) {
		body := []byte(`{"model":"cq-agy-gemini-helium","input":[` + geminiSwitchItem + "," + geminiDiscoveryPair + "," + geminiNextItem + "]}")
		got, changed, err := normaliseCQCompactionInput(body, "")
		if !json.Valid(got) || changed || err != nil || !bytes.Equal(body, got) {
			t.Fatal("altered active Gemini context")
		}
	})
}
