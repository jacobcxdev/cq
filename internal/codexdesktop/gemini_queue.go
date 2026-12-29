package codexdesktop

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/jacobcxdev/cq/internal/antigravity"
)

// A native queue entry can be edited, removed, or restored before Codex
// starts it. Bind only the final user item confirmed by the app server.
// Never copy pending input into a parallel queue, or resubmit it ourselves.
func (g *geminiDesktop) observeQueued(params cloudMessage) {
	id, turn := cloudHarnessString(params, "threadId"), cloudHarnessString(params, "turnId")
	t := g.threads[id]
	if t.ticket == "" || turn == "" || t.turn != turn {
		return
	}
	item := cloudHarnessObject(params["item"])
	if cloudHarnessString(item, "type") != "userMessage" || cloudHarnessString(item, "clientId") == "" {
		return
	}
	d := g.display
	d.mu.Lock()
	defer d.mu.Unlock()
	if task := d.tasks[t.ticket]; task != nil && task.queuedTurn == turn {
		select {
		case task.queuedInput <- item["content"]:
		default:
		}
	}
}

// Neither a queued submission nor a goal continuation has a turn/start
// request to patch. Bind the native turn before its HTTP request arrives.
// Only queued submissions subsequently emit a userMessage.
func (g *geminiDesktop) bindAutomaticTurn(id string, t geminiThread) {
	d := g.display
	d.mu.Lock()
	b := d.children.bridge
	d.mu.Unlock()
	if b == nil || b.harness == nil || !g.enabled() {
		return
	}
	for _, entry := range g.modelEntries() {
		if entry.Slug != t.model {
			continue
		}
		variant := entry.variants[t.effort]
		if variant == "" {
			return
		}
		input := make(chan json.RawMessage, 1)
		ticket, err := d.register(id, func(ctx context.Context, emit func(string) error, n geminiNative) error {
			var task geminiTask
			var err error
			if n.resume != nil {
				return g.runTask(ctx, b, id, variant, t.scope, task, emit, n)
			}
			if n.goal != "" {
				turn := geminiTurn{b: b, thread: id}
				task.Prompt, err = turn.goalPrompt(ctx, n.goal)
				if err != nil {
					return err
				}
			} else {
				select {
				case content := <-input:
					task, err = geminiInput(content)
					if err != nil {
						return err
					}
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(2 * time.Second):
					return antigravity.ToolError("Codex did not supply the queued message.")
				}
			}
			if t.needsHistory {
				task.history, err = geminiHistory(ctx, b.harness, id, t.lastTurn)
				if err != nil {
					return err
				}
			}
			return g.runTask(ctx, b, id, variant, t.scope, task, emit, n)
		})
		if err != nil {
			return
		}
		t.ticket = ticket
		g.threads[id] = t
		d.mu.Lock()
		if task := d.tasks[ticket]; task != nil {
			task.queuedTurn, task.queuedModel, task.queuedInput = t.turn, entry.Slug, input
			close(d.children.changed)
			d.children.changed = make(chan struct{})
		}
		d.mu.Unlock()
		return
	}
}

// An accepted continuation needs the objective as well as Codex's current
// instructions. Wait on the turn's cancellable RPC, not the background
// harness probe deadline. Codex may pause the next turn in the meantime.
func (t geminiTurn) goalPrompt(ctx context.Context, instructions string) (string, error) {
	result, err := t.call(ctx, "thread/goal/get", map[string]string{"threadId": t.thread})
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if rpc, ok := err.(*cloudHarnessRPCError); ok && rpc.reason == "rpc_timeout" {
			return "", antigravity.ToolError("Codex timed out reading the goal before Gemini started.")
		}
		return "", antigravity.ToolError("Could not read the current Codex goal.")
	}
	goal, err := cloudHarnessGoalResult(t.thread, result)
	if err != nil || goal == nil {
		return "", antigravity.ToolError("Codex returned no valid goal for this conversation.")
	}
	return goal.Objective + "\n\n" + instructions, nil
}

// The same wrapper can appear in user text and in earlier turns.
// Match Codex's classification and current turn, not the wrapper.
func geminiGoalContext(items []geminiInputItem, turn string) string {
	for _, item := range items {
		if item.Type != "message" || item.Role != "user" {
			continue
		}
		var meta struct {
			Turn  string   `json:"turn_id"`
			Kinds []string `json:"content_item_kinds"`
		}
		if json.Unmarshal(item.Metadata, &meta) != nil || meta.Turn != turn {
			continue
		}
		var parts []struct{ Type, Text string }
		if json.Unmarshal(item.Content, &parts) != nil || len(parts) != len(meta.Kinds) {
			continue
		}
		for i, kind := range meta.Kinds {
			if kind == "goal.internal_context" && parts[i].Type == "input_text" {
				return parts[i].Text
			}
		}
	}
	return ""
}

// Like compact, a queued turn has no per-turn metadata patch. HTTP can
// arrive before the stdio event. Require the exact observed identities.
func (d *geminiDisplay) queuedTicket(r *http.Request, id, turn, model string) string {
	if id == "" || turn == "" || !desktopUsesACP(model) || r.Header.Get("Thread-Id") != id || len(r.Header.Values("X-Codex-Parent-Thread-Id")) != 0 {
		return ""
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	for {
		d.mu.Lock()
		for key, task := range d.tasks {
			if task.thread == id && task.queuedTurn == turn && task.queuedModel == model {
				d.mu.Unlock()
				return key
			}
		}
		changed := d.children.changed
		d.mu.Unlock()
		if changed == nil {
			return ""
		}
		select {
		case <-ctx.Done():
			return ""
		case <-changed:
		}
	}
}
