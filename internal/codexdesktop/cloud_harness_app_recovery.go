package codexdesktop

import "encoding/json"

// Caller holds h.mu. Never detach an unpersisted chat or race a pending
// settings change. A successful startup rearms recovery for the next outage.
func (t *cloudHarnessThread) canRecoverAppTools() bool {
	if t == nil || !t.appToolsTimedOut || t.awaitingRollout || t.routeUnverified ||
		t.boundModel == "" || t.selectedModel != t.boundModel || t.activeTurnID != "" {
		return false
	}
	provider := cloudHarnessString(t.settings, "modelProvider")
	return (provider == "openai" || provider == geminiProvider) && t.canSwitchDesktopRoute(provider)
}

// A timed-out codex_app stays failed across a warm resume. Check only the
// affected chat's connection before releasing it. Global MCP reloads also
// disturb unrelated chats and may start servers the user has disabled.
func (h *cloudHarness) recoverAppTools(id string) {
	h.mu.Lock()
	t := h.threads[id]
	if !t.canRecoverAppTools() {
		h.mu.Unlock()
		return
	}
	revision := t.activityRevision
	h.mu.Unlock()

	status, err := h.call("mcpServerStatus/list", map[string]any{
		"threadId": id, "serverName": "codex_app", "detail": "toolsAndAuthOnly",
	})
	var rows []struct{ Name, RuntimeStatus string }
	failed := err == nil && json.Unmarshal(status["data"], &rows) == nil && len(rows) == 1 &&
		rows[0].Name == "codex_app" && rows[0].RuntimeStatus == "failed" && string(status["nextCursor"]) == "null"
	if failed {
		queue, err := h.call("thread/queue/list", map[string]any{"threadId": id, "limit": 1})
		if err != nil || string(queue["data"]) != "[]" || string(queue["nextCursor"]) != "null" {
			return
		}
	}

	h.op.Lock()
	defer h.op.Unlock()
	h.mu.Lock()
	if t != h.threads[id] || t.activityRevision != revision || !t.canRecoverAppTools() {
		h.mu.Unlock()
		return
	}
	if !failed {
		t.appToolsTimedOut = false
		h.mu.Unlock()
		return
	}
	provider, model, route := cloudHarnessString(t.settings, "modelProvider"), t.boundModel, t.route
	h.mu.Unlock()
	if _, err := h.reopenDesktop(id, model, "", provider, route, true); err != nil {
		h.b.event(map[string]any{"desktop_app_mcp_recovery_failed": true, "thread_id": id})
	}
}
