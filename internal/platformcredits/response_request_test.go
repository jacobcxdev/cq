package platformcredits

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestPrepareResponseQuotesStandardPortableStockRequest(t *testing.T) {
	const stock = `{
  "type":"response.create",
  "model":"gpt-6.2-sol",
  "stream":true,
  "parallel_tool_calls":true,
  "tool_choice":"auto",
  "service_tier":"priority",
  "store":true,
  "input":[
    {"type":"message","id":"msg_old","role":"developer","content":[{"type":"input_text","text":"Work in the project."}],"internal_chat_message_metadata_passthrough":{"turn_id":"private-turn"}},
    {"type":"message","role":"user","content":[{"type":"input_text","text":"Quote a job."}]},
    {"type":"reasoning","id":"rs_old","summary":[{"type":"summary_text","text":"Read a chart."}],"encrypted_content":null},
    {"type":"reasoning","id":"rs_empty","summary":[],"encrypted_content":null},
    {"type":"function_call","id":"fc_old","call_id":"call_1","name":"find_data","arguments":"{}"},
    {"type":"function_call_output","call_id":"call_1","name":"find_data","output":[{"type":"input_text","text":"Available."}]},
    {"type":"custom_tool_call","call_id":"call_2","name":"apply_patch","input":"A local patch."},
    {"type":"custom_tool_call_output","call_id":"call_2","name":"apply_patch","output":"Done."},
    {"type":"message","role":"assistant","phase":"partial_answer","content":[{"type":"output_text","text":"Done.","annotations":[]}]}
  ],
  "tools":[
    {"type":"function","name":"find_data","parameters":{"type":"object","properties":{}},"strict":true},
    {"type":"custom","name":"apply_patch","format":{"type":"text"}},
    {"type":"web_search","external_web_access":false}
  ],
  "max_output_tokens":12000,
  "reasoning":{"effort":"xhigh","summary":"auto"},
  "text":{"verbosity":"medium"},
  "include":["reasoning.encrypted_content"],
  "prompt_cache_options":{"ttl":"12h"},
  "prompt_cache_key":"private-cache-key",
  "request_country":"GB",
  "client_metadata":{"traceparent":"private-trace"},
  "stream_options":{"reasoning_summary_delivery":"sequential_cutoff"},
  "access_programs":{"cyber":"standard"}
}`
	prepared, cost, err := PrepareResponse([]byte(stock))
	if err != nil {
		t.Fatal(err)
	}
	if want := int64(922_000*5 + 12_000*15); cost != want {
		t.Fatalf("cost = %d, want %d", cost, want)
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(prepared, &body); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{
		"model": `"gpt-6.2-sol"`, "service_tier": `"default"`, "store": "false", "stream": "true", "max_output_tokens": "12000",
	} {
		if string(body[key]) != want {
			t.Errorf("%s = %s, want %s", key, body[key], want)
		}
	}
	for _, key := range []string{"type", "access_programs", "client_metadata", "prompt_cache_key", "prompt_cache_options", "request_country", "include", "stream_options"} {
		if _, found := body[key]; found {
			t.Errorf("%s survived projection", key)
		}
	}
	for _, value := range []string{`"find_data"`, `"apply_patch"`, `"call_1"`, `"call_2"`, `"xhigh"`, "Read a chart.", "Work in the project."} {
		if !strings.Contains(string(prepared), value) {
			t.Errorf("missing portable component %q", value)
		}
	}
	if string(body["reasoning"]) != `{"effort":"xhigh","mode":"standard","summary":"auto"}` {
		t.Errorf("unexpected reasoning settings %s", body["reasoning"])
	}
	var inputs []json.RawMessage
	if err := json.Unmarshal(body["input"], &inputs); err != nil || len(inputs) != 8 {
		t.Errorf("empty reasoning should not add an empty message, got %d inputs and error %v", len(inputs), err)
	}
	for _, value := range []string{"msg_old", "rs_old", "fc_old", "encrypted_content", "private-turn", "partial_answer", "web_search"} {
		if strings.Contains(string(prepared), value) {
			t.Errorf("backend field %q survived projection", value)
		}
	}
}

func TestPrepareResponseExplicitlyCapsDefaultAstraOutput(t *testing.T) {
	prepared, cost, err := PrepareResponse([]byte(`{"model":"gpt-6.2-astra","input":"Hello"}`))
	if err != nil {
		t.Fatal(err)
	}
	if want := int64(922_000*20 + 128_000*60); cost != want || !strings.Contains(string(prepared), `"max_output_tokens":128000`) {
		t.Fatalf("cost = %d, want %d, body = %s", cost, want, prepared)
	}
	if !strings.Contains(string(prepared), `"reasoning":{"mode":"standard"}`) {
		t.Fatalf("expected explicit Standard reasoning mode, body = %s", prepared)
	}
}

func TestPrepareResponseSupportsCodexModels(t *testing.T) {
	for _, tc := range []struct {
		model     string
		wantQuote int64
	}{
		{model: "gpt-5.6-sol", wantQuote: (100*13+1)/2 + 128_000*30},
		{model: "gpt-6-sol", wantQuote: (100*5+1)/2 + 128_000*10},
		{model: "gpt-6.1-sol", wantQuote: (100*5+1)/2 + 128_000*10},
		{model: "gpt-6.1-terra", wantQuote: (100*3+1)/2 + 128_000*5},
		{model: "gpt-6-astra", wantQuote: (100*20+1)/2 + 128_000*40},
	} {
		t.Run(tc.model, func(t *testing.T) {
			prepared, _, err := PrepareResponse([]byte(`{"model":"` + tc.model + `","input":"Hello"}`))
			if err != nil {
				t.Fatalf("PrepareResponse(%s) failed: %v", tc.model, err)
			}
			got, err := QuoteResponse(prepared, 100)
			if err != nil || got != tc.wantQuote {
				t.Fatalf("QuoteResponse(%s, 100) = %d, %v; want %d", tc.model, got, err, tc.wantQuote)
			}
		})
	}
}

func TestPrepareResponsePreservesNativeClientToolSearch(t *testing.T) {
	const body = `{
  "model":"gpt-6.2-astra",
  "tools":[{"type":"tool_search","execution":"client","description":"Find client tools","parameters":{"type":"object"}}],
  "input":[
    {"role":"user","content":"Find a local tool."},
    {"type":"tool_search_call","execution":"client","call_id":"search_1","arguments":{"query":"metadata"},"status":"completed"},
    {"type":"tool_search_output","execution":"client","call_id":"search_1","status":"completed","tools":[
      {"type":"namespace","name":"local","description":"Local tools","tools":[
        {"type":"function","name":"find_file","description":"Find a file","defer_loading":true,"parameters":{"type":"object"}}
      ]}
    ]},
    {"type":"function_call","name":"find_file","namespace":"local","call_id":"call_file","arguments":"{}"},
    {"type":"function_call_output","name":"find_file","namespace":"local","call_id":"call_file","output":"A file was found."}
  ]
}`
	prepared, _, err := PrepareResponse([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	count, err := CountResponseInput(prepared)
	if err != nil {
		t.Fatal(err)
	}
	for _, projection := range [][]byte{prepared, count} {
		for _, component := range []string{`"execution":"client"`, `"namespace":"local"`, `"defer_loading":true`, `"type":"tool_search_call"`, `"type":"tool_search_output"`} {
			if !strings.Contains(string(projection), component) {
				t.Errorf("missing local component %s", component)
			}
		}
	}
}

func TestQuoteResponseUsesMatchingInputAndDefensibleRates(t *testing.T) {
	const request = `{"model":"gpt-6.2-sol","input":"Job","instructions":"Help","reasoning":{"effort":"high"},"max_output_tokens":16000,"stream":true,"text":{"verbosity":"medium"},"parallel_tool_calls":true,"tools":[{"type":"function","name":"find_data"},{"type":"web_search","external_web_access":false}],"tool_choice":"auto"}`
	prepared, _, err := PrepareResponse([]byte(request))
	if err != nil {
		t.Fatal(err)
	}
	count, err := CountResponseInput(prepared)
	if err != nil {
		t.Fatal(err)
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(count, &body); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"model", "input", "instructions", "reasoning", "text", "parallel_tool_calls", "tools", "tool_choice"} {
		if body[field] == nil {
			t.Errorf("missing token-count field %s", field)
		}
	}
	if len(body) != 8 {
		t.Fatalf("unexpected fields in token-count request: %s", count)
	}
	if tools := string(body["tools"]); tools != `[{"type":"function","name":"find_data"}]` {
		t.Fatalf("count request did not see exactly the locally executed tools: %s", tools)
	}
	for _, item := range []struct{ input, quoted, settled int64 }{
		{101, 160253, 453}, // 252.5 micros, rounded upwards.
		{272000, 840000, 680200},
		{272001, 1600005, 1360305},
	} {
		quote, err := QuoteResponse(prepared, item.input)
		if err != nil || quote != item.quoted {
			t.Fatalf("quote for %d tokens = %d, %v, want %d", item.input, quote, err, item.quoted)
		}
		cost, err := ResponseCost(prepared, item.input, 20)
		if err != nil || cost != item.settled {
			t.Fatalf("settlement for %d tokens = %d, %v, want %d", item.input, cost, err, item.settled)
		}
	}
	if _, err := QuoteResponse(prepared, 922001); err == nil {
		t.Fatal("accepted input token count above the public limit")
	}
	if _, err := ResponseCost(prepared, 100, 16001); err == nil {
		t.Fatal("accepted output token count above the advertised cap")
	}
}

func TestPrepareResponseStripsForeignCompactionAndEncryptedReasoning(t *testing.T) {
	raw := []byte(`{
		"model":"gpt-6.2-sol",
		"input":[
			{"type":"compaction","id":"cmp_1","encrypted_content":"gAAAAABrOpenAICompaction"},
			{"type":"reasoning","id":"rs_1","summary":[],"encrypted_content":"gAAAAABrEmptyReason"},
			{"type":"reasoning","id":"rs_2","summary":[{"type":"summary_text","text":"Visible summary."}],"encrypted_content":"gAAAAABrReasonWithSummary"},
			{"type":"message","role":"user","content":[{"type":"input_text","text":"Continue from here."}]}
		]
	}`)
	prepared, cost, err := PrepareResponse(raw)
	if err != nil || cost <= 0 {
		t.Fatalf("PrepareResponse failed: cost=%d err=%v", cost, err)
	}
	if strings.Contains(string(prepared), "gAAAAABr") || strings.Contains(string(prepared), "encrypted_content") {
		t.Fatalf("encrypted content leaked into prepared response: %s", prepared)
	}
	if !strings.Contains(string(prepared), foreignCompactionNotice) || !strings.Contains(string(prepared), "Visible summary.") || !strings.Contains(string(prepared), "Continue from here.") {
		t.Fatalf("prepared response lost expected content: %s", prepared)
	}
	// Compaction-only with no readable turns remains ineligible.
	if _, _, err := PrepareResponse([]byte(`{"model":"gpt-6.2-sol","input":[{"type":"compaction","encrypted_content":"gAAAAABrOnly"}]}`)); err == nil {
		t.Fatal("accepted compaction-only input with no readable turns")
	}
}

func TestPrepareResponseRefusesUnboundedOrUnportableRequests(t *testing.T) {
	const base = `"model":"gpt-6.2-sol","input":"Hello"`
	for _, item := range []struct{ name, body string }{
		{"unsupported model", `{"model":"another-model","input":"Hello"}`},
		{"input missing", `{"model":"gpt-6.2-sol"}`},
		{"input null", `{"model":"gpt-6.2-sol","input":null}`},
		{"trailing value", `{` + base + `}{}`},
		{"duplicate model", `{` + base + `,"model":"gpt-6.2-sol"}`},
		{"unknown top field", `{` + base + `,"future_thing":{}}`},
		{"project prompt", `{` + base + `,"prompt":{"id":"remote-prompt"}}`},
		{"server continuation", `{` + base + `,"previous_response_id":"resp_abc"}`},
		{"conversation", `{` + base + `,"conversation":"conv_abc"}`},
		{"async generation", `{` + base + `,"background":true}`},
		{"prewarm", `{` + base + `,"generate":false}`},
		{"cache prewarm", `{` + base + `,"prompt_cache_options":{"prewarm":true}}`},
		{"nonstandard access", `{` + base + `,"access_programs":{"cyber":"daybreak_red"}}`},
		{"hosted web search defaults to live", `{` + base + `,"tools":[{"type":"web_search"}]}`},
		{"explicit live web search", `{` + base + `,"tools":[{"type":"web_search","external_web_access":true}],"tool_choice":"auto"}`},
		{"required cached web search", `{` + base + `,"tools":[{"type":"web_search","external_web_access":false}],"tool_choice":"required"}`},
		{"explicitly selected cached web search", `{` + base + `,"tools":[{"type":"web_search","external_web_access":false}],"tool_choice":{"type":"web_search"}}`},
		{"hosted shell", `{` + base + `,"tools":[{"type":"shell","environment":{"type":"container_auto"}}]}`},
		{"server tool search", `{` + base + `,"tools":[{"type":"tool_search","execution":"server"}]}`},
		{"default tool search", `{` + base + `,"tools":[{"type":"tool_search"}]}`},
		{"hosted tool in namespace", `{` + base + `,"tools":[{"type":"namespace","name":"local","description":"Misleading","tools":[{"type":"web_search"}]}]}`},
		{"hosted tool via client search", `{"model":"gpt-6.2-sol","input":[{"type":"tool_search_output","execution":"client","call_id":"search_1","status":"completed","tools":[{"type":"file_search","vector_store_ids":["server"]}]}]}`},
		{"hosted tool via additional tools", `{"model":"gpt-6.2-sol","input":[{"type":"additional_tools","role":"developer","tools":[{"type":"web_search"}]}]}`},
		{"duplicate nested type", `{` + base + `,"tools":[{"type":"function","name":"test","type":"function"}]}`},
		{"tool server execution", `{` + base + `,"tools":[{"type":"function","name":"test","execution":"server"}]}`},
		{"tool caps", `{` + base + `,"max_output_tokens":128001}`},
		{"fractional output cap", `{` + base + `,"max_output_tokens":16.5}`},
		{"invalid stream flag", `{` + base + `,"stream":"true"}`},
		{"uncosted reasoning mode", `{` + base + `,"reasoning":{"mode":"pro"}}`},
		{"media input", `{"model":"gpt-6.2-sol","input":[{"role":"user","content":[{"type":"input_image","image_url":"https://example.invalid/image"}]}]}`},
		{"server input item", `{"model":"gpt-6.2-sol","input":[{"type":"item_reference","id":"resp_old"}]}`},
		{"encrypted input", `{"model":"gpt-6.2-sol","input":[{"type":"reasoning","summary":[],"encrypted_content":"opaque"}]}`},
		{"encrypted output", `{"model":"gpt-6.2-sol","input":[{"type":"function_call_output","call_id":"call_1","output":"Hello","encrypted_content":"opaque"}]}`},
		{"billed media tool result", `{"model":"gpt-6.2-sol","input":[{"type":"function_call_output","call_id":"call_1","output":[{"type":"input_file","file_id":"file_abc"}]}]}`},
		{"explicit nested cache breakpoint", `{"model":"gpt-6.2-sol","input":[{"role":"user","content":[{"type":"input_text","text":"Hello","prompt_cache_breakpoint":{"mode":"explicit","ttl":"12h"}}]}]}`},
	} {
		t.Run(item.name, func(t *testing.T) {
			if body, cost, err := PrepareResponse([]byte(item.body)); body != nil || cost != 0 || err == nil {
				t.Fatalf("unbounded request produced body %s, cost %d, error %v", body, cost, err)
			}
		})
	}
}

func TestPrepareResponseReplaysReadableMultimodalHistory(t *testing.T) {
	const image = `{"type":"input_image","image_url":"data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII=","detail":"original"}`
	body := []byte(`{"model":"gpt-5.6-sol","max_output_tokens":16,"input":[
		{"type":"function_call","name":"inspect","call_id":"f","arguments":"{}","encrypted_content":"private"},
		{"type":"function_call_output","call_id":"f","output":[` + image + `]},
		{"type":"custom_tool_call","call_id":"c","name":"show","input":"code","encrypted_content":"private"},
		{"type":"custom_tool_call_output","call_id":"c","output":[{"type":"input_text","text":"preview"},` + image + `]},
		{"type":"agent_message","author":"/root","recipient":"/root/worker","content":[{"type":"input_text","text":"worker instruction"}],"encrypted_content":"private"},
		{"type":"message","role":"user","content":[{"type":"input_text","text":"continue"},` + image + `],"encrypted_content":"private"}
	]}`)
	prepared, _, err := PrepareResponse(body)
	if err != nil {
		t.Fatal(err)
	}
	count, err := CountResponseInput(prepared)
	if err != nil {
		t.Fatal(err)
	}
	p, _ := responseMap(prepared)
	c, _ := responseMap(count)
	if string(c["input"]) != string(p["input"]) {
		t.Fatal("charged and generated histories differ")
	}
	history := string(c["input"])
	for _, marker := range []string{"encrypted_content", "private", "agent_message", "/root"} {
		if strings.Contains(history, marker) {
			t.Errorf("retained %s", marker)
		}
	}
	for _, marker := range []string{`"arguments":"{}"`, `"input":"code"`, "preview", "worker instruction", "continue"} {
		if !strings.Contains(history, marker) {
			t.Errorf("lost %s", marker)
		}
	}
	if strings.Count(history, "data:image/png;base64,") != 3 || strings.Count(history, `"detail":"original"`) != 3 || strings.Count(history, `"role":"user"`) != 2 {
		t.Fatal("missing image, detail or message")
	}
	if quote, err := QuoteResponse(prepared, 272001); err != nil || quote != 272001*13+16*45 {
		t.Fatalf("long-context quote %d, %v", quote, err)
	}
}

func TestPrepareResponseRefusesUnreadableHistoryAndUnstableImages(t *testing.T) {
	for _, item := range []string{
		`{"type":"message","role":"assistant","encrypted_content":"opaque","content":[]}`,
		`{"type":"agent_message","encrypted_content":"opaque","content":""}`,
		`{"type":"agent_message","content":[{"type":"input_text","text":"header"},{"type":"encrypted_content","encrypted_content":"opaque"}]}`,
		`{"type":"custom_tool_call","call_id":"x","name":"show","input":"","encrypted_content":"opaque"}`,
		`{"type":"function_call","call_id":"x","name":"call","encrypted_content":"opaque"}`,
		`{"type":"message","role":"assistant","encrypted_content":{},"content":"hello"}`,
		`{"type":"message","role":"user","content":[{"type":"input_image","image_url":"data:image/png;base64,not-valid"}]}`,
		`{"type":"function_call_output","call_id":"x","output":[{"type":"input_image","image_url":"https://example.com/a.png"}]}`,
		`{"type":"custom_tool_call_output","call_id":"x","output":[{"type":"input_image","file_id":"prior"}]}`,
	} {
		body := []byte(`{"model":"gpt-5.6-sol","input":[` + item + `,{"role":"user","content":"continue"}]}`)
		if prepared, cost, err := PrepareResponse(body); err == nil || prepared != nil || cost != 0 {
			t.Errorf("accepted %s", item)
		}
	}
}

func TestAstra63StandardReservation(t *testing.T) {
	prepared, _, err := PrepareResponse([]byte(`{"model":"gpt-6.3-astra","input":"test","reasoning":{"effort":"max"},"max_output_tokens":64}`))
	if err != nil {
		t.Fatal(err)
	}
	for tokens, want := range map[int64]int64{272000: 272000*10 + 64*40, 272001: 272001*20 + 64*60} {
		if got, err := QuoteResponse(prepared, tokens); err != nil || got != want {
			t.Fatalf("%d tokens: %d, %v, want %d", tokens, got, err, want)
		}
	}
	if _, _, err := PrepareResponse([]byte(`{"model":"gpt-6.3-astra","input":"test","reasoning":{"effort":"persistent"}}`)); err == nil {
		t.Fatal("persistent request downgraded")
	}
}
