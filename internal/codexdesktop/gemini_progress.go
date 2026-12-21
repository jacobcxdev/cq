package codexdesktop

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/jacobcxdev/cq/internal/antigravity"
)

// Only Gemini can supply assistant commentary. Tool execution has its
// own native activity events, even when the model makes no announcement.
func (task *geminiDisplayTask) progressTools(tools []antigravity.Tool) []antigravity.Tool {
	report := antigravity.Tool{
		Name: "report_progress", Description: "Use before starting tool work and when you have a finding to share. Tell the user what you are checking and why, or what you found and what comes next. Omit private reasoning and the final answer.",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{"message": map[string]any{"type": "string"}}, "required": []string{"message"}, "additionalProperties": false},
		Call: func(ctx context.Context, raw json.RawMessage) (string, error) {
			var args struct{ Message string }
			if json.Unmarshal(raw, &args) != nil || strings.TrimSpace(args.Message) == "" {
				return "", antigravity.ToolError("Provide a short public progress update.")
			}
			if err := task.commentary(ctx, strings.TrimSpace(args.Message)); err != nil {
				return "", err
			}
			return "Sent", nil
		},
	}
	return append([]antigravity.Tool{report}, tools...)
}

func (task *geminiDisplayTask) commentary(ctx context.Context, text string) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-task.ctx.Done():
		return task.ctx.Err()
	case task.deltas <- geminiDelta{text: text, commentary: true}:
		return nil
	}
}
