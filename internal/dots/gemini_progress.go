package dots

import (
	"context"
	"encoding/json"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jacobcxdev/cq/internal/antigravity"
)

// Report only public commentary and actions actually dispatched by the
// private bridge. Never show provider reasoning, titles, or arguments.
func (task *geminiDisplayTask) progressTools(tools []antigravity.Tool) []antigravity.Tool {
	for i, tool := range tools {
		status := geminiActionStatus(tool.Name)
		if status == "" {
			continue
		}
		tools[i].Call = func(ctx context.Context, input json.RawMessage) (string, error) {
			now := time.Now()
			last := task.lastMessage.Load()
			if now.Sub(time.Unix(0, last)) >= time.Minute && task.lastMessage.CompareAndSwap(last, now.UnixNano()) {
				if err := task.commentary(ctx, status); err != nil {
					return "", err
				}
			}
			return tool.Call(ctx, input)
		}
	}
	return append(tools, antigravity.Tool{
		Name: "report_progress", Description: "Post a short user-visible update to Codex during work. Report observations and next steps only. Omit private reasoning, sensitive data and the final answer.",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{"message": map[string]any{"type": "string", "maxLength": 512}}, "required": []string{"message"}, "additionalProperties": false},
		Call: func(ctx context.Context, raw json.RawMessage) (string, error) {
			var args struct{ Message string }
			if json.Unmarshal(raw, &args) != nil || strings.TrimSpace(args.Message) == "" || utf8.RuneCountInString(args.Message) > 512 || geminiHistorySensitive.MatchString(args.Message) {
				return "", antigravity.ToolError("Provide a short public progress update.")
			}
			if err := task.commentary(ctx, strings.TrimSpace(args.Message)); err != nil {
				return "", err
			}
			return "Sent", nil
		},
	})
}

func (task *geminiDisplayTask) commentary(ctx context.Context, text string) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-task.ctx.Done():
		return task.ctx.Err()
	case task.deltas <- geminiDelta{text: text, commentary: true}:
		task.lastMessage.Store(time.Now().UnixNano())
		return nil
	}
}

func geminiActionStatus(name string) string {
	switch name {
	case "read_file", "list_directory":
		return "Inspecting project files."
	case "codex_skills":
		return "Checking Codex skills."
	case "find_codex_tools":
		return "Looking up available Codex tools."
	case "call_codex_tool":
		return "Calling a connected Codex tool."
	case "exec_command":
		return "Requesting a command through Codex."
	case "write_stdin":
		return "Checking a running command."
	case "apply_patch":
		return "Submitting an edit to Codex."
	case "wait_agent", "wait":
		return "Waiting for a subagent."
	case "spawn_agent":
		return "Requesting a subagent."
	}
	return ""
}
