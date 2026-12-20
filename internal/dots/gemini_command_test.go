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
	d.discard(ticket)
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("turn still running")
	}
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
		if ok != tc.valid || got.text != tc.want {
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
