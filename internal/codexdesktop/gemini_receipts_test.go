package codexdesktop

import (
	"context"
	"encoding/json"
	"testing"
)

func TestGeminiReceiptRequiresLiveMatchingCall(t *testing.T) {
	const name = "read_file"
	const args = `{"path":"a.txt","start_line":2}`
	ctx, cancel := context.WithCancel(t.Context())
	task := &geminiDisplayTask{thread: "one", ctx: ctx, actions: make(chan *geminiAction, 1)}
	d := &geminiDisplay{tasks: map[string]*geminiDisplayTask{"ticket": task}}
	turn := geminiTurn{thread: "one", turn: "first", display: task}
	for _, native := range []string{"call_codex_tool", "send_message_to_thread", "exec_command", "apply_patch", "spawn_agent", "report_progress"} {
		if turn.observeTool(ctx, native, json.RawMessage(args)) != nil {
			t.Fatalf("duplicated native operation %s", native)
		}
	}
	finish := turn.observeTool(ctx, name, json.RawMessage(args))
	action := <-task.actions
	task.waiting = action
	meta := func(thread, id, turn string) json.RawMessage {
		return cloudHarnessRaw(map[string]any{"threadId": thread, "callId": id, "x-codex-turn-metadata": map[string]string{"turn_id": turn}})
	}
	ordinary := meta("one", action.id, "first")
	result := json.RawMessage(`{"content":[{"type":"text","text":"receipt"}],"isError":false}`)
	action.result <- geminiToolOutput{}
	finish(result)
	for _, tc := range []struct {
		name, args string
		meta       json.RawMessage
	}{
		{name, args, nil}, {name, args, meta("two", action.id, "first")}, {name, args, meta("one", "old", "first")},
		{name, args, meta("one", action.id, "second")}, {"list_directory", args, ordinary}, {name, `{"path":"b.txt"}`, ordinary},
	} {
		if got := d.lookupReceipt(ctx, tc.name, json.RawMessage(tc.args), tc.meta); got != nil {
			t.Fatal("released a mismatched receipt")
		}
	}
	if got := d.lookupReceipt(ctx, name, json.RawMessage(`{"start_line":2, "path":"a.txt"}`), ordinary); string(got) != string(result) {
		t.Fatal("missing result")
	}
	if got := d.lookupReceipt(ctx, name, json.RawMessage(args), ordinary); got != nil {
		t.Fatal("repeated receipt")
	}
	cancel()
}

func TestGeminiReceiptsParallelAndInterrupted(t *testing.T) {
	d := &geminiDisplay{tasks: make(map[string]*geminiDisplayTask)}
	const name = "read_tool_result"
	var collected []chan json.RawMessage
	for _, id := range []string{"a", "b", "c"} {
		task := &geminiDisplayTask{ctx: t.Context(), thread: id, actions: make(chan *geminiAction, 1)}
		turn := geminiTurn{thread: id, turn: "turn", display: task}
		finish := turn.observeTool(t.Context(), name, json.RawMessage(`{"tool":"read_file","cursor":"next"}`))
		a := <-task.actions
		task.waiting = a
		d.mu.Lock()
		d.tasks[id] = task
		d.mu.Unlock()
		meta := cloudHarnessRaw(map[string]any{"threadId": id, "callId": a.id, "x-codex-turn-metadata": map[string]string{"turn_id": "turn"}})
		ch := make(chan json.RawMessage, 1)
		collected = append(collected, ch)
		ctx, cancel := context.WithCancel(t.Context())
		t.Cleanup(cancel)
		if id == "a" {
			cancel()
		}
		go func() {
			defer func() {
				if recover() != nil {
					t.Error("receipt lookup panicked")
				}
				close(ch)
			}()
			ch <- d.lookupReceipt(ctx, name, json.RawMessage(a.args), meta)
		}()
		a.result <- geminiToolOutput{}
		if id == "a" && <-ch != nil {
			t.Fatal("cancelled request received content")
		}
		finish(cloudHarnessRaw(id))
	}
	for i, id := range []string{"b", "c"} {
		if s := <-collected[i+1]; string(s) != string(cloudHarnessRaw(id)) {
			t.Fatal("mixed up parallel receipts")
		}
	}
}
