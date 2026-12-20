package dots

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/antigravity"
)

func TestGeminiNativeToolContinuation(t *testing.T) {
	d := testGeminiDisplay(t)
	const thread = "native"
	ticket, err := d.register(thread, func(ctx context.Context, emit func(string) error, native geminiNative) error {
		tools := native.tools
		if len(tools) != 2 || tools[0].Name != "exec_command" || tools[1].Name != "apply_patch" {
			return fmt.Errorf("unexpected tools")
		}
		for i, tool := range tools {
			args := []string{`{"cmd":"echo hi"}`, `{"patch":"*** Begin Patch\\n*** End Patch"}`}
			result, err := tool.Call(ctx, json.RawMessage(args[i]))
			if err != nil || result != fmt.Sprint("public", i) {
				return fmt.Errorf("wrong native tool result")
			}
		}
		return emit("done")
	})
	if err != nil {
		t.Fatal(err)
	}
	post := func(input string, status int) string {
		req := geminiDisplayRequest(t, d.baseURL(), thread, ticket)
		req.Body = io.NopCloser(strings.NewReader(input))
		req.ContentLength = int64(len(input))
		return geminiDisplayResponse(t, req, status)
	}
	s := post(`{"tools":[{"type":"function","name":"exec_command","parameters":{"type":"object","properties":{"cmd":{"type":"string"}}}},{"type":"custom","name":"apply_patch"},{"type":"function","name":"unrelated","parameters":{"type":"object"}}],"input":[{"type":"message","content":"private"}]}`, 200)
	for i, kind := range []string{"function_call", "custom_tool_call"} {
		var call string
		for line := range strings.SplitSeq(s, "\n") {
			var response struct {
				Type string
				Item struct {
					Type string
					Call string `json:"call_id"`
				}
			}
			if strings.HasPrefix(line, "data: ") && json.Unmarshal([]byte(line[6:]), &response) == nil && response.Type == "response.output_item.done" && response.Item.Type == kind {
				call = response.Item.Call
			}
		}
		if call == "" || strings.Contains(s, "private") {
			t.Fatalf("bad tool response %s", s)
		}
		body := fmt.Sprintf(`{"input":[{"type":"message","content":"private"},{"type":"%s_output","call_id":"%s","output":"public%d"}]}`, kind, call, i)
		post(strings.Replace(body, call, "wrong", 1), 404)
		s = post(body, 200)
		post(body, 404)
	}
	if !strings.Contains(s, "done") || !strings.Contains(s, "response.completed") {
		t.Fatal(s)
	}
}

func TestGeminiNativeToolCancellation(t *testing.T) {
	d := testGeminiDisplay(t)
	stopped := make(chan struct{})
	ticket, err := d.register("cancel", func(ctx context.Context, _ func(string) error, native geminiNative) error {
		tools := native.tools
		defer close(stopped)
		_, err := tools[0].Call(ctx, json.RawMessage(`{"cmd":"echo hi"}`))
		if err == nil {
			t.Error("lost cancellation")
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	req := geminiDisplayRequest(t, d.baseURL(), "cancel", ticket)
	body := `{"tools":[{"type":"function","name":"exec_command","parameters":{"type":"object"}}]}`
	req.Body = io.NopCloser(strings.NewReader(body))
	req.ContentLength = int64(len(body))
	s := geminiDisplayResponse(t, req, http.StatusOK)
	if !strings.Contains(s, "function_call") {
		t.Fatal(s)
	}
	d.mu.Lock()
	call := d.tasks[ticket].waiting.id
	d.mu.Unlock()
	g := &geminiDesktop{display: d, threads: map[string]geminiThread{"cancel": {turn: "turn", ticket: ticket}}}
	g.observe([]byte(`{"method":"turn/completed","params":{"threadId":"cancel","turn":{"id":"turn","status":"interrupted"}}}`))
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("turn still running")
	}
	// A result in flight when Stop was pressed cannot reopen the task.
	req = geminiDisplayRequest(t, d.baseURL(), "cancel", ticket)
	body = `{"input":[{"type":"function_call_output","call_id":"` + call + `","output":"late"}]}`
	req.Body, req.ContentLength = io.NopCloser(strings.NewReader(body)), int64(len(body))
	geminiDisplayResponse(t, req, http.StatusNotFound)
}

func TestGeminiNativeDelegationFollowsCatalogue(t *testing.T) {
	for _, tc := range []struct {
		tools string
		want  bool
	}{
		{`[]`, false},
		{`[{"type":"namespace","name":"other","tools":[{"type":"function","name":"spawn_agent","parameters":{"type":"object"}}]}]`, false},
		{`[{"type":"namespace","name":"multi_agent_v1","tools":[{"type":"function","name":"send_input"}]}]`, false},
		{`[{"type":"namespace","name":"multi_agent_v1","tools":[{"type":"function","name":"spawn_agent","parameters":{"type":"object"}}]}]`, true},
	} {
		native, err := new(geminiDisplayTask).nativeTools(strings.NewReader(`{"tools":` + tc.tools + `}`))
		if err != nil || slices.ContainsFunc(native.tools, func(t antigravity.Tool) bool { return t.Name == "spawn_agent" }) != tc.want {
			t.Errorf("wrong capabilities for %s: %+v %v", tc.tools, native, err)
		}
	}
}

func TestGeminiNativeDirectToolDuplicates(t *testing.T) {
	const spawn = `{"type":"function","name":"spawn_agent","parameters":{"type":"object","required":["message"]}}`
	const group = `{"type":"namespace","name":"collaboration","tools":[` + spawn + `]}`
	for _, tc := range []struct{ name, extra, deferred string }{
		{"initial", "," + group, group},
		{"deferred", "", group},
		{"conflict", "", strings.NewReplacer("collaboration", "multi_agent_v1", "message", "task").Replace(group)},
		{"unqualified", "," + spawn, spawn},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n, err := new(geminiDisplayTask).nativeTools(strings.NewReader(`{"tools":[` + group + tc.extra + `]}`))
			if err != nil {
				t.Fatal(err)
			}
			offer := geminiFixtureOffer(t, tc.deferred)
			n.search = func(context.Context, string) ([]geminiOffer, error) {
				return []geminiOffer{offer}, nil
			}
			host, err := n.hostTools(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			closeTools, err := geminiTools(t.Context(), &antigravity.Request{}, append(host, n.tools...))
			if err != nil {
				t.Fatal(err)
			}
			defer closeTools()
			if len(n.tools) != 1 || n.tools[0].Name != "spawn_agent" || string(cloudHarnessRaw(n.tools[0].InputSchema["required"])) != `["message"]` {
				t.Fatal("expected one original spawn_agent schema")
			}
			if got, err := host[0].Call(t.Context(), json.RawMessage(`{"query":"spawn_agent"}`)); err != nil || got != "[]" {
				t.Fatalf("duplicate exposed by generic discovery: %q %v", got, err)
			}
		})
	}
}

func TestGeminiNativeDirectMailboxRepeatedBySearch(t *testing.T) {
	const initial = `{"type":"namespace","name":"codex_app","tools":[{"type":"function","name":"send_message_to_thread","parameters":{"type":"object","required":["threadId"]}}]}`
	n, err := new(geminiDisplayTask).nativeTools(strings.NewReader(`{"tools":[` + initial + `]}`))
	if err != nil {
		t.Fatal(err)
	}
	group := geminiFixtureOffer(t, initial)
	group.Tools = append(group.Tools, geminiFixtureOffer(t, `{"type":"function","name":"read_thread","parameters":{"type":"object"}}`))
	n.search = func(context.Context, string) ([]geminiOffer, error) {
		return []geminiOffer{group}, nil
	}
	host, err := n.hostTools(t.Context(), nil)
	if err != nil || len(host) != 3 || host[0].Name != "send_message_to_thread" {
		t.Fatalf("lost direct mailbox after deferred lookup: %v", err)
	}
	if got, err := host[1].Call(t.Context(), json.RawMessage(`{"query":"read_thread"}`)); err != nil || !strings.Contains(got, "read_thread") || strings.Contains(got, "send_message_to_thread") {
		t.Fatalf("wrong search results: %q %v", got, err)
	}
}

func TestGeminiSettingsCannotBeWidenedByLateReply(t *testing.T) {
	g := testGemini(t)
	b := &cloudBridge{ctx: t.Context()}
	if _, _, err := geminiPrepare(t, g, b, `{"id":1,"method":"thread/start","params":{"model":"cq-agy-gemini-4-neon"}}`); err != nil {
		t.Fatal(err)
	}
	g.observe([]byte(`{"id":1,"result":{"thread":{"id":"T"},"modelProvider":"cq-antigravity","cwd":"/project","sandbox":{"type":"dangerFullAccess"},"approvalPolicy":"never","approvalsReviewer":"user"}}`))
	if _, _, err := geminiPrepare(t, g, b, `{"id":2,"method":"turn/start","params":{"threadId":"T","input":[{"type":"text","text":"probe"}],"permissions":":danger-full-access"}}`); err != nil {
		t.Fatal(err)
	}
	g.observe([]byte(`{"method":"thread/settings/updated","params":{"threadId":"T","threadSettings":{"sandboxPolicy":{"type":"readOnly","networkAccess":false},"activePermissionProfile":{"id":"restricted"},"approvalPolicy":"on-request"}}}`))
	g.observe([]byte(`{"id":2,"result":{"turn":{"id":"U"}}}`))
	s := g.threads["T"].scope
	if s.directReads() || s.profile != "restricted" || s.sandbox != "readOnly" || string(s.approvalPolicy) != `"on-request"` {
		t.Fatal("stale turn request overrode the effective policy")
	}
}

func TestGeminiNativeNamespaceAndResults(t *testing.T) {
	a := &geminiAction{id: "current", kind: "function_call", namespace: "codex_app", name: "send_message_to_thread"}
	if a.item()["namespace"] != "codex_app" {
		t.Fatal("lost tool namespace")
	}
	for _, tc := range []struct {
		parts, want string
		valid       bool
	}{
		{`[{"type":"input_text","text":"one"},{"type":"input_text","text":"two"}]`, "one\ntwo", true},
		{`[{"type":"input_image","image_url":"private"}]`, "[Image omitted from text tool output]", true},
		{`{}`, "", false},
		{`null`, "", false},
	} {
		got, ok := a.output(strings.NewReader(`{"input":[{"type":"function_call_output","call_id":"unrelated","output":"private"},{"type":"function_call_output","call_id":"current","output":` + tc.parts + `}]}`))
		if !ok || (got.failure == "") != tc.valid || got.text != tc.want {
			t.Errorf("output = %q, %t", got.text, ok)
		}
	}
}

func TestGeminiOnlyReturnsCurrentChildMessages(t *testing.T) {
	a := &geminiAction{id: "wait", kind: "function_call", namespace: "collaboration", name: "wait_agent", recipient: "/root/branch"}
	body := `{"input":[
		{"type":"agent_message","author":"/root/branch/leaf","recipient":"/root/branch","content":[{"type":"input_text","text":"previous result"}]},
		{"type":"function_call_output","call_id":"wait","output":"done"},
		{"type":"agent_message","author":"/root/other","recipient":"/root","content":[{"type":"input_text","text":"other branch"}]},
		{"type":"agent_message","author":"/root/branch/leaf/subtask","recipient":"/root/branch","content":[{"type":"input_text","text":"wrong depth"}]},
		{"type":"agent_message","author":"/root/branch/leaf","recipient":"/root/branch","content":[{"type":"encrypted_content","text":"private"},{"type":"input_text","text":"result"}]}
	]}`
	if got, ok := a.output(strings.NewReader(body)); !ok || got.text != "done\nresult" {
		t.Fatal("child reply lost or unrelated input included")
	}
}
