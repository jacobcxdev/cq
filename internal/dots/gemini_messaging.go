package dots

import "encoding/json"

// Desktop can defer its mailbox to tool_search. A Gemini turn has no native
// tool_search, so ask Codex to include that one registered tool up front.
// Only Codex's resulting offer enables a call. Preserve other registrations.
func geminiMailboxTools(raw json.RawMessage) json.RawMessage {
	var groups []cloudMessage
	if json.Unmarshal(raw, &groups) != nil {
		return raw
	}
	for _, group := range groups {
		if cloudHarnessString(group, "type") != "namespace" || cloudHarnessString(group, "name") != "codex_app" {
			continue
		}
		var tools []cloudMessage
		if json.Unmarshal(group["tools"], &tools) != nil {
			continue
		}
		for _, tool := range tools {
			if cloudHarnessString(tool, "type") == "function" && cloudHarnessString(tool, "name") == "send_message_to_thread" && string(tool["deferLoading"]) == "true" {
				delete(tool, "deferLoading")
				group["tools"] = cloudHarnessRaw(tools)
				return cloudHarnessRaw(groups)
			}
		}
	}
	return raw
}
