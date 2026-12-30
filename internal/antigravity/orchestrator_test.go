package antigravity

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func fakeOrchestrator() bool {
	var msg struct {
		Message struct{ Content []struct{ Text string } }
	}
	dec := json.NewDecoder(os.Stdin)
	args := strings.Join(os.Args[1:], " ")
	if !strings.Contains(args, "--conversation existing") || !strings.Contains(args, "Claude Opus 5.5 (Low)") || !strings.Contains(args, "Gemini Hydrogen (High)") || strings.Contains(args, "--agent") || strings.Contains(args, "instruction-probe") {
		return false
	}
	data, err := os.ReadFile(".agents/hooks.json")
	var hooks map[string]struct{ PreInvocation []struct{ Command string } }
	if err != nil || json.Unmarshal(data, &hooks) != nil {
		return false
	}
	cmd := strings.Fields(hooks["cq-orchestrator"].PreInvocation[0].Command)
	emit := func(event, model string, index int) fields {
		raw, _ := json.Marshal(fields{"hookEventName": event, "conversationId": "existing", "modelName": model, "invocationNum": index})
		var out bytes.Buffer
		RunOrchestratorHook(cmd[len(cmd)-2:], bytes.NewReader(raw), &out)
		var v fields
		if json.Unmarshal(out.Bytes(), &v) != nil {
			return nil
		}
		return v
	}
	// A full startup catalogue can fill stdout before the CLI reads stdin.
	if _, err := os.Stat("../large-init"); err == nil {
		fmt.Print(strings.Repeat(" ", 1<<20))
	}
	fmt.Println(`{"event":"init","init":{"model":"gemini-pro-orchestrator"}}`)
	for {
		if err := dec.Decode(&msg); err != nil {
			return errors.Is(err, io.EOF)
		}
		if len(msg.Message.Content) != 2 || msg.Message.Content[0].Text != "rule-probe" {
			return false
		}
		name := msg.Message.Content[1].Text
		if name == "dropped" {
			f, e := os.OpenFile("../dispatch", os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
			if e == nil {
				_, _ = f.WriteString("1")
				_ = f.Close()
			}
			return false
		}
		const p = "claude-opus-5-5-low"
		if name == "fallback" {
			if emit("PreInvocation", "gemini-4-neon-high", 0)["terminationBehavior"] != "terminate" {
				return false
			}
			return true
		}
		if name != "no-hooks" {
			if !strings.Contains(fmt.Sprint(emit("PreInvocation", p, 0)), "instruction-probe") {
				return false
			}
			switch name {
			case "missing":
			case "mismatched":
				emit("PostInvocation", hydrogenHigh, 0)
			default:
				emit("PostInvocation", p, 0)
			}
			if name == "both" {
				emit("PreInvocation", hydrogenHigh, 1)
				emit("PostInvocation", hydrogenHigh, 1)
			}
		}
		if name == "quota" {
			fmt.Println(`{"event":"result","result":{"status":"ERROR","error":"RESOURCE_EXHAUSTED"}}`)
			return true
		}
		fmt.Println(`{"event":"step_update","step_update":{"conversation_id":"existing","step_type":"thinking","text_delta":"private"}}`)
		fmt.Println(`{"event":"step_update","step_update":{"conversation_id":"existing","step_type":"agent_response","text_delta":"answer"}}`)
		fmt.Println(`{"event":"result","result":{"conversation_id":"existing","status":"SUCCESS","response":"answer"}}`)
	}
}

func TestOrchestratorRoles(t *testing.T) {
	const executor = "gemini-4-hydrogen-high"
	models := []Model{{ID: "gemini-4-neon-xhigh"}, {ID: "gemini-4-carbon-high"}, {ID: "claude-opus-5-5-low"}, {ID: "claude-sonnet-5-5-high"}, {ID: executor}}
	if len(OrchestratorVariants(models)) != 0 {
		t.Fatal("standalone models do not imply Orchestrator")
	}
	models = append(models, Model{ID: "gemini-pro-orchestrator"})
	if v := OrchestratorVariants(models); len(v) != 1 || v[0].Planner != "gemini-4-carbon-high" {
		t.Fatalf("fixed Carbon pairing: %v", v)
	}
	models = append(models, Model{ID: "gemini-pro-orchestrator-neon"})
	variants := OrchestratorVariants(models)
	if len(variants) != 3 {
		t.Fatalf("got %v", variants)
	}
	for i, v := range variants {
		if v.Planner != models[i].ID || v.Executor != executor {
			t.Fatalf("pair: %+v", v)
		}
	}
}

func TestOrchestratorRun(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		failure error
	}{
		{"both", nil}, {"planner", nil}, {"fallback", ErrModelUnavailable}, {"missing", errProtocol}, {"mismatched", errProtocol}, {"quota", errUsageLimit}, {"no-hooks", errProtocol},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := profileWorkspace(t)
			var receipt OrchestratorReceipt
			req := Request{CodexProfile: true, Dir: root, Model: "gemini-pro-orchestrator-opus-low", Orchestrator: OrchestratorVariant{Planner: "claude-opus-5-5-low", Executor: "gemini-4-hydrogen-high"},
				SessionID: "existing", Prompt: tc.name, Instructions: "instruction-probe", UserContext: []string{"rule-probe"},
				OnOrchestrator: func(r OrchestratorReceipt) { receipt = r }}
			var output string
			id, err := Run(context.Background(), exe, req, func(text string) error { output += text; return nil })
			if !errors.Is(err, tc.failure) {
				t.Fatalf("got %v, want %v", err, tc.failure)
			}
			if tc.failure == nil {
				if id != "existing" || output != "answer" || receipt.Planner != req.Orchestrator.Planner || receipt.PlannerCalls != 1 || (receipt.ExecutorCalls == 1) != (tc.name == "both") {
					t.Fatalf("id=%s output=%q receipt=%+v", id, output, receipt)
				}
			} else if id != "" || receipt.PlannerCalls != 0 {
				t.Fatal("committed failed turn")
			}
			if matches, _ := filepath.Glob(filepath.Join(root, "orchestrator-*")); len(matches) != 0 {
				t.Fatal("left live customisation")
			}
		})
	}
}

func TestOrchestratorFullPipes(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	root := profileWorkspace(t)
	if err := os.WriteFile(filepath.Join(root, "large-init"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	req := Request{CodexProfile: true, Dir: root, Model: "gemini-pro-orchestrator-opus-low",
		Orchestrator: OrchestratorVariant{Planner: "claude-opus-5-5-low", Executor: hydrogenHigh},
		SessionID:    "existing", Prompt: strings.Repeat("x", 1<<20), Instructions: "instruction-probe", UserContext: []string{"rule-probe"}}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var output string
	id, err := Run(ctx, exe, req, func(s string) error { output += s; return nil })
	if err != nil || id != "existing" || output != "answer" {
		t.Fatalf("id=%q output=%q err=%v", id, output, err)
	}
}

func TestOrchestratorHookBoundary(t *testing.T) {
	pair := OrchestratorVariant{Planner: "gemini-4-carbon-low", Executor: "gemini-4-hydrogen-high"}
	req := Request{Orchestrator: pair, Permission: func(_ context.Context, p Permission) bool {
		var input struct{ ServerName, ToolName string }
		return json.Unmarshal([]byte(p.RawInput), &input) == nil && input.ServerName == "cq" && input.ToolName == "read_file"
	}}
	h := orchestratorState{req: req}
	check := func(event, model, tool string) fields {
		return h.handle(t.Context(), roleEvent{Event: event, Model: model, Tool: tool, Session: "chat"})
	}
	if check("PreToolUse", pair.Planner, "mcp_cq_read_file")["decision"] != "deny" {
		t.Fatal("tool before role check")
	}
	check("PreInvocation", pair.Planner, "")
	for _, tool := range []string{"run_command", "read_file", "mcp_else_read_file", "mcp_cq_hidden", "call_mcp_tool"} {
		if check("PreToolUse", pair.Planner, tool)["decision"] != "deny" {
			t.Errorf("unexpected permission for %s", tool)
		}
	}
	for _, tool := range []string{"mcp_cq_read_file", "exit_plan_mode"} {
		if check("PreToolUse", pair.Planner, tool)["decision"] != "allow" {
			t.Errorf("denied %s", tool)
		}
	}
}

func TestOrchestratorImageScope(t *testing.T) {
	steer := make(chan Steer, 1)
	const planner = "gemini-4-neon-xhigh"
	h := orchestratorState{req: Request{Steer: steer, Orchestrator: OrchestratorVariant{planner, hydrogenHigh}}}
	h.images.dir = t.TempDir()
	png := Image{testPNG, "image/png"}
	prompt, err := h.images.attach("compare", []Image{png, png})
	if err != nil || len(h.images.paths) != 2 || strings.Contains(prompt, testPNG) || strings.Contains(prompt, h.images.dir) {
		t.Fatalf("staging: %v %q", err, prompt)
	}
	first, second := h.images.paths[0], h.images.paths[1]
	if !strings.HasSuffix(prompt, "\n"+filepath.Base(first)+"\n"+filepath.Base(second)) || first == second {
		t.Fatal("attachment order")
	}
	check := func(model, path, want string) {
		t.Helper()
		out := h.handle(t.Context(), roleEvent{Event: "PreToolUse", Session: "chat", Model: model, Tool: "read_file", ReadPath: path})
		if out["decision"] != want {
			t.Fatalf("read %q: %v", path, out)
		}
		if want == "auto_approve" {
			data, err := os.ReadFile(out["overwrite"].(fields)["Path"].(string))
			if err != nil || base64.StdEncoding.EncodeToString(data) != testPNG {
				t.Fatalf("original image unavailable: %v", err)
			}
		}
	}
	check(planner, first, "deny")
	h.handle(t.Context(), roleEvent{Event: "PreInvocation", Session: "chat", Model: planner})
	check(planner, filepath.Base(first), "auto_approve")
	check(planner, second, "auto_approve")
	check(hydrogenHigh, first, "deny")
	check(planner, filepath.Join(t.TempDir(), filepath.Base(first)), "deny")
	check(planner, "../"+filepath.Base(first), "deny")
	check(planner, ".agents/hooks.json", "deny")
	endpoint, closeServer, err := serveTurn(t.Context(), h.handler)
	if err != nil {
		t.Fatal(err)
	}
	defer closeServer()
	raw, _ := json.Marshal(fields{"hookEventName": "PreToolUse", "modelName": planner, "conversationId": "chat",
		"toolCall": fields{"name": "read_file", "args": fields{"Path": first, "toolSummary": 12}}})
	var out bytes.Buffer
	RunOrchestratorHook([]string{hookCommand, endpoint}, bytes.NewReader(raw), &out)
	var reply struct {
		Decision  string
		Overwrite struct{ Path string }
	}
	if json.Unmarshal(out.Bytes(), &reply) != nil || reply.Decision != "auto_approve" || reply.Overwrite.Path != first {
		t.Fatalf("optional caption broke image read: %s", out.String())
	}
	h.handle(t.Context(), roleEvent{Event: "PostInvocation", Session: "chat", Model: planner})
	steer <- Steer{Images: []Image{png}}
	step := h.handle(t.Context(), roleEvent{Event: "PreInvocation", Session: "chat", Model: hydrogenHigh, Index: 1})
	if len(h.images.paths) != 3 || !strings.Contains(fmt.Sprint(step), filepath.Base(h.images.paths[2])) {
		t.Fatalf("missing image-only steer: %v", step)
	}
	check(hydrogenHigh, h.images.paths[2], "auto_approve")
	paths := h.images.paths
	h.images.clear()
	for _, path := range paths {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("retained attachment %s", path)
		}
		check(hydrogenHigh, path, "deny")
	}
	h.handle(t.Context(), roleEvent{Event: "PostInvocation", Session: "chat", Model: hydrogenHigh, Index: 1})
	steer <- Steer{Images: []Image{{testPNG, "image/jpeg"}}}
	step = h.handle(t.Context(), roleEvent{Event: "PreInvocation", Session: "chat", Model: planner, Index: 2})
	if step["terminationBehavior"] != "terminate" || h.err != errTurn || len(h.images.paths) != 0 {
		t.Fatal("accepted mismatched image type")
	}
}

func TestOrchestratorPublicToolSummary(t *testing.T) {
	const planner = "gemini-4-neon-xhigh"
	var got []Activity
	h := orchestratorState{req: Request{
		Orchestrator: OrchestratorVariant{Planner: planner, Executor: hydrogenHigh},
		OnActivity:   func(a Activity) { got = append(got, a) },
		Permission: func(_ context.Context, p Permission) bool {
			return !strings.Contains(p.RawInput, "forbidden")
		},
	}}
	endpoint, closeServer, err := serveTurn(t.Context(), h.handler)
	if err != nil {
		t.Fatal(err)
	}
	defer closeServer()
	h.handle(t.Context(), roleEvent{Event: "PreInvocation", Session: "chat", Model: planner})
	for _, tc := range []struct{ tool, args, decision string }{
		{"mcp_cq_forbidden", `{"toolSummary":"denied"}`, "deny"},
		{"mcp_cq_report_progress", `{"toolSummary":"duplicate","message":"progress"}`, "allow"},
		{"mcp_cq_read_file", `{"arguments":{"toolSummary":"nested"}}`, "allow"},
		{"mcp_cq_read_file", `{"toolSummary":12}`, "allow"},
		{"mcp_cq_read_file", `{"toolSummary":"   "}`, "allow"},
		{"mcp_cq_read_file", `{"toolSummary":"Verify the inventory count","path":"private"}`, "allow"},
	} {
		input := fmt.Sprintf(`{"hookEventName":"PreToolUse","modelName":%q,"conversationId":"chat","toolCall":{"name":%q,"args":%s}}`, planner, tc.tool, tc.args)
		var output bytes.Buffer
		RunOrchestratorHook([]string{hookCommand, endpoint}, strings.NewReader(input), &output)
		var v fields
		if json.Unmarshal(output.Bytes(), &v) != nil || v["decision"] != tc.decision || v["injectSteps"] != nil {
			t.Fatalf("unexpected hook reply for %s: %s", tc.tool, output.String())
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(got) != 1 || got[0].Kind != "tool_summary" || got[0].Notice != "Verify the inventory count" {
		t.Fatalf("expected just the public tool summary, got %+v", got)
	}
}

func TestOrchestratorFailureDetails(t *testing.T) {
	for _, tc := range []struct {
		detail, category string
		want             error
	}{
		{"failed to construct executor: unknown model key MODEL_PLACEHOLDER_PRIVATE: model not found", "model", nil},
		{"Post https://private.invalid: dial tcp: lookup private.invalid: no such host", "DNS", nil},
		{"RESOURCE_EXHAUSTED: private", "", errUsageLimit},
		{"other private failure", "", errTurn},
	} {
		input := fmt.Sprintf(`{"event":"init"}
{"event":"result","result":{"status":"ERROR","error":%q}}`, tc.detail)
		_, err := readOrchestrator(strings.NewReader(input), Request{}, &TurnUsage{}, func(string) error { t.Fatal("unexpected response"); return nil })
		if tc.want != nil {
			if err != tc.want {
				t.Errorf("got %v, want %v", err, tc.want)
			}
			continue
		}
		msg, ok := err.(ToolError)
		if !ok || !strings.Contains(string(msg), tc.category) || strings.Contains(strings.ToLower(string(msg)), "private") {
			t.Errorf("expected a safe %s diagnostic", tc.category)
		}
	}
}

func TestOrchestratorStreamUsage(t *testing.T) {
	for _, tc := range []struct {
		name, raw string
		want      TurnUsage
	}{
		{"cache-excluded", `{"input_tokens":42555,"output_tokens":407,"thinking_tokens":118,"cache_read_tokens":127707,"total_tokens":42962}`, TurnUsage{InputTokens: 170262, OutputTokens: 407, ThoughtTokens: 118, CachedReadTokens: 127707, TotalTokens: 170669}},
		{"no-cache", `{"input_tokens":32,"output_tokens":8,"total_tokens":40}`, TurnUsage{InputTokens: 32, OutputTokens: 8, TotalTokens: 40}},
		{"negative-cache", `{"input_tokens":32,"output_tokens":8,"total_tokens":40,"cache_read_tokens":-1}`, TurnUsage{}},
		{"malformed", `{"input_tokens":"bad"}`, TurnUsage{}},
		{"overflow", `{"input_tokens":32,"output_tokens":8,"total_tokens":40,"cache_read_tokens":9223372036854775807}`, TurnUsage{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := `{"event":"init"}
{"event":"result","result":{"conversation_id":"sample","response":"ok","status":"SUCCESS","usage":` + tc.raw + `}}`
			var got TurnUsage
			var text string
			id, err := readOrchestrator(strings.NewReader(input), Request{}, &got, func(s string) error { text += s; return nil })
			if err != nil || id != "sample" || text != "ok" || got != tc.want {
				t.Fatalf("usage %+v, session %q, output %q, err %v", got, id, text, err)
			}
		})
	}
}

func TestOrchestratorStreamBoundary(t *testing.T) {
	const start = `{"event":"init"}
{"event":"step_update","step_update":{"conversation_id":"sample","step_type":"agent_response","step_index":1,"text_delta":"first"}}
{"event":"step_update","step_update":{"conversation_id":"sample","step_type":"agent_response","step_index":1,"text_delta":" "}}
{"event":"step_update","step_update":{"conversation_id":"sample","step_type":"tool","step_index":2,"tool_name":"mcp_cq_read_file","state":"DONE"}}
{"event":"step_update","step_update":{"conversation_id":"sample","step_type":"thinking","step_index":3,"text_delta":"hidden"}}
`
	for _, tc := range []struct {
		name, delta, final, want string
		err                      error
	}{
		{"streamed", "answer", "answer", "first |answer", nil},
		{"terminal-only", "", "answer", "first |answer", nil},
		{"limited", "⚠ RESOURCE", quotaWarning, "first |", errUsageLimit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := start + fmt.Sprintf(`{"event":"step_update","step_update":{"conversation_id":"sample","step_type":"agent_response","step_index":4,"text_delta":%q}}
{"event":"result","result":{"conversation_id":"sample","response":%q,"status":"SUCCESS"}}`, tc.delta, tc.final)
			var text string
			req := Request{OnMessageBoundary: func() { text += "|" }}
			_, err := readOrchestrator(strings.NewReader(input), req, &TurnUsage{}, func(s string) error { text += s; return nil })
			if !errors.Is(err, tc.err) || text != tc.want {
				t.Fatalf("output %q, err %v", text, err)
			}
		})
	}
}

func TestOrchestratorUsageAfterResume(t *testing.T) {
	const stream = `{"event":"init"}
{"event":"step_update","step_update":{"conversation_id":"sample","step_index":7,"step_type":"agent_response","state":"DONE","usage":{"input_tokens":33412,"output_tokens":4,"total_tokens":33416}}}
{"event":"step_update","step_update":{"conversation_id":"sample","step_index":7,"step_type":"agent_response","state":"DONE","usage":{"input_tokens":33412,"output_tokens":4,"total_tokens":33416}}}
{"event":"step_update","step_update":{"conversation_id":"sample","step_index":8,"step_type":"tool","state":"DONE","usage":{"input_tokens":30,"output_tokens":4,"total_tokens":34,"cache_read_tokens":33000}}}
{"event":"result","result":{"conversation_id":"sample","status":"SUCCESS","response":"ok","usage":{"input_tokens":66555,"output_tokens":12,"total_tokens":66567,"cache_read_tokens":33000}}}`
	var got TurnUsage
	_, err := readOrchestrator(strings.NewReader(stream), Request{SessionID: "sample"}, &got, func(string) error { return nil })
	want := TurnUsage{InputTokens: 66442, OutputTokens: 8, CachedReadTokens: 33000, TotalTokens: 66450}
	if err != nil || got != want {
		t.Fatalf("got %+v, want %+v, err %v", got, want, err)
	}
}
