package codexdesktop

import (
	"context"
	"encoding/json"
	"strings"
	"time"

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
	task.notePublicText()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-task.ctx.Done():
		return task.ctx.Err()
	case task.deltas <- geminiDelta{text: text, commentary: true}:
		return nil
	}
}

func (task *geminiDisplayTask) notePublicText() {
	task.progressMu.Lock()
	defer task.progressMu.Unlock()
	task.lastPublic = time.Now()
}

// The hook and the public stream can run concurrently. Use the existing
// one-minute update cadence only for fallback captions. Real messages are
// never delayed, and no timer or reminder runs in the agent session.
func (task *geminiDisplayTask) showCaption(text string) bool {
	task.progressMu.Lock()
	defer task.progressMu.Unlock()
	now := time.Now()
	if now.Sub(task.lastPublic) < time.Minute || text == task.lastCaption {
		return false
	}
	task.lastPublic, task.lastCaption = now, text
	return true
}
