package codexdesktop

import (
	"crypto/rand"
	"path/filepath"
	"slices"
	"strings"

	"github.com/jacobcxdev/cq/internal/antigravity"
)

func publicActivity(text string) bool {
	return strings.TrimSpace(text) != ""
}

// Each ACP reader owns one turn. Map provider IDs to local item IDs and
// discard replayed or late updates after a model switch.
func (t geminiTurn) activityFor(variant string) (func(antigravity.Activity), func()) {
	slug, effort := t.g.variantSelection(variant)
	items := make(map[string]string)
	warn := func(text string) {
		t.b.emit(map[string]any{"method": "warning", "params": map[string]any{"threadId": t.thread, "message": text}})
	}
	receive := func(a antigravity.Activity) {
		if t.turn == "" {
			return
		}
		t.g.mu.Lock()
		thread := t.g.threads[t.thread]
		if thread.turn != t.turn || thread.ticket == "" || !thread.matchesGeminiSelection(slug, effort) || thread.compact != nil {
			t.g.mu.Unlock()
			return
		}
		var saveErr error
		if a.Kind == "compaction" && a.Status == "completed" {
			// Retain totals but never compact again from a pre-compaction reading.
			thread.usage = thread.usage.updated(antigravity.Usage{})
			t.g.threads[t.thread] = thread
			saveErr = t.g.saveDesktopSelection(t.thread, thread.selection())
		}
		t.g.mu.Unlock()
		switch a.Kind {
		case "artifact":
			if d := t.display; d != nil && filepath.IsAbs(a.ID) {
				path := filepath.ToSlash(a.ID)
				d.progressMu.Lock()
				if !slices.Contains(d.artifacts, path) {
					d.artifacts = append(d.artifacts, path)
				}
				d.progressMu.Unlock()
			}
		case "tool_summary":
			if t.display != nil && publicActivity(a.Notice) && t.display.showCaption(a.Notice) {
				t.toolSummary(a.Notice)
			}
		case "notice":
			if publicActivity(a.Notice) {
				warn(a.Notice)
			}
		case "plan":
			plan := make([]map[string]string, 0, len(a.Plan))
			for _, entry := range a.Plan {
				if !publicActivity(entry.Content) {
					return
				}
				status := entry.Status
				switch status {
				case "pending", "completed":
				case "in_progress":
					status = "inProgress"
				default:
					return
				}
				plan = append(plan, map[string]string{"step": entry.Content, "status": status})
			}
			t.b.emit(map[string]any{"method": "turn/plan/updated", "params": map[string]any{"threadId": t.thread, "turnId": t.turn, "plan": plan}})
		case "compaction":
			id := items[a.ID]
			if id == "" {
				id = "cq_" + rand.Text()
				items[a.ID] = id
				t.compactionItem(id, true)
			}
			if a.Status != "in_progress" {
				t.compactionItem(id, false)
				delete(items, a.ID)
				if a.Status == "failed" {
					warn("Gemini could not compact this session.")
				}
				if saveErr != nil {
					warn("CQ could not save the updated Gemini context meter.")
				}
			}
		}
	}
	// Provider interruption may omit the terminal activity. Settle only
	// the items this reader started, without changing context occupancy.
	return receive, func() {
		for key, id := range items {
			t.compactionItem(id, false)
			delete(items, key)
		}
	}
}

// Publish a live Desktop item, outside the Responses transcript. A caption
// is public text, not reasoning, a new prompt or part of the tool result.
func (t geminiTurn) toolSummary(text string) {
	id := "cq_" + rand.Text()
	emit := func(method, body string) {
		item := map[string]string{"type": "agentMessage", "id": id, "phase": "commentary", "text": body}
		t.b.emit(map[string]any{"method": method, "params": map[string]any{"threadId": t.thread, "turnId": t.turn, "item": item}})
	}
	emit("item/started", "")
	emit("item/completed", text)
}
