package proxy

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
)

const foreignCompactionNotice = "Earlier conversation history was compacted by another provider and is unreadable here. Continuing from the remaining readable messages."

// stripForeignEncryptedHistory removes foreign provider state while retaining
// readable messages, calls, results and summaries. An opaque annotation never
// substitutes for a missing payload.
//
// Items recognised by isKnownOpaque (owned by the target provider) and CQ's own
// cq_compaction_v1: compaction items are preserved unchanged. If stripping would
// leave no readable non-trigger items, body is returned unchanged so downstream
// validation still rejects an opaque-only request.
func stripForeignEncryptedHistory(body []byte, isKnownOpaque func(string) bool) ([]byte, bool, error) {
	if !bytes.Contains(body, []byte("encrypted_content")) && !bytes.Contains(body, []byte("compaction")) && !bytes.Contains(body, []byte(`\u`)) {
		return body, false, nil
	}
	fields, err := cqCompactionObjectFields(body)
	if err != nil {
		return body, false, nil
	}
	var inputField cqCompactionJSONField
	inputCount := 0
	for _, field := range fields {
		if codexJSONNameEqual(field.name, "input") {
			inputCount++
			inputField = field
		}
	}
	if inputCount != 1 || !bytes.HasPrefix(bytes.TrimSpace(inputField.value), []byte{'['}) {
		return body, false, nil
	}
	var input []json.RawMessage
	if json.Unmarshal(inputField.value, &input) != nil {
		return body, false, nil
	}

	out := make([]json.RawMessage, 0, len(input))
	changed := false
	insertedNotice := false
	readableItems := 0

	for _, raw := range input {
		var item map[string]json.RawMessage
		if json.Unmarshal(raw, &item) != nil || item == nil {
			out = append(out, raw)
			readableItems++
			continue
		}
		var kind string
		if kindRaw, ok := codexJSONRawField(item, "type"); ok {
			_ = json.Unmarshal(kindRaw, &kind)
		}
		var encrypted string
		if encRaw, ok := codexJSONRawField(item, "encrypted_content"); ok {
			_ = json.Unmarshal(encRaw, &encrypted)
		}

		switch kind {
		case "compaction":
			if encrypted == "" || strings.HasPrefix(encrypted, zaiCompactionPrefix) || (isKnownOpaque != nil && isKnownOpaque(encrypted)) {
				out = append(out, raw)
				continue
			}
			changed = true
			if !insertedNotice {
				notice, err := json.Marshal(map[string]any{
					"type": "message",
					"role": "assistant",
					"content": []map[string]string{
						{"type": "output_text", "text": foreignCompactionNotice},
					},
				})
				if err != nil {
					return nil, false, err
				}
				out = append(out, notice)
				insertedNotice = true
			}
			continue

		case "reasoning", "message", "agent_message", "function_call", "custom_tool_call", "function_call_output", "custom_tool_call_output":
			if encrypted == "" || (isKnownOpaque != nil && isKnownOpaque(encrypted)) {
				out = append(out, raw)
				if kind != "reasoning" || encrypted == "" && hasReadableReasoningContent(item) {
					readableItems++
				}
				continue
			}
			if kind != "reasoning" && !readableAnnotatedPayload(kind, item) {
				return nil, false, errors.New("cannot transfer incomplete encrypted history")
			}
			changed = true
			for key := range item {
				if codexJSONNameEqual(key, "encrypted_content") ||
					codexJSONNameEqual(key, "id") ||
					(kind == "reasoning" && codexJSONNameEqual(key, "status")) ||
					codexJSONNameEqual(key, "internal_chat_message_metadata_passthrough") {
					delete(item, key)
				}
			}
			if kind == "reasoning" && !hasReadableReasoningContent(item) {
				continue
			}
			encoded, err := json.Marshal(item)
			if err != nil {
				return nil, false, err
			}
			out = append(out, encoded)
			readableItems++
			continue

		default:
			out = append(out, raw)
			if kind != "compaction_trigger" && kind != "item_reference" {
				readableItems++
			}
		}
	}

	if !changed || readableItems == 0 {
		return body, false, nil
	}
	updated, err := json.Marshal(out)
	if err != nil {
		return nil, false, err
	}
	start := inputField.end - len(inputField.value)
	restored := make([]byte, 0, len(body)-len(inputField.value)+len(updated))
	restored = append(restored, body[:start]...)
	restored = append(restored, updated...)
	return append(restored, body[inputField.end:]...), true, nil
}

// Check only the portable payload. Preserve the original structure, including
// call_id and typed results, for the destination adapter's own validation.
func readableAnnotatedPayload(kind string, item map[string]json.RawMessage) bool {
	text := func(field string) bool {
		var value string
		return json.Unmarshal(item[field], &value) == nil && strings.TrimSpace(value) != ""
	}
	for _, key := range []string{"encrypted_arguments", "encrypted_function_args"} {
		if value := item[key]; len(value) != 0 && string(value) != "null" && string(value) != "[]" {
			return false
		}
	}
	field := "content"
	switch kind {
	case "function_call":
		return text("call_id") && text("name") && text("arguments")
	case "custom_tool_call":
		return text("call_id") && text("name") && text("input")
	case "function_call_output", "custom_tool_call_output":
		if !text("call_id") {
			return false
		}
		field = "output"
	case "message", "agent_message":
	default:
		return false
	}
	if text(field) {
		return true
	}
	var parts []struct {
		Type      string          `json:"type"`
		Text      string          `json:"text"`
		Image     string          `json:"image_url"`
		Encrypted json.RawMessage `json:"encrypted_content"`
	}
	if json.Unmarshal(item[field], &parts) != nil || len(parts) == 0 {
		return false
	}
	readable := false
	for _, part := range parts {
		if len(part.Encrypted) != 0 {
			return false
		}
		switch part.Type {
		case "input_text", "output_text":
			readable = readable || strings.TrimSpace(part.Text) != ""
		case "input_image":
			readable = readable || part.Image != ""
		default:
			return false
		}
	}
	return readable
}

func hasReadableReasoningContent(item map[string]json.RawMessage) bool {
	for _, field := range []string{"summary", "content"} {
		raw, ok := codexJSONRawField(item, field)
		if !ok {
			continue
		}
		var parts []json.RawMessage
		if json.Unmarshal(raw, &parts) == nil && len(parts) > 0 {
			return true
		}
	}
	return false
}
