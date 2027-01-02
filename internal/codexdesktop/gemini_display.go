package codexdesktop

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jacobcxdev/cq/internal/antigravity"
)

// geminiDisplay lets the native client persist and display an ACP task. Only
// the stdio bridge can start work. Each native tool result resumes that same task.
type geminiDisplay struct {
	ctx        context.Context
	host, path string
	server     *http.Server
	receipts   http.Handler
	mu         sync.Mutex
	tasks      map[string]*geminiDisplayTask
	children   geminiChildRegistry
}

type geminiDelta struct {
	sealed     json.RawMessage
	text       string
	commentary bool
}

type geminiDisplayTask struct {
	streamTurn, lastComment string
	progressMu              sync.Mutex
	lastPublic              time.Time
	lastCaption             string
	artifacts               []string
	directChildModel        string
	queuedTurn, queuedModel string
	queuedInput             chan json.RawMessage
	nativeAssignment        bool
	compact                 *geminiCompact
	thread, path            string
	assignments             map[string]*geminiAction
	run                     func(context.Context, func(string) error, geminiNative) error
	expiry                  *time.Timer
	ctx                     context.Context
	cancel                  context.CancelFunc
	deltas                  chan geminiDelta
	onTool                  func(antigravity.ToolUpdate)
	onReplyEnd              func()
	actions                 chan *geminiAction
	done                    chan error
	started                 bool
	waiting                 *geminiAction
	steering                geminiSteering
}

func newGeminiDisplay(ctx context.Context) (*geminiDisplay, error) {
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	d := &geminiDisplay{
		ctx: ctx, host: l.Addr().String(), path: "/" + rand.Text(),
		tasks: make(map[string]*geminiDisplayTask),
	}
	d.receipts = antigravity.ReceiptHandler(d.host, d.path+receiptPath, receiptTools, d.lookupReceipt)
	d.server = &http.Server{
		Handler: http.HandlerFunc(d.serve), BaseContext: func(net.Listener) context.Context { return ctx },
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second, IdleTimeout: time.Minute, MaxHeaderBytes: 64 << 10,
	}
	go func() {
		defer func() { _ = recover() }()
		defer d.close()
		stop := context.AfterFunc(ctx, d.close)
		defer stop()
		_ = d.server.Serve(l)
	}()
	return d, nil
}

func (d *geminiDisplay) baseURL() string { return "http://" + d.host + d.path }

func (d *geminiDisplay) register(threadID string, run func(context.Context, func(string) error, geminiNative) error) (string, error) {
	return d.registerTask(threadID, nil, run)
}

func (d *geminiDisplay) registerTask(threadID string, compact *geminiCompact, run func(context.Context, func(string) error, geminiNative) error) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.tasks == nil || len(d.tasks) >= 128 || threadID == "" || run == nil {
		return "", errors.New("Gemini display unavailable")
	}
	ticket := rand.Text()
	ctx, cancel := context.WithCancel(d.ctx)
	task := &geminiDisplayTask{compact: compact, thread: threadID, run: run, ctx: ctx, cancel: cancel, deltas: make(chan geminiDelta), actions: make(chan *geminiAction), done: make(chan error, 1)}
	task.steering = geminiSteering{handoff: make(chan struct{}), input: make(chan antigravity.Steer, 8), wake: make(chan struct{}, 1), changed: make(chan struct{}, 1)}
	task.expiry = time.AfterFunc(2*time.Minute, func() {
		d.discard(ticket)
		if compact != nil {
			compact.expire(ticket)
		}
	})
	d.tasks[ticket] = task
	return ticket, nil
}

func (task *geminiDisplayTask) stop() {
	task.expiry.Stop()
	task.cancel()
}

func (d *geminiDisplay) discard(ticket string) {
	d.mu.Lock()
	task := d.tasks[ticket]
	delete(d.tasks, ticket)
	d.mu.Unlock()
	if task != nil {
		task.stop()
	}
}

func (d *geminiDisplay) close() {
	d.mu.Lock()
	if d.tasks == nil {
		d.mu.Unlock()
		return
	}
	tasks := d.tasks
	d.tasks = nil
	d.mu.Unlock()
	for _, task := range tasks {
		task.stop()
	}
	_ = d.server.Close()
}

// Codex reports failures in item/completed even when the subsequent
// Responses input contains only text. Never infer a failure from that text.
func (d *geminiDisplay) observeToolResult(ticket, thread string, item cloudMessage) {
	switch cloudHarnessString(item, "type") {
	case "commandExecution", "fileChange", "mcpToolCall", "dynamicToolCall", "collabAgentToolCall":
	default:
		return
	}
	failure := geminiToolFailure(cloudHarnessString(item, "status"),
		string(item["success"]) == "false" || cloudHarnessBool(item, "isError", false) || cloudHarnessBool(cloudHarnessObject(item["result"]), "isError", false))
	if failure == "" {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	task := d.tasks[ticket]
	if task != nil && task.thread == thread && task.waiting != nil && task.waiting.id == cloudHarnessString(item, "id") {
		task.waiting.failure = failure
	}
}

// Only one HTTP response may own the ACP stream. A native tool ends that
// response, but keeps the agent alive until the matching continuation arrives.
func (d *geminiDisplay) claim(r *http.Request) (string, *geminiDisplayTask) {
	var meta struct {
		Kind   string `json:"request_kind"`
		Model  string `json:"model"`
		Thread string `json:"thread_id"`
		Parent string `json:"parent_thread_id"`
		Ticket string `json:"cq_acp_task"`
		Turn   string `json:"turn_id"`
		Steer  string `json:"cq_acp_steer"`
	}
	if r.Method != "POST" || r.Host != d.host || r.RequestURI != d.path+"/responses" ||
		len(r.Header.Values("Origin")) != 0 || len(r.Header.Values("Thread-Id")) != 1 ||
		len(r.Header.Values("X-Codex-Turn-Metadata")) != 1 ||
		json.Unmarshal([]byte(r.Header.Get("X-Codex-Turn-Metadata")), &meta) != nil {
		return "", nil
	}
	if meta.Kind == "compaction" && meta.Ticket == "" && meta.Steer == "" {
		return d.claimCompact(r, meta.Thread, meta.Turn, meta.Parent)
	}
	if meta.Ticket == "" && meta.Steer == "" {
		meta.Ticket = d.queuedTicket(r, meta.Thread, meta.Turn, meta.Model)
	}
	d.mu.Lock()
	task := d.tasks[meta.Ticket]
	// A spawned task inherits the parent's metadata and needs its own
	// ticket. A direct child turn must match both its binding and ticket.
	child := task == nil || task.thread != r.Header.Get("Thread-Id")
	if child || task.directChildModel != "" {
		d.mu.Unlock()
		confirmed := d.claimChild(r)
		if child {
			meta.Ticket, meta.Steer = confirmed, ""
		} else if confirmed != meta.Ticket {
			return "", nil
		}
		d.mu.Lock()
		task = d.tasks[meta.Ticket]
	}
	if task == nil || task.compact != nil || task.thread != r.Header.Get("Thread-Id") || child && task.directChildModel != "" {
		d.mu.Unlock()
		return "", nil
	}
	if task.started && task.waiting == nil {
		q := &task.steering
		ready := q.handoff
		if child && q.match(meta.Turn, meta.Steer) < 0 {
			deadline := time.After(2 * time.Second)
			for d.tasks[meta.Ticket] == task && q.match(meta.Turn, meta.Steer) < 0 {
				changed := d.children.changed
				d.mu.Unlock()
				select {
				case <-changed:
				case <-r.Context().Done():
					return "", nil
				case <-task.ctx.Done():
					return "", nil
				case <-deadline:
					return "", nil
				}
				d.mu.Lock()
			}
		}
		known := q.match(meta.Turn, meta.Steer) >= 0
		comment, path := task.lastComment, task.path
		mail := !known && meta.Thread == task.thread && meta.Turn != "" && meta.Turn == task.streamTurn && comment != ""
		d.mu.Unlock()
		var reply string
		if mail {
			reply = childContinuation(r.Body, comment, path)
		}
		if !known && reply == "" {
			return "", nil
		}
		// Codex may start the continuation before closing the old stream.
		select {
		case <-ready:
		case <-r.Context().Done():
			return "", nil
		case <-task.ctx.Done():
			return "", nil
		}
		d.mu.Lock()
		if d.tasks[meta.Ticket] != task || q.handoff != ready {
			d.mu.Unlock()
			return "", nil
		}
		// The original stream may have selected an action while this
		// request waited. Validate its result below using the unread body.
		if task.waiting == nil {
			defer d.mu.Unlock()
			if mail {
				if task.lastComment != comment || q.finished || len(q.pending)+len(q.input) >= cap(q.input) {
					return "", nil
				}
				q.input <- antigravity.Steer{Prompt: reply}
			} else if !q.receive(meta.Turn, meta.Steer) {
				return "", nil
			}
			task.lastComment = ""
			q.handoff = make(chan struct{})
			return meta.Ticket, task
		}
		if mail {
			d.mu.Unlock()
			return "", nil
		}
	}
	pending := task.waiting
	if pending == nil {
		if !task.expiry.Stop() {
			d.mu.Unlock()
			return "", nil
		}
		task.started = true
		task.streamTurn = meta.Turn
		task.steering.receive(meta.Turn, meta.Steer)
		d.mu.Unlock()
		tools, err := task.nativeTools(r.Body)
		if err != nil {
			d.discard(meta.Ticket)
			return "", nil
		}
		tools.steer = task.steering.input
		go d.start(task, tools)
		return meta.Ticket, task
	}
	d.mu.Unlock()
	result, ok := pending.output(r.Body)
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.tasks[meta.Ticket] != task || task.waiting != pending {
		return "", nil
	}
	if !ok {
		// A new same-turn submission can win the race with the tool SSE.
		// Release the caller with an interruption, never replay the tool.
		if result.failure != geminiSteerInterrupted || meta.Thread != task.thread || meta.Turn != task.streamTurn ||
			meta.Steer == "" || task.steering.match(meta.Turn, meta.Steer) < 0 {
			return "", nil
		}
	}
	task.waiting = nil
	task.steering.handoff = make(chan struct{})
	task.lastComment = ""
	task.steering.receive(meta.Turn, meta.Steer)
	if pending.failure != "" {
		result.failure = pending.failure
	}
	pending.result <- result
	return meta.Ticket, task
}

func (d *geminiDisplay) start(task *geminiDisplayTask, tools geminiNative) {
	var err error
	defer func() {
		if recover() != nil {
			err = errors.New("task panic")
		}
		task.done <- err
	}()
	if err = task.ctx.Err(); err != nil {
		return
	}
	send := func(s string) error {
		select {
		case <-task.ctx.Done():
			return task.ctx.Err()
		case task.deltas <- geminiDelta{text: s}:
			return nil
		}
	}
	// ACP delivers text and tool updates in order. Local tools do not end
	// the Responses stream, so mark the preceding message as commentary
	// before accepting any new text. Never forward a tool's private payload.
	textOpen, replyEnded := false, false
	// A new ACP message ID or a usage event can separate replies. Wait for
	// the next delta so a terminal usage event leaves the final answer intact.
	task.onReplyEnd = func() { replyEnded = textOpen }
	emit := func(s string) error {
		if s == "" {
			return nil
		}
		task.notePublicText()
		if replyEnded {
			replyEnded = false
			if err := send(""); err != nil {
				return err
			}
		}
		textOpen = true
		return send(s)
	}
	task.onTool = func(update antigravity.ToolUpdate) {
		if textOpen && (update.Status == "" || update.Status == "pending" || update.Status == "in_progress") {
			textOpen, replyEnded = false, false
			_ = send("")
		}
	}
	for {
		if err = task.run(task.ctx, emit, tools); err != nil {
			return
		}
		tools.resume = d.nextSteer(task.ctx, task)
		if tools.resume == nil {
			return
		}
	}
}

func (d *geminiDisplay) serve(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == d.path+receiptPath {
		d.receipts.ServeHTTP(w, r)
		return
	}
	if strings.HasPrefix(r.URL.Path, d.path+"/native/") {
		d.serveParent(w, r)
		return
	}
	// A native OpenAI-origin thread can prewarm a WebSocket. Tell the
	// client immediately that this endpoint serves Responses over HTTP.
	if r.Method == http.MethodGet && r.Host == d.host && r.RequestURI == d.path+"/responses" && strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		w.WriteHeader(http.StatusUpgradeRequired)
		return
	}
	if d.serveNativeChild(w, r) {
		return
	}
	ticket, task := d.claim(r)
	if task == nil {
		http.NotFound(w, r)
		return
	}
	continued := false
	var offered *geminiAction
	defer func() {
		if !continued && !d.yieldSteer(task, offered, r.Context().Err() != nil) {
			d.discard(ticket)
		}
	}()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	rc := http.NewResponseController(w)
	write := func(format string, args ...any) bool {
		if rc.SetWriteDeadline(time.Now().Add(10*time.Second)) != nil {
			return false
		}
		_, err := fmt.Fprintf(w, format, args...)
		return err == nil && rc.Flush() == nil
	}
	seq := 0
	event := func(kind string, fields map[string]any) bool {
		fields["type"], fields["sequence_number"] = kind, seq
		seq++
		data, err := json.Marshal(fields)
		return err == nil && write("event: %s\ndata: %s\n\n", kind, data)
	}
	responseID := "resp_" + rand.Text()
	resp := map[string]any{"id": responseID, "object": "response", "status": "in_progress", "output": []any{}}
	if !event("response.created", map[string]any{"response": resp}) || !event("response.in_progress", map[string]any{"response": resp}) {
		return
	}
	var answer strings.Builder
	var itemID string
	var item map[string]any
	var textBytes int
	output := []any{}
	textEvent := func(kind, key string, value any) bool {
		return event(kind, map[string]any{"item_id": itemID, "output_index": len(output), "content_index": 0, key: value})
	}
	part := func(text string) map[string]any {
		return map[string]any{"type": "output_text", "text": text, "annotations": []any{}}
	}
	finishText := func(commentary bool) bool {
		if answer.Len() == 0 {
			return true
		}
		// ACP does not identify the phase until the next action or end of turn.
		item["status"], item["phase"] = "completed", "final_answer"
		if commentary {
			item["phase"] = "commentary"
			d.mu.Lock()
			task.lastComment = itemID
			d.mu.Unlock()
		}
		content := part(answer.String())
		item["content"] = []any{content}
		if !textEvent("response.output_text.done", "text", answer.String()) ||
			!textEvent("response.content_part.done", "part", content) ||
			!event("response.output_item.done", map[string]any{"item": item, "output_index": len(output)}) {
			return false
		}
		output = append(output, item)
		answer.Reset()
		return true
	}
	finish := func(action *geminiAction, steer bool) bool {
		if !finishText(steer || action != nil) {
			if action != nil {
				action.result <- geminiToolOutput{failure: geminiSteerInterrupted}
			}
			return false
		}
		if action != nil {
			call := action.item()
			d.mu.Lock()
			offered = action
			task.waiting = action
			close(task.steering.handoff)
			action.recipient = task.path
			if action.recipient == "" {
				action.recipient = "/root"
			}
			if action.namespace == "collaboration" && (action.name == "spawn_agent" || action.name == "send_message" || action.name == "followup_task") {
				// ACP supplies ordinary text. Without an explicit empty list,
				// Codex treats the message argument as an encrypted payload.
				call["encrypted_function_args"] = []string{}
				if task.assignments == nil {
					task.assignments = make(map[string]*geminiAction)
				}
				task.assignments[action.id] = action
			}
			d.mu.Unlock()
			fields := map[string]any{"item": call, "output_index": len(output)}
			if !event("response.output_item.added", fields) || !event("response.output_item.done", fields) {
				return false
			}
			output = append(output, call)
		}
		resp["status"], resp["output"] = "completed", output
		return event("response.completed", map[string]any{"response": resp})
	}
	heartbeat := time.NewTicker(10 * time.Second)
	defer heartbeat.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-task.ctx.Done():
			return
		case <-heartbeat.C:
			// Codex resets the idle deadline only on parsed SSE events.
			if !event("response.in_progress", map[string]any{"response": resp}) {
				return
			}
		case chunk := <-task.deltas:
			if len(chunk.sealed) > 0 {
				fields := map[string]any{"item": chunk.sealed, "output_index": len(output)}
				if !event("response.output_item.added", fields) || !event("response.output_item.done", fields) {
					return
				}
				output = append(output, chunk.sealed)
				continue
			}
			if chunk.commentary && !finishText(true) {
				return
			}
			delta := chunk.text
			if delta == "" {
				if !finishText(true) {
					return
				}
				continue
			}
			textBytes += len(delta)
			if textBytes > 8<<20 {
				geminiDisplayFailed(event, responseID, nil)
				return
			}
			if answer.Len() == 0 {
				itemID = "msg_" + rand.Text()
				item = map[string]any{"id": itemID, "type": "message", "role": "assistant", "status": "in_progress", "content": []any{}}
				if chunk.commentary {
					item["phase"] = "commentary"
				}
				if !event("response.output_item.added", map[string]any{"item": item, "output_index": len(output)}) ||
					!textEvent("response.content_part.added", "part", part("")) {
					return
				}
			}
			answer.WriteString(delta)
			if !textEvent("response.output_text.delta", "delta", delta) {
				return
			}
			if chunk.commentary && !finishText(true) {
				return
			}
		case <-task.steering.wake:
			if d.split(task) {
				finish(nil, true)
				return
			}
		case action := <-task.actions:
			continued = finish(action, false)
			return
		case err := <-task.done:
			if c := task.compact; err == nil && c != nil && len(c.sealed) > 0 {
				fields := map[string]any{"item": c.sealed, "output_index": 0}
				if event("response.output_item.added", fields) && event("response.output_item.done", fields) {
					output = append(output, c.sealed)
					finish(nil, false)
				}
				return
			}
			if err != nil || answer.Len() == 0 {
				geminiDisplayFailed(event, responseID, err)
				return
			}
			if refs := task.outputCitations(); refs != "" {
				if !textEvent("response.output_text.delta", "delta", refs) {
					return
				}
				answer.WriteString(refs)
			}
			finish(nil, false)
			return
		}
	}
}

func geminiDisplayFailed(event func(string, map[string]any) bool, id string, err error) {
	message := "Gemini did not finish the task. Check the last action before retrying."
	if err == nil {
		message = "Gemini ended the turn without a final message."
	}
	if safe, ok := err.(antigravity.ToolError); ok {
		message = string(safe)
	}
	switch err {
	case antigravity.ErrModelUnavailable, antigravity.ErrPermissionDenied, antigravity.ErrSessionUnavailable, antigravity.ErrUnavailable:
		message = err.Error()
	}
	// The local prompt ticket is spent. Codex retries unknown errors and
	// rate_limit_exceeded on native-origin chats, hiding the cause behind
	// a 404. Its terminal invalid_prompt mapping preserves the safe message
	// without replaying the turn or reporting an OpenAI billing problem.
	event("response.failed", map[string]any{"response": map[string]any{
		"id": id, "status": "failed", "error": map[string]any{
			"code": "invalid_prompt", "message": message,
		},
	}})
}

// Codex constructs native output cards from citations on completed messages.
// Include them in both the live delta and persisted final item, once per file.
func (task *geminiDisplayTask) outputCitations() string {
	task.progressMu.Lock()
	defer task.progressMu.Unlock()
	var refs strings.Builder
	for _, path := range task.artifacts {
		refs.WriteString("\n\n:codex-file-citation{path=")
		refs.WriteString(strconv.Quote(path))
		refs.WriteString(` purpose="output"}`)
	}
	return refs.String()
}
