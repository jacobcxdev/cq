package codexdesktop

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"encoding/json/jsontext"
	"slices"
	"time"

	"github.com/jacobcxdev/cq/internal/antigravity"
)

const (
	receiptPath      = "/receipts"
	receiptServer    = "cq_acp"
	receiptNamespace = "mcp__" + receiptServer
	receiptConfig    = "mcp_servers." + receiptServer + ".url"
)

// These operations have no corresponding native call. Commands, edits,
// collaboration, and connected tools already get native items. Public progress
// is an assistant message, not another tool invocation.
var receiptTools = []string{"list_directory", "read_file", "codex_skills", "find_codex_tools", antigravity.ReadToolResult}

type geminiReceipt struct {
	turn    string
	result  chan json.RawMessage
	claimed bool // protected by geminiDisplay.mu
}

// Let Codex produce its normal MCP lifecycle and persist the result. Only
// the existing ACP server executes the operation. Never feed Codex's formatted
// or truncated copy back to the model.
func (t geminiTurn) observeTool(ctx context.Context, name string, input json.RawMessage) func(json.RawMessage) {
	if t.turn == "" || t.display == nil || !slices.Contains(receiptTools, name) {
		return nil
	}
	receipt := &geminiReceipt{turn: t.turn, result: make(chan json.RawMessage, 1)}
	action := &geminiAction{id: "call_" + rand.Text(), kind: "function_call", namespace: receiptNamespace, name: name, args: string(input), receipt: receipt, result: make(chan geminiToolOutput, 1)}
	start := func() bool {
		select {
		case t.display.actions <- action:
			return true
		case <-ctx.Done():
			return false
		case <-t.display.ctx.Done():
			return false
		}
	}
	// Deferred discovery must first use the native search action on this
	// same Responses stream. Queue its local result only after that returns.
	discovery := name == "find_codex_tools"
	if !discovery && !start() {
		return nil
	}
	done, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer func() { _ = recover(); close(stopped) }()
		start := time.Now()
		tick := time.NewTicker(time.Minute)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-done:
				return
			case now := <-tick.C:
				if !discovery {
					t.b.emit(map[string]any{"method": "item/mcpToolCall/progress", "params": map[string]any{
						"threadId": t.thread, "turnId": t.turn, "itemId": action.id, "message": now.Sub(start).Round(time.Second).String(),
					}})
				}
			}
		}
	}()
	return func(result json.RawMessage) {
		close(done)
		<-stopped
		receipt.result <- result
		if discovery && !start() {
			return
		}
		select {
		case <-action.result:
		case <-t.display.ctx.Done():
		case <-ctx.Done():
		}
	}
}

// The private endpoint has no executors. Match the live native request
// against the one waiting ACP call, including the originating conversation,
// turn and arguments. Release the display lock before waiting for a result.
func (d *geminiDisplay) lookupReceipt(ctx context.Context, name string, args, meta json.RawMessage) json.RawMessage {
	var m struct {
		ThreadID, CallID string
		Turn             struct {
			ID string `json:"turn_id"`
		} `json:"x-codex-turn-metadata"`
	}
	if json.Unmarshal(meta, &m) != nil || m.ThreadID == "" || m.CallID == "" || m.Turn.ID == "" {
		return nil
	}
	d.mu.Lock()
	for _, task := range d.tasks {
		a := task.waiting
		if task.thread != m.ThreadID || task.ctx.Err() != nil || ctx.Err() != nil || a == nil || a.id != m.CallID || a.name != name || a.receipt == nil || a.receipt.turn != m.Turn.ID || a.receipt.claimed {
			continue
		}
		left, right := jsontext.Value(a.args), jsontext.Value(args).Clone()
		order := jsontext.ReorderRawObjects(true)
		if left.Format(order) != nil || right.Format(order) != nil || !bytes.Equal(left, right) {
			break
		}
		a.receipt.claimed = true
		d.mu.Unlock()
		select {
		case result := <-a.receipt.result:
			return result
		case <-ctx.Done():
			return nil
		case <-task.ctx.Done():
			return nil
		}
	}
	d.mu.Unlock()
	return nil
}
