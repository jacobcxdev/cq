package dots

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"time"

	"github.com/jacobcxdev/cq/internal/antigravity"
)

// Native thread settings are the authority for local tools. Only these
// fields survive the RPC. Instructions and Responses history stay private.
type geminiScope struct {
	revision                                       uint64
	plan                                           bool
	cwd, sandbox, profile                          string
	policy, approvalPolicy, roots, disabledPlugins json.RawMessage
	reviewer                                       string
}

func geminiNativeScope(result cloudMessage) geminiScope {
	s := geminiScope{sandbox: cloudHarnessString(cloudHarnessObject(result["sandbox"]), "type"), policy: result["sandbox"]}
	return s.updated(result)
}

func (s geminiScope) updated(params cloudMessage) geminiScope {
	if mode := cloudHarnessString(cloudHarnessObject(params["collaborationMode"]), "mode"); mode != "" {
		s.plan = mode == "plan"
	}
	if cwd := cloudHarnessString(params, "cwd"); cwd != "" {
		s.cwd = cwd
	}
	if p := cloudHarnessString(params, "permissions"); p != "" {
		s.profile, s.policy = p, nil
		s.sandbox = map[string]string{":workspace": "workspaceWrite", ":read-only": "readOnly", ":danger-full-access": "dangerFullAccess"}[p]
	}
	if sandbox := cloudHarnessString(cloudHarnessObject(params["sandboxPolicy"]), "type"); sandbox != "" {
		s.sandbox, s.profile, s.policy = sandbox, "", params["sandboxPolicy"]
	}
	if raw := params["approvalPolicy"]; len(raw) > 0 && string(raw) != "null" {
		s.approvalPolicy = raw
	}
	if raw := params["activePermissionProfile"]; len(raw) > 0 {
		s.profile = cloudHarnessString(cloudHarnessObject(raw), "id")
	}
	if reviewer := cloudHarnessString(params, "approvalsReviewer"); reviewer != "" {
		s.reviewer = reviewer
	}
	if roots := params["runtimeWorkspaceRoots"]; len(roots) > 0 && string(roots) != "null" {
		s.roots = roots
	}
	if disabled := params["disabledPluginIds"]; len(disabled) > 0 && string(disabled) != "null" {
		s.disabledPlugins = disabled
	}
	return s
}

// Never infer direct filesystem access from a custom profile's legacy
// sandbox projection. Its files are accessible only via native Codex tools.
func (s geminiScope) directReads() bool {
	switch s.profile {
	case "", ":workspace", ":read-only", ":danger-full-access":
	default:
		return false
	}
	return s.sandbox == "workspaceWrite" || s.sandbox == "dangerFullAccess" || s.sandbox == "readOnly"
}

type geminiTurn struct {
	display      *geminiDisplayTask
	g            *geminiDesktop
	b            *cloudBridge
	thread, turn string
}

func (t geminiTurn) call(ctx context.Context, method string, params any) (cloudMessage, error) {
	if t.b.harness == nil {
		return nil, antigravity.ErrUnavailable
	}
	return t.b.harness.callContext(ctx, "stdio", method, params, 90*time.Second)
}

// Derive progress from the host operations we really execute. Avoid copying
// private file contents, commands or tool outputs into the sidebar.
func (t geminiTurn) observeTool(tool antigravity.Tool) antigravity.Tool {
	call := tool.Call
	tool.Call = func(ctx context.Context, input json.RawMessage) (result string, err error) {
		if t.turn == "" {
			return call(ctx, input)
		}
		id := "cq_" + rand.Text()
		notify := func(method, status, timestamp string) {
			item := map[string]any{"id": id, "type": "mcpToolCall", "tool": tool.Name, "server": "cq", "arguments": map[string]any{}, "status": status}
			t.b.emit(map[string]any{"method": method, "params": map[string]any{"threadId": t.thread, "turnId": t.turn, "item": item, timestamp: time.Now().UnixMilli()}})
		}
		notify("item/started", "inProgress", "startedAtMs")
		status := "failed"
		defer func() { notify("item/completed", status, "completedAtMs") }()
		// Native calls already have their own progress stream. Keep CQ's
		// local tools visible while waiting for a single long operation.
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
					t.b.emit(map[string]any{"method": "item/mcpToolCall/progress", "params": map[string]any{
						"threadId": t.thread, "turnId": t.turn, "itemId": id,
						"message": fmt.Sprintf("Waiting for %s (%s elapsed).", tool.Name, now.Sub(start).Round(time.Second)),
					}})
				}
			}
		}()
		defer func() { close(done); <-stopped }()
		result, err = call(ctx, input)
		if err == nil {
			status = "completed"
		}
		return result, err
	}
	return tool
}
