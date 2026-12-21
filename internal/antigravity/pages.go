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
	pages  map[string]resultPage
}

type resultPage struct {
	text   string
	images []Image
}

func (p resultPage) content() []fields {
	var blocks []fields
	if p.text != "" || len(p.images) == 0 {
		blocks = append(blocks, fields{"type": "text", "text": p.text})
	}
	for _, image := range p.images {
		blocks = append(blocks, fields{"type": "image", "data": image.Data, "mimeType": image.MIMEType})
	}
	return blocks
}

func (s *toolServer) readResultTool() Tool {
	return Tool{
		Name:        ReadToolResult,
		Description: "Read more of an earlier tool result with the original tool name and cursor from its continuation. Never repeat the original action to get more output.",
		InputSchema: fields{"type": "object", "properties": fields{"tool": fields{"type": "string"}, "cursor": fields{"type": "string"}}, "required": []string{"tool", "cursor"}, "additionalProperties": false},
		Call: func(ctx context.Context, raw json.RawMessage) (string, error) {
			var args map[string]string
			if len(raw) > 1024 || !jsontext.Value(raw).IsValid() || json.Unmarshal(raw, &args) != nil || len(args) != 2 {
				return "", ToolError("Provide the original tool and cursor.")
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			for _, result := range s.pages {
				if page, ok := result.pages[args["cursor"]]; ok && result.tool == args["tool"] {
					if result.failed {
						return "", ToolError(page.text)
					}
					if len(page.images) > 0 && !AttachToolImages(ctx, page.images) {
						return "", ToolError("Cannot deliver images from this page.")
					}
					return page.text, nil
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
	// Reserve the exact envelope and continuation hint before packing whole
	// MCP image blocks. Never expose image bytes as text or split a block.
	result["content"] = []fields{{"type": "text", "text": hint()}}
	envelope, _ := json.Marshal(out)
	budget := toolWireLimit - len(envelope)
	type attachment struct {
		image Image
		size  int
	}
	var pending []attachment
	var terminal []Image
	omitted := false
	for i, block := range images {
		image := Image{Data: block["data"].(string), MIMEType: block["mimeType"].(string)}
		data, _ := json.Marshal(block)
		size := len(data) + 1 // separator following the text block
		if size > budget {
			// The last image can occupy an entire page without a hint.
			if i == len(images)-1 && len(data) < toolWireLimit {
				result["content"] = []fields{block}
				if wire, _ := json.Marshal(out); len(wire) <= toolWireLimit {
					terminal = []Image{image}
					continue
				}
			}
			omitted = true
			continue
		}
		pending = append(pending, attachment{image, size})
	}
	if omitted {
		text = imagesOmitted + text
	}
	record := resultPages{tool: tool, failed: result["isError"].(bool), pages: make(map[string]resultPage)}
	key := ""
	for {
		var page resultPage
		free := budget
		if key != "" {
			// Reserve the largest permitted continuation ID before packing
			// images and text together. Larger indivisible images go alone.
			free = pageBudget
			if len(pending) > 0 {
				free = max(free, pending[0].size)
			}
		}
		for len(pending) > 0 && pending[0].size <= free {
			page.images = append(page.images, pending[0].image)
			free -= pending[0].size
			pending = pending[1:]
		}
		n := pagePrefix(text, free)
		page.text, text = text[:n], text[n:]
		more := text != "" || len(pending) != 0
		if more || len(terminal) > 0 {
			cursor = rand.Text()
			page.text += hint()
			if !more {
				record.pages[cursor] = resultPage{images: terminal}
			}
		} else {
			page.text = strings.Clone(page.text)
		}
		if key == "" {
			result["content"] = page.content()
		} else {
			record.pages[key] = page
		}
		if !more {
			break
		}
		key = cursor
	}
	if len(record.pages) == 0 {
		return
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
