package antigravity

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"encoding/json/jsontext"
	"strings"
	"unicode/utf8"
)

// ReadToolResult is the bridge's read-only continuation tool. It never
// invokes an operation or reads data from outside the current tool server.
const ReadToolResult = "read_tool_result"

const (
	toolWireLimit = 8000
	// Continuations can use a different JSON-RPC ID. Allow for 256 bytes
	// escaped sixfold, the envelope, and the longest tool name in the hint.
	pageBudget    = 5800
	imagesOmitted = "[Images omitted to fit the tool response limit]\n"
)

// Keep a bounded set of already authorised results in this turn only.
// Cursors are stable across retries, even when the original tool mutated state.
type resultPages struct {
	tool   string
	failed bool
	pages  map[string]string
}

func (s *toolServer) readResultTool() Tool {
	return Tool{
		Name:        ReadToolResult,
		Description: "Read more of an earlier tool result with the original tool name and cursor from its continuation. Never repeat the original action to get more output.",
		InputSchema: fields{"type": "object", "properties": fields{"tool": fields{"type": "string"}, "cursor": fields{"type": "string"}}, "required": []string{"tool", "cursor"}, "additionalProperties": false},
		Call: func(_ context.Context, raw json.RawMessage) (string, error) {
			var args map[string]string
			if len(raw) > 1024 || !jsontext.Value(raw).IsValid() || json.Unmarshal(raw, &args) != nil || len(args) != 2 {
				return "", ToolError("Provide the original tool and cursor.")
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			for _, result := range s.pages {
				if text, ok := result.pages[args["cursor"]]; ok && result.tool == args["tool"] {
					if result.failed {
						return "", ToolError(text)
					}
					return text, nil
				}
			}
			return "", ToolError("This cursor is unavailable for that tool in this turn.")
		},
	}
}

// pageResult runs after the original tool's error, image and size checks.
func (s *toolServer) pageResult(tool string, out fields) {
	result := out["result"].(fields)
	images := result["content"].([]fields)
	text, ok := images[0]["text"].(string)
	if ok {
		images = images[1:]
	}
	cursor := rand.Text()
	hint := func() string {
		return "\n\n[More output: read_tool_result {\"tool\":\"" + tool + "\",\"cursor\":\"" + cursor + "\"}]"
	}
	// Keep all images intact alongside the first text page if possible.
	// A single image cannot be split across MCP responses.
	first := fields{"type": "text", "text": hint()}
	result["content"] = append([]fields{first}, images...)
	envelope, _ := json.Marshal(out)
	budget := toolWireLimit - len(envelope)
	if budget < 0 || text == "" {
		result["content"] = []fields{first}
		text = imagesOmitted + text
		budget = pageBudget
	}
	n := pagePrefix(text, budget)
	first["text"] = text[:n]
	if n == len(text) {
		return
	}
	first["text"] = text[:n] + hint()
	remaining := text[n:]
	record := resultPages{tool: tool, failed: result["isError"].(bool), pages: make(map[string]string)}
	for remaining != "" {
		key := cursor
		n := pagePrefix(remaining, pageBudget)
		part := remaining[:n]
		remaining = remaining[n:]
		if remaining != "" {
			cursor = rand.Text()
			part += hint()
		} else {
			// Do not retain the full original result behind the final slice.
			part = strings.Clone(part)
		}
		record.pages[key] = part
	}
	s.mu.Lock()
	s.pages[s.nextPageSlot] = record
	s.nextPageSlot = (s.nextPageSlot + 1) % len(s.pages)
	s.mu.Unlock()
}

// Match encoding/json's escaping without cutting a rune or an escape.
func pagePrefix(text string, budget int) int {
	for pos, r := range text {
		switch r {
		case '\\', '"', '\b', '\f', '\n', '\r', '\t':
			budget -= 2
		case '<', '>', '&', '\u2028', '\u2029', utf8.RuneError:
			budget -= 6
		default:
			if r < 0x20 {
				budget -= 6
			} else {
				budget -= utf8.RuneLen(r)
			}
		}
		if budget < 0 {
			return pos
		}
	}
	return len(text)
}
