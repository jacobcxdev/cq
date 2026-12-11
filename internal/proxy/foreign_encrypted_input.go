package proxy

import (
	"bytes"
	"encoding/json"
	"strings"
)

const foreignCompactionNotice = "Earlier conversation history was compacted by another provider and is unreadable here. Continuing from the remaining readable messages."

// stripForeignEncryptedHistory removes unreadable provider-encrypted compaction
// and reasoning items from top-level input so a conversation can continue on
// another provider using its remaining readable history.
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

		case "reasoning":
			if encrypted == "" || (isKnownOpaque != nil && isKnownOpaque(encrypted)) {
				out = append(out, raw)
				if encrypted == "" && hasReadableReasoningContent(item) {
					readableItems++
				}
				continue
			}
			changed = true
			for key := range item {
				if codexJSONNameEqual(key, "encrypted_content") ||
					codexJSONNameEqual(key, "id") ||
					codexJSONNameEqual(key, "status") ||
					codexJSONNameEqual(key, "internal_chat_message_metadata_passthrough") {
					delete(item, key)
				}
			}
			if !hasReadableReasoningContent(item) {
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
