package proxy

import (
	"bytes"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"regexp"
	"slices"
	"strings"
)

const (
	geminiOwner          = "Antigravity owns this turn."
	geminiModelSwitch    = "<model_switch>\nThe user was previously using a different model. Please continue the conversation according to the following instructions:\n\n" + geminiOwner + "\n</model_switch>"
	geminiDiscoveryQuery = "spawn_agent send_input wait_agent resume_agent close_agent list_agents send_message followup_task interrupt_agent send_message_to_thread"
)

var geminiDiscoveryID = regexp.MustCompile(`^call_(cq_discovery_)?[A-Z2-7]{26}$`)

// Native history survives a provider change. Only CQ's exact model-switch
// wrapper or a dedicated discovery ID is distinctive on its own. The old
// standalone instruction and unprefixed search pair need each other.
func stripGeminiHistoryWrappers(body []byte) ([]byte, bool) {
	if !bytes.Contains(body, []byte(geminiOwner)) && !bytes.Contains(body, []byte(geminiDiscoveryQuery)) {
		return body, false
	}
	fields, err := cqCompactionObjectFields(body)
	if err != nil {
		return body, false
	}
	var field cqCompactionJSONField
	var model string
	for _, f := range fields {
		switch {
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
	var input []jsontext.Value
	if model == "" || strings.HasPrefix(model, "cq-agy-") || json.Unmarshal(field.value, &input) != nil || len(input) < 2 {
		return body, false
	}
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
		return body, false
	}
	for _, i := range initial {
		input[i] = nil
	}
	for _, i := range legacy {
		input[i], input[i+1] = nil, nil
	}
	input = slices.DeleteFunc(input, func(v jsontext.Value) bool { return v == nil })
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
