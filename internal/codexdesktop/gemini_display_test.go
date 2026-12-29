package codexdesktop

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jacobcxdev/cq/internal/antigravity"
)

func testGeminiDisplay(t *testing.T) *geminiDisplay {
	t.Helper()
	d, err := newGeminiDisplay(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.close)
	return d
}

func geminiDisplayRequest(t *testing.T, url, thread, ticket string) *http.Request {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), "POST", url+"/responses", strings.NewReader(`{"input":"private history"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Thread-Id", thread)
	req.Header.Set("X-Codex-Turn-Metadata", `{"thread_id":"`+thread+`","cq_acp_task":"`+ticket+`"}`)
	return req
}

func geminiDisplayResponse(t *testing.T, req *http.Request, status int) string {
	t.Helper()
	client := &http.Client{Timeout: 5 * time.Second}
	r, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Body.Close()
	if r.StatusCode != status || r.Header.Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("status %d, CORS %q", r.StatusCode, r.Header.Get("Access-Control-Allow-Origin"))
	}
	var body strings.Builder
	if _, err := io.Copy(&body, r.Body); err != nil {
		t.Fatal(err)
	}
	return body.String()
}

type geminiHeartbeatWriter struct {
	*httptest.ResponseRecorder
}

func (geminiHeartbeatWriter) SetWriteDeadline(time.Time) error { return nil }

// The native Responses client ignores SSE comments when measuring idle time.
// A quiet agent must keep the same response alive without generating messages.
func TestGeminiDisplayQuietTurn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := &geminiDisplay{ctx: t.Context(), host: "localhost", path: "/test", tasks: make(map[string]*geminiDisplayTask)}
		ticket, err := d.register("chat", func(_ context.Context, emit func(string) error, _ geminiNative) error {
			time.Sleep(71 * time.Second)
			return emit("done")
		})
		if err != nil {
			t.Fatal(err)
		}
		req := geminiDisplayRequest(t, d.baseURL(), "chat", ticket)
		req.RequestURI = req.URL.RequestURI()
		w := geminiHeartbeatWriter{httptest.NewRecorder()}
		d.serve(w, req)
		body := w.Body.String()
		if strings.Count(body, "event: response.in_progress\n") < 3 {
			t.Fatal("no recurring Responses events while the agent was quiet")
		}
		if strings.Count(body, "event: response.output_item.added\n") != 1 || strings.Count(body, "event: response.completed\n") != 1 {
			t.Fatal("expected one message and one completed response")
		}
	})
}

func TestGeminiDisplaySingleUse(t *testing.T) {
	d := testGeminiDisplay(t)
	const thread = "test-thread"
	const first = "One\n\nevent: hello"
	var calls atomic.Int32
	ticket, err := d.register(thread, func(ctx context.Context, emit func(string) error, _ geminiNative) error {
		calls.Add(1)
		if err := emit(first); err != nil {
			return err
		}
		return emit(" 🦉")
	})
	if err != nil {
		t.Fatal(err)
	}
	request := func() *http.Request { return geminiDisplayRequest(t, d.baseURL(), thread, ticket) }
	for _, mutate := range []func(*http.Request){
		func(r *http.Request) { r.Method = "GET" },
		func(r *http.Request) { r.Host = "other.example" },
		func(r *http.Request) { r.URL.Path = "/responses" },
		func(r *http.Request) { r.Header.Set("Origin", "https://example.org") },
		func(r *http.Request) { r.Header.Set("Thread-Id", "other") },
		func(r *http.Request) { r.Header.Set("X-Codex-Turn-Metadata", "{") },
		func(r *http.Request) { r.Header.Set("X-Codex-Turn-Metadata", `{"cq_acp_task":"unknown"}`) },
		func(r *http.Request) { r.Header.Add("X-Codex-Turn-Metadata", `{}`) },
	} {
		req := request()
		mutate(req)
		geminiDisplayResponse(t, req, http.StatusNotFound)
	}
	if calls.Load() != 0 {
		t.Fatal("unrelated request started a task")
	}
	sse := geminiDisplayResponse(t, request(), http.StatusOK)
	if strings.Contains(sse, "private history") || strings.Contains(sse, ticket) {
		t.Fatal("private metadata or request echoed")
	}
	var types, parts []string
	for _, frame := range strings.Split(strings.TrimSpace(sse), "\n\n") {
		name, data, ok := strings.Cut(frame, "\ndata: ")
		var event struct {
			Type     string
			Sequence int `json:"sequence_number"`
			Delta    string
			Item     struct{ Content []struct{ Text string } }
		}
		if !ok || json.Unmarshal([]byte(data), &event) != nil || name != "event: "+event.Type || event.Sequence != len(types) {
			t.Fatal("invalid SSE event")
		}
		types = append(types, event.Type)
		if event.Type == "response.output_text.delta" {
			parts = append(parts, event.Delta)
		}
		if event.Type == "response.output_item.done" && (len(event.Item.Content) != 1 || event.Item.Content[0].Text != first+" 🦉") {
			t.Fatal("lost final answer")
		}
	}
	if strings.Join(types, ",") != "response.created,response.in_progress,response.output_item.added,response.content_part.added,response.output_text.delta,response.output_text.delta,response.output_text.done,response.content_part.done,response.output_item.done,response.completed" || strings.Join(parts, "") != first+" 🦉" {
		t.Fatalf("wrong lifecycle %v", types)
	}
	geminiDisplayResponse(t, request(), http.StatusNotFound)
	if calls.Load() != 1 {
		t.Fatal("one ticket ran multiple times")
	}
}

func TestGeminiDisplayFailure(t *testing.T) {
	d := testGeminiDisplay(t)
	for _, run := range []func(context.Context, func(string) error, geminiNative) error{
		func(context.Context, func(string) error, geminiNative) error {
			return errors.New("private failure")
		},
		func(context.Context, func(string) error, geminiNative) error { panic("private panic") },
		func(context.Context, func(string) error, geminiNative) error { return nil },
	} {
		ticket, err := d.register("t", run)
		if err != nil {
			t.Fatal(err)
		}
		body := geminiDisplayResponse(t, geminiDisplayRequest(t, d.baseURL(), "t", ticket), 200)
		if !strings.Contains(body, "response.failed") || strings.Contains(body, "response.completed") || strings.Contains(body, "private") {
			t.Fatal("missing sanitised failure")
		}
	}
}

func TestGeminiDisplayInterrupt(t *testing.T) {
	d := testGeminiDisplay(t)
	for _, how := range []string{"discard", "disconnect", "close"} {
		cancelled := make(chan struct{})
		started := make(chan struct{})
		ticket, err := d.register("t", func(ctx context.Context, _ func(string) error, _ geminiNative) error {
			close(started)
			<-ctx.Done()
			close(cancelled)
			return ctx.Err()
		})
		if err != nil {
			t.Fatal(err)
		}
		client := &http.Client{Timeout: 5 * time.Second}
		open := func() *http.Request { return geminiDisplayRequest(t, d.baseURL(), "t", ticket) }
		r, err := client.Do(open())
		if err != nil {
			t.Fatal(err)
		}
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("task did not start")
		}
		geminiDisplayResponse(t, open(), 404)
		switch how {
		case "discard":
			d.discard(ticket)
		case "disconnect":
			r.Body.Close()
		case "close":
			d.close()
		}
		select {
		case <-cancelled:
		case <-time.After(time.Second):
			t.Fatalf("task outlived %s", how)
		}
		r.Body.Close()
	}
	if _, err := d.register("t", func(context.Context, func(string) error, geminiNative) error { return nil }); err == nil {
		t.Fatal("registered after close")
	}
}

func TestGeminiDisplayPendingTicket(t *testing.T) {
	d := testGeminiDisplay(t)
	for _, how := range []string{"discard", "expire"} {
		ticket, err := d.register("t", func(context.Context, func(string) error, geminiNative) error {
			t.Error("inactive ticket started work")
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if how == "discard" {
			d.discard(ticket)
		} else {
			d.mu.Lock()
			d.tasks[ticket].expiry.Reset(0)
			d.mu.Unlock()
			deadline := time.Now().Add(time.Second)
			for {
				d.mu.Lock()
				pending := d.tasks[ticket] != nil
				d.mu.Unlock()
				if !pending {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("expired ticket retained")
				}
				time.Sleep(time.Millisecond)
			}
		}
		geminiDisplayResponse(t, geminiDisplayRequest(t, d.baseURL(), "t", ticket), 404)
	}
}

func TestGeminiDisplayToolBoundaries(t *testing.T) {
	d := testGeminiDisplay(t)
	ticket, err := d.register("thread", func(ctx context.Context, emit func(string) error, native geminiNative) error {
		if err := emit("Reading."); err != nil {
			return err
		}
		for _, status := range []string{"pending", "in_progress", "completed"} {
			native.task.onTool(antigravity.ToolUpdate{ID: "local", Title: "private title", Status: status})
		}
		if err := emit("Checking."); err != nil {
			return err
		}
		if _, err := native.task.callNative(ctx, "", "exec_command", json.RawMessage(`{"cmd":"echo test"}`)); err != nil {
			return err
		}
		return emit("Passed.")
	})
	if err != nil {
		t.Fatal(err)
	}
	post := func(input string) []cloudMessage {
		r := geminiDisplayRequest(t, d.baseURL(), "thread", ticket)
		r.Body = io.NopCloser(strings.NewReader(input))
		r.ContentLength = int64(len(input))
		body := geminiDisplayResponse(t, r, http.StatusOK)
		if strings.Contains(body, "private") {
			t.Fatal("local tool metadata exposed")
		}
		var completed []cloudMessage
		var index int
		for line := range strings.SplitSeq(body, "\n") {
			data, ok := strings.CutPrefix(line, "data: ")
			if !ok {
				continue
			}
			event := cloudHarnessObject([]byte(data))
			if raw := event["output_index"]; raw != nil {
				var got int
				if json.Unmarshal(raw, &got) != nil || got != index {
					t.Fatalf("unexpected output index %s, want %d", raw, index)
				}
			}
			switch cloudHarnessString(event, "type") {
			case "response.output_item.done":
				index++
			case "response.completed":
				if json.Unmarshal(cloudHarnessObject(event["response"])["output"], &completed) != nil || len(completed) != index {
					t.Fatal("invalid response output")
				}
			}
		}
		return completed
	}
	items := post(`{"tools":[{"type":"function","name":"exec_command","parameters":{"type":"object"}}]}`)
	if len(items) != 3 || cloudHarnessString(items[0], "phase") != "commentary" || cloudHarnessString(items[1], "phase") != "commentary" ||
		cloudHarnessString(items[0], "id") == cloudHarnessString(items[1], "id") || cloudHarnessString(items[2], "type") != "function_call" {
		t.Fatal("expected separate progress messages before the native tool")
	}
	result := post(`{"input":[{"type":"function_call_output","call_id":"` + cloudHarnessString(items[2], "call_id") + `","output":"test"}]}`)
	if len(result) != 1 || cloudHarnessString(result[0], "phase") != "final_answer" || !strings.Contains(string(result[0]["content"]), "Passed.") {
		t.Fatal("missing final answer after native tool")
	}
}

func TestGeminiProgressBeyond512Characters(t *testing.T) {
	task := &geminiDisplayTask{ctx: t.Context(), deltas: make(chan geminiDelta, 1)}
	message := strings.Repeat("界", 520)
	if _, err := task.progressTools(nil)[0].Call(t.Context(), cloudHarnessRaw(map[string]string{"message": message})); err != nil || len(task.deltas) != 1 || (<-task.deltas).text != message {
		t.Fatal("lost model progress", err)
	}
}

func TestGeminiSilentToolsAndExplicitProgress(t *testing.T) {
	d := testGeminiDisplay(t)
	var calls atomic.Int32
	ticket, err := d.register("thread", func(ctx context.Context, emit func(string) error, native geminiNative) error {
		tools := native.task.progressTools([]antigravity.Tool{{Name: "read_file", Call: func(context.Context, json.RawMessage) (string, error) {
			calls.Add(1)
			return "private result", nil
		}}})
		for range 2 {
			if _, err := tools[1].Call(ctx, json.RawMessage("{\"path\":\"private path\"}")); err != nil {
				return err
			}
		}
		report := tools[0]
		for _, msg := range []string{"", "  "} {
			if _, err := report.Call(ctx, cloudHarnessRaw(map[string]string{"message": msg})); err == nil {
				return errors.New("invalid progress")
			}
		}
		if _, err := report.Call(ctx, cloudHarnessRaw(map[string]string{"message": "Both files agree."})); err != nil {
			return err
		}
		return emit("Done.")
	})
	if err != nil {
		t.Fatal(err)
	}
	body := geminiDisplayResponse(t, geminiDisplayRequest(t, d.baseURL(), "thread", ticket), 200)
	if calls.Load() != 2 || strings.Contains(body, "private") {
		t.Fatal("incorrect dispatch or disclosure")
	}
	var phases []string
	for _, line := range strings.Split(body, "\n") {
		data, ok := strings.CutPrefix(line, "data: ")
		if !ok {
			continue
		}
		event := cloudHarnessObject([]byte(data))
		if cloudHarnessString(event, "type") == "response.output_item.done" {
			item := cloudHarnessObject(event["item"])
			var parts []struct{ Text string }
			if json.Unmarshal(item["content"], &parts) != nil || len(parts) != 1 {
				t.Fatal("missing content")
			}
			phases = append(phases, cloudHarnessString(item, "phase")+":"+parts[0].Text)
		}
	}
	if strings.Join(phases, "|") != "commentary:Both files agree.|final_answer:Done." {
		t.Fatalf("unexpected phases %q", phases)
	}
}

func TestGeminiNativeResultIntegrity(t *testing.T) {
	const good = `"output":"ok"`
	for _, tc := range []struct {
		name, item, payload, wantError, wantText string
	}{
		{"failed", `"type":"mcpToolCall","status":"failed"`, `"output":"private"`, "failed", ""},
		{"MCP error", `"type":"mcpToolCall","status":"completed","result":{"isError":true}`, `"output":"private"`, "failed", ""},
		{"dynamic error", `"type":"dynamicToolCall","success":false`, good, "failed", ""},
		{"declined", `"type":"dynamicToolCall","status":"declined"`, good, "declined", ""},
		{"interrupted native item", `"type":"commandExecution","status":"interrupted"`, good, "interrupted", ""},
		{"interrupted response", "", `"status":"interrupted","output":"private"`, "interrupted", ""},
		{"empty parts", "", `"output":[]`, "", ""},
		{"response error", "", `"isError":true,"output":"private"`, "failed", ""},
		{"unsupported", "", `"output":[{"type":"input_file","file_id":"private"}]`, "unsupported", ""},
		{"missing", "", `"output":null`, "unsupported", ""},
		{"duplicate", "", `"output":"private"},{"type":"function_call_output","call_id":"CALL","output":"other"`, "duplicate", ""},
		{"empty", "", `"output":""`, "", ""},
		{"text", "", `"output":"{\"isError\":true}"`, "", `{"isError":true}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := testGeminiDisplay(t)
			ticket, err := d.register("thread", func(ctx context.Context, emit func(string) error, native geminiNative) error {
				got, err := native.task.callNative(ctx, "mcp__fixture", "read", json.RawMessage(`{}`))
				if tc.wantError != "" {
					var safe antigravity.ToolError
					if !errors.As(err, &safe) || !strings.Contains(strings.ToLower(err.Error()), tc.wantError) || strings.Contains(err.Error(), "private") || got != "" {
						t.Errorf("expected a safe %s error, got %q, %v", tc.wantError, got, err)
					}
				} else if err != nil || got != tc.wantText {
					t.Errorf("unexpected result %q, %v", got, err)
				}
				return emit("continued")
			})
			if err != nil {
				t.Fatal(err)
			}
			post := func(input string, status int) string {
				r := geminiDisplayRequest(t, d.baseURL(), "thread", ticket)
				r.Body, r.ContentLength = io.NopCloser(strings.NewReader(input)), int64(len(input))
				return geminiDisplayResponse(t, r, status)
			}
			post(`{}`, http.StatusOK)
			d.mu.Lock()
			id := d.tasks[ticket].waiting.id
			d.mu.Unlock()
			g := &geminiDesktop{display: d, threads: map[string]geminiThread{"thread": {turn: "turn", ticket: ticket}}}
			observe := func(turn, call, fields string) {
				g.observe([]byte(`{"method":"item/completed","params":{"threadId":"thread","turnId":"` + turn + `","item":{"id":"` + call + `",` + fields + `}}}`))
			}
			const failed = `"type":"mcpToolCall","status":"failed"`
			observe("turn", "unrelated", failed)
			observe("earlier", id, failed)
			if tc.item != "" {
				observe("turn", id, tc.item)
			}
			post(`{"input":[{"type":"function_call_output","call_id":"wrong","output":"private"}]}`, http.StatusNotFound)
			input := strings.ReplaceAll(`{"input":[{"type":"function_call_output","call_id":"CALL",`+tc.payload+`}]}`, "CALL", id)
			if !strings.Contains(post(input, http.StatusOK), "continued") {
				t.Fatal("matching result did not resume the original turn")
			}
			post(input, http.StatusNotFound)
		})
	}
}

func TestGeminiDisplayUsageBoundary(t *testing.T) {
	d := testGeminiDisplay(t)
	ticket, err := d.register("thread", func(_ context.Context, emit func(string) error, native geminiNative) error {
		for _, reply := range []string{"Earlier.", "Later."} {
			for _, part := range []string{reply[:1], reply[1:]} {
				if err := emit(part); err != nil {
					return err
				}
			}
			native.task.onReplyEnd()
			native.task.onReplyEnd()
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	body := geminiDisplayResponse(t, geminiDisplayRequest(t, d.baseURL(), "thread", ticket), http.StatusOK)
	var done []cloudMessage
	for line := range strings.SplitSeq(body, "\n") {
		data, ok := strings.CutPrefix(line, "data: ")
		if !ok {
			continue
		}
		event := cloudHarnessObject([]byte(data))
		if cloudHarnessString(event, "type") == "response.output_item.done" {
			done = append(done, cloudHarnessObject(event["item"]))
		}
	}
	if len(done) != 2 || cloudHarnessString(done[0], "phase") != "commentary" || !strings.Contains(string(done[0]["content"]), "Earlier.") || cloudHarnessString(done[1], "phase") != "final_answer" || !strings.Contains(string(done[1]["content"]), "Later.") {
		t.Fatalf("unexpected response items %s", done)
	}
}

func TestGeminiContinuationGoalRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, tc := range []struct {
			name          string
			delay, cancel time.Duration
			thread, want  string
		}{
			{"slow", 6 * time.Second, 0, "chat", "objective\n\ncontinue"},
			{"cancelled", 6 * time.Second, time.Second, "chat", ""},
			{"foreign", time.Millisecond, 0, "other", ""},
			{"timeout", 2 * time.Minute, 0, "chat", ""},
		} {
			ctx, cancel := context.WithCancel(t.Context())
			if tc.cancel != 0 {
				time.AfterFunc(tc.cancel, cancel)
			}
			b := &cloudBridge{ctx: t.Context()}
			h := &cloudHarness{b: b, calls: make(map[string]chan cloudMessage), prefix: "cq-harness/goal/"}
			b.harness = h
			calls := 0
			b.local = &cloudLocal{input: cloudTestWriter{write: func(raw []byte) (int, error) {
				calls++
				req := cloudHarnessObject(raw)
				if req.method() != "thread/goal/get" || cloudHarnessString(cloudHarnessObject(req["params"]), "threadId") != "chat" {
					t.Fatal("wrong goal request")
				}
				response := cloudHarnessRaw(map[string]any{"id": req["id"], "result": map[string]any{"goal": cloudHarnessGoal{ThreadID: tc.thread, Objective: "objective", Status: "paused", CreatedAt: 1, UpdatedAt: 2}}})
				time.AfterFunc(tc.delay, func() { h.observe(response) })
				return len(raw), nil
			}}}
			turn := geminiTurn{b: b, thread: "chat"}
			start := time.Now()
			got, err := turn.goalPrompt(ctx, "continue")
			cancel()
			if got != tc.want || (err == nil) != (tc.want != "") || calls != 1 || len(h.calls) != 0 {
				t.Fatalf("%s: got %q, %v, calls %d", tc.name, got, err, calls)
			}
			if tc.cancel != 0 && (!errors.Is(err, context.Canceled) || time.Since(start) != tc.cancel) {
				t.Fatal("goal read outlived the turn")
			}
			if tc.name == "timeout" && !strings.Contains(err.Error(), "timed out") {
				t.Fatal(err)
			}
		}
	})
}

func TestGeminiAutomaticTurnIdentity(t *testing.T) {
	const model = geminiPrefix + "gemini-helium"
	g := testGemini(t)
	g.threads = map[string]geminiThread{"chat": {model: model, ticket: "active", turn: "current", lastTurn: "previous"}}
	g.startTurn("chat", "previous")
	if g.threads["chat"].turn != "current" {
		t.Fatal("late start replaced the active turn")
	}

	item := geminiInputItem{Type: "message", Role: "user", Content: json.RawMessage(`[{"type":"input_text","text":"<codex_internal_context source=\"goal\">"}]`)}
	for _, metadata := range []string{
		`null`,
		`{"turn_id":"previous","content_item_kinds":["goal.internal_context"]}`,
		`{"turn_id":"current","content_item_kinds":["user.goal"]}`,
		`{"turn_id":"current","content_item_kinds":["goal.internal_context","extra"]}`,
	} {
		item.Metadata = json.RawMessage(metadata)
		if geminiGoalContext([]geminiInputItem{item}, "current") != "" {
			t.Fatalf("accepted unrelated goal metadata %s", metadata)
		}
	}
}

func TestGeminiQueueIdentity(t *testing.T) {
	d := testGeminiDisplay(t)
	const model = geminiPrefix + "gemini-helium"
	ticket, err := d.register("chat", func(context.Context, func(string) error, geminiNative) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	d.mu.Lock()
	d.tasks[ticket].queuedTurn, d.tasks[ticket].queuedModel = "turn", model
	d.mu.Unlock()
	for _, tc := range []struct{ chat, turn, model, parent, want string }{
		{"chat", "other", model, "", ""},
		{"chat", "turn", model + "-changed", "", ""},
		{"other", "turn", model, "", ""},
		{"chat", "turn", model, "other", ""},
		{"chat", "turn", model, "", ticket},
	} {
		req := geminiDisplayRequest(t, d.baseURL(), "chat", "")
		if tc.parent != "" {
			req.Header.Set("X-Codex-Parent-Thread-Id", tc.parent)
		}
		if got := d.queuedTicket(req, tc.chat, tc.turn, tc.model); got != tc.want {
			t.Fatal("mismatched queued turn binding")
		}
	}
}

func TestGeminiDisplayNativeArtifacts(t *testing.T) {
	g := testGemini(t)
	d := testGeminiDisplay(t)
	ticket, err := d.register("A", func(_ context.Context, emit func(string) error, _ geminiNative) error { return emit("Saved.") })
	if err != nil {
		t.Fatal(err)
	}
	g.threads = map[string]geminiThread{"A": {model: geminiPrefix + "gemini-helium", turn: "current", ticket: ticket, provider: "openai"}}
	turn := geminiTurn{g: g, thread: "A", turn: "current", display: d.tasks[ticket]}
	receive, finish := turn.activityFor("gemini-helium-low")
	path := filepath.Join(t.TempDir(), "my output", "walkthrough.md")
	for range 2 {
		receive(antigravity.Activity{Kind: "artifact", ID: path})
	}
	receive(antigravity.Activity{Kind: "artifact", ID: "relative"})
	delete(g.threads, "A")
	receive(antigravity.Activity{Kind: "artifact", ID: path + "-stale"})
	finish()
	sse := geminiDisplayResponse(t, geminiDisplayRequest(t, d.baseURL(), "A", ticket), http.StatusOK)
	var streamed, saved string
	for _, line := range strings.Split(sse, "\n") {
		data, ok := strings.CutPrefix(line, "data: ")
		if !ok {
			continue
		}
		var evt struct {
			Type, Delta string
			Response    struct {
				Output []struct{ Content []struct{ Text string } }
			}
		}
		if json.Unmarshal([]byte(data), &evt) != nil {
			t.Fatal("invalid event")
		}
		switch evt.Type {
		case "response.output_text.delta":
			streamed += evt.Delta
		case "response.completed":
			for _, item := range evt.Response.Output {
				for _, content := range item.Content {
					saved += content.Text
				}
			}
		}
	}
	want := "Saved.\n\n" + `:codex-file-citation{path="` + filepath.ToSlash(path) + `" purpose="output"}`
	if streamed != want || saved != want {
		t.Fatalf("stream %q, saved %q; want %q", streamed, saved, want)
	}
}

func TestGeminiDisplayLongHistory(t *testing.T) {
	d := testGeminiDisplay(t)
	ticket, err := d.register("chat", func(ctx context.Context, emit func(string) error, n geminiNative) error {
		if len(n.tools) != 1 || n.goal != "goal" || len(n.rendered) != 1 || n.rendered[0].text != "developer" {
			t.Error("lost tool or context after long history")
			return emit("lost")
		}
		out, err := n.tools[0].Call(ctx, json.RawMessage(`{"cmd":"echo hi"}`))
		if err != nil || out != "fresh" {
			t.Errorf("continuation returned %d bytes, err=%v", len(out), err)
		}
		return emit("done")
	})
	if err != nil {
		t.Fatal(err)
	}
	d.mu.Lock()
	task := d.tasks[ticket]
	task.queuedTurn, task.queuedModel = "turn", "cq-agy-gemini-pro-orchestrator-neon"
	d.mu.Unlock()

	// The native client replays its history even when the ACP session is warm.
	post := func(tail string) string {
		req := geminiDisplayRequest(t, d.baseURL(), "chat", "")
		req.Header.Set("X-Codex-Turn-Metadata", `{"model":"cq-agy-gemini-pro-orchestrator-neon","thread_id":"chat","turn_id":"turn"}`)
		req.Body = io.NopCloser(longGeminiHistory(tail))
		req.ContentLength = -1
		req.RequestURI = req.URL.RequestURI()
		w := geminiHeartbeatWriter{httptest.NewRecorder()}
		d.serve(w, req)
		if w.Code != 200 {
			t.Fatalf("long history: HTTP %d", w.Code)
		}
		return w.Body.String()
	}
	event := post(`{"type":"message","role":"developer","content":[{"type":"input_text","text":"developer"}]},
	{"type":"message","role":"user","content":[{"type":"input_text","text":"goal"}],"internal_chat_message_metadata_passthrough":{"turn_id":"turn","content_item_kinds":["goal.internal_context"]}}],
	"tools":[{"type":"function","name":"exec_command","parameters":{"type":"object"}}]}`)
	d.mu.Lock()
	pending := task.waiting
	d.mu.Unlock()
	if pending == nil || !strings.Contains(event, pending.id) {
		t.Fatal("missing tool call")
	}
	event = post(`{"type":"function_call_output","call_id":"` + pending.id + `","output":"fresh"}]}`)
	if !strings.Contains(event, "done") || !strings.Contains(event, "response.completed") {
		t.Fatal("missing completion")
	}
}

func longGeminiHistory(tail string) io.Reader {
	var body []io.Reader
	body = append(body, strings.NewReader(`{"input":[`))
	old := `{"type":"function_call_output","call_id":"old","output":"` + strings.Repeat("x", 8192) + `"},`
	for range 8192 {
		body = append(body, strings.NewReader(old))
	}
	body = append(body, strings.NewReader(tail))
	return io.MultiReader(body...)
}

func TestGeminiLongHistoryCompaction(t *testing.T) {
	const trigger = `{"type":"compaction_trigger"}`
	if !geminiCompactRequest(longGeminiHistory(trigger+`],"model":"model"}`), "model") {
		t.Fatal("long history blocked compaction")
	}
	for _, input := range []string{
		`{"Type":"compaction_trigger"}`, trigger + `,{}`, trigger + "," + trigger, `{"type":"compaction_trigger","extra":0}`, `{"type":"message","type":"compaction_trigger"}`,
		`{"type":"message","Type":"compaction_trigger"}`, `{"type":"message"}`, trigger + `],"Model":"other","input":[` + trigger,
	} {
		if geminiCompactRequest(strings.NewReader(`{"input":[`+input+`],"model":"model"}`), "model") {
			t.Fatalf("accepted %s", input)
		}
	}
}

func TestGeminiStreamingCallIdentity(t *testing.T) {
	a := geminiAction{id: "test", kind: "function_call"}
	for _, body := range []string{
		`{"input":[{"type":"function_call_output","call-id":"test","output":"wrong"}]}`,
		`{"input":[{"type":"function_call_output","call_id":"test","output":"wrong"}]}{}`,
		`{"input":[{"type":"function_call_output","call_id":"test","output":"wrong"},`,
	} {
		if _, ok := a.output(strings.NewReader(body)); ok {
			t.Fatal("accepted invalid continuation")
		}
	}
}
