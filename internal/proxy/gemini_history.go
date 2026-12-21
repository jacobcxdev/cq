package proxy

import (
	"bytes"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"github.com/jacobcxdev/cq/internal/delegation"
)

const (
	geminiOwner          = "Antigravity owns this turn."
	geminiModelSwitch    = "<model_switch>\nThe user was previously using a different model. Please continue the conversation according to the following instructions:\n\n" + geminiOwner + "\n</model_switch>"
	geminiDiscoveryQuery = "spawn_agent send_input wait_agent resume_agent close_agent list_agents send_message followup_task interrupt_agent send_message_to_thread"
)

var geminiDiscoveryID = regexp.MustCompile(`^call_(cq_discovery_)?[A-Z2-7]{26}$`)

func normaliseDesktopHistory(header http.Header, body []byte) ([]byte, bool) {
	wrappers := bytes.Contains(body, []byte(geminiOwner)) || bytes.Contains(body, []byte(geminiDiscoveryQuery))
	deliveries := bytes.Contains(body, []byte("codex_delegation"))
	chat := bytes.Contains(body, []byte("codex_app")) && (bytes.Contains(body, []byte("read_thread")) || bytes.Contains(body, []byte("send_message_to_thread")))
	if !wrappers && !deliveries && !chat {
		return body, false
	}
	fields, err := cqCompactionObjectFields(body)
	if err != nil {
		return body, false
	}
	var field, tools cqCompactionJSONField
	var clientMetadata []byte
	var model string
	for _, f := range fields {
		switch {
		case f.name == "client_metadata":
			clientMetadata = f.value
		case chat && codexJSONNameEqual(f.name, "tools"):
			if tools.value != nil || f.name != "tools" {
				return body, false
			}
			tools = f
		case codexJSONNameEqual(f.name, "input"):
			if field.value != nil || f.name != "input" {
				return body, false
			}
			field = f
		case codexJSONNameEqual(f.name, "model"):
			if model != "" || f.name != "model" || json.Unmarshal(f.value, &model) != nil || model == "" {
				return body, false
			}
		}
	}
	described := false
	if chat {
		if updated, edited := describeChatTools(tools.value); edited {
			prefix := body[:tools.end-len(tools.value)]
			body = bytes.Join([][]byte{prefix, updated, body[tools.end:]}, nil)
			if tools.end < field.end {
				field.end += len(updated) - len(tools.value)
			}
			described = true
		}
	}
	if !wrappers && !deliveries && !bytes.Contains(field.value, []byte("tool_search_output")) {
		return body, described
	}
	var input []jsontext.Value
	if json.Unmarshal(field.value, &input) != nil {
		return body, described
	}
	changed := false
	if wrappers && model != "" && !strings.HasPrefix(model, "cq-agy-") && stripGeminiHistoryWrappers(input) {
		input = slices.DeleteFunc(input, func(v jsontext.Value) bool { return v == nil })
		changed = true
	}
	if deliveries {
		boundary := newChildAssignment(header, clientMetadata, input)
		// Desktop records incoming assignments as standalone tool outputs.
		// Keep their original position and source attribution on every replay.
		for i, raw := range input {
			if !bytes.Contains(raw, []byte("codex_delegation")) {
				continue
			}
			text, ok := delegation.Output([]byte(raw))
			if !ok {
				continue
			}
			if i < boundary {
				input[i] = nil
				changed = true
				continue
			}
			var item struct {
				Type    string                   `json:"type"`
				ID      string                   `json:"id,omitempty"`
				Role    string                   `json:"role"`
				Content []openaiInputContentPart `json:"content"`
			}
			if json.Unmarshal(raw, &item) != nil {
				continue
			}
			item.Type, item.Role = "message", "user"
			item.Content = []openaiInputContentPart{{Type: "input_text", Text: text}}
			input[i], _ = json.Marshal(item)
			changed = true
		}
		if boundary > 0 {
			input = slices.DeleteFunc(input, func(v jsontext.Value) bool { return v == nil })
		}
	}
	if chat {
		for i, item := range input {
			if updated, edited := describeChatSearch(item); edited {
				input[i] = updated
				changed = true
			}
		}
	}
	if !changed {
		return body, described
	}
	// Leave the original envelope and every retained input item byte-exact.
	result := make([]byte, 0, len(body))
	result = append(result, body[:field.end-len(field.value)]...)
	result = append(result, '[')
	for i, raw := range input {
		if i > 0 {
			result = append(result, ',')
		}
		result = append(result, raw...)
	}
	result = append(result, ']')
	return append(result, body[field.end:]...), true
}

// Native history survives a provider change. Only CQ's exact model-switch
// wrapper or a dedicated discovery ID is distinctive on its own. The old
// standalone instruction and unprefixed search pair need each other.
func stripGeminiHistoryWrappers(input []jsontext.Value) bool {
	var initial, legacy []int
	removed := false
	for i := 0; i < len(input)-1; i++ {
		if bytes.Contains(input[i], []byte(geminiOwner)) {
			switch geminiDeveloperInstruction(input[i]) {
			case geminiModelSwitch:
				input[i] = nil
				removed = true
			case geminiOwner:
				initial = append(initial, i)
			}
		} else if i+2 < len(input) && bytes.Contains(input[i], []byte(geminiDiscoveryQuery)) {
			id := geminiDiscoveryCall(input[i], input[i+1])
			if id == "" {
				continue
			}
			if strings.HasPrefix(id, "call_cq_discovery_") {
				input[i], input[i+1] = nil, nil
				removed = true
			} else {
				legacy = append(legacy, i)
			}
			i++
		}
	}
	if !removed && (len(initial) == 0 || len(legacy) == 0) {
		return false
	}
	for _, i := range initial {
		input[i] = nil
	}
	for _, i := range legacy {
		input[i], input[i+1] = nil, nil
	}
	return true
}

func geminiDeveloperInstruction(raw jsontext.Value) string {
	var m struct {
		Type     string         `json:"type"`
		Role     string         `json:"role"`
		ID       string         `json:"id"`
		Metadata jsontext.Value `json:"internal_chat_message_metadata_passthrough"`
		Content  []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if json.Unmarshal(raw, &m, json.RejectUnknownMembers(true)) != nil || m.Type != "message" || m.Role != "developer" || len(m.Content) != 1 || m.Content[0].Type != "input_text" {
		return ""
	}
	return m.Content[0].Text
}

func geminiDiscoveryCall(first, second jsontext.Value) string {
	type item struct {
		Type      string         `json:"type"`
		CallID    string         `json:"call_id"`
		ID        string         `json:"id"`
		Execution string         `json:"execution"`
		Status    string         `json:"status"`
		Metadata  jsontext.Value `json:"internal_chat_message_metadata_passthrough"`
	}
	var call struct {
		item
		Arguments struct {
			Limit int    `json:"limit"`
			Query string `json:"query"`
		} `json:"arguments"`
	}
	var output struct {
		item
		Tools jsontext.Value `json:"tools"`
	}
	strict := json.RejectUnknownMembers(true)
	if json.Unmarshal(first, &call, strict) != nil || call.Type != "tool_search_call" || call.Status != "completed" || call.Execution != "client" ||
		call.Arguments.Query != geminiDiscoveryQuery || call.Arguments.Limit != 20 || !geminiDiscoveryID.MatchString(call.CallID) ||
		json.Unmarshal(second, &output, strict) != nil || output.Type != "tool_search_output" || output.Status != "completed" || output.Execution != "client" ||
		output.CallID != call.CallID || output.Tools.Kind() != '[' {
		return ""
	}
	return call.CallID
}

// Codex can retain standalone deliveries from the parent even when the child
// starts with no inherited turns. Exclude only those preceding its first task.
// A WebSocket's per-frame metadata takes precedence over its upgrade header.
func newChildAssignment(header http.Header, client []byte, input []jsontext.Value) int {
	raw := []byte(header.Get(codexTurnMetadataKey))
	if len(client) != 0 {
		var fields map[string]jsontext.Value
		if json.Unmarshal(client, &fields) != nil {
			return 0
		}
		if field, ok := fields[codexTurnMetadataKey]; ok {
			raw = field
			if len(raw) > 0 && raw[0] == '"' {
				var value string
				if json.Unmarshal(raw, &value) != nil {
					return 0
				}
				raw = []byte(value)
			}
		}
	}
	var meta struct {
		Kind    string `json:"subagent_kind"`
		Initial string `json:"history_initialization"`
		Parent  string `json:"parent_thread_id"`
		Thread  string `json:"thread_id"`
	}
	if len(raw) == 0 || len(raw) > codexTurnMetadataMaxBytes || json.Unmarshal(raw, &meta) != nil ||
		meta.Kind != "thread_spawn" || meta.Initial != "new" || meta.Parent == "" || meta.Thread == "" || meta.Thread == meta.Parent {
		return 0
	}
	if parent := header.Get("X-Codex-Parent-Thread-Id"); parent != "" && parent != meta.Parent {
		return 0
	}
	if thread := header.Get("Thread-Id"); thread != "" && thread != meta.Thread {
		return 0
	}
	for i, raw := range input {
		if !bytes.Contains(raw, []byte("agent_message")) {
			continue
		}
		var msg struct {
			Type      string `json:"type"`
			Author    string `json:"author"`
			Recipient string `json:"recipient"`
			Content   []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		}
		if json.Unmarshal(raw, &msg) != nil || msg.Type != "agent_message" {
			continue
		}
		if msg.Author != "" && strings.HasPrefix(msg.Recipient, msg.Author+"/") && len(msg.Content) > 0 &&
			msg.Content[0].Type == "input_text" && strings.HasPrefix(msg.Content[0].Text, "Message Type: NEW_TASK\nTask name: "+msg.Recipient+"\nSender: "+msg.Author+"\nPayload:\n") {
			return i
		}
		break
	}
	return 0
}
