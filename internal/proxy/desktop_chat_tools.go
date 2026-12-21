package proxy

import (
	"bytes"
	"encoding/json/jsontext"
	json "encoding/json/v2"

	"github.com/jacobcxdev/cq/internal/delegation"
)

// Desktop can offer chat tools directly or return them in a client search
// result. Touch only descriptions, never function arguments or quoted text.
func describeChatTools(raw []byte) ([]byte, bool) {
	if !bytes.Contains(raw, []byte("codex_app")) {
		return raw, false
	}
	var groups []jsontext.Value
	if json.Unmarshal(raw, &groups) != nil {
		return raw, false
	}
	changed := false
	for i, group := range groups {
		var def map[string]jsontext.Value
		var namespace string
		if json.Unmarshal(group, &def) != nil || string(def["type"]) != `"namespace"` ||
			json.Unmarshal(def["name"], &namespace) != nil || (namespace != "codex_app" && namespace != "mcp__codex_app") {
			continue
		}
		var tools []jsontext.Value
		if json.Unmarshal(def["tools"], &tools) != nil {
			continue
		}
		edited := false
		for j, tool := range tools {
			var fields map[string]jsontext.Value
			var name, original string
			if json.Unmarshal(tool, &fields) != nil || string(fields["type"]) != `"function"` ||
				json.Unmarshal(fields["name"], &name) != nil || (fields["description"] != nil && json.Unmarshal(fields["description"], &original) != nil) {
				continue
			}
			if desc := delegation.Describe(namespace, name, original); desc != original {
				fields["description"], _ = json.Marshal(desc)
				tools[j], _ = json.Marshal(fields, json.Deterministic(true))
				edited = true
			}
		}
		if edited {
			def["tools"], _ = json.Marshal(tools)
			groups[i], _ = json.Marshal(def, json.Deterministic(true))
			changed = true
		}
	}
	if !changed {
		return raw, false
	}
	updated, err := json.Marshal(groups)
	if err != nil {
		return raw, false
	}
	return updated, true
}

func describeChatSearch(item jsontext.Value) (jsontext.Value, bool) {
	if !bytes.Contains(item, []byte("tool_search_output")) {
		return item, false
	}
	var result map[string]jsontext.Value
	if json.Unmarshal(item, &result) != nil || string(result["type"]) != `"tool_search_output"` ||
		string(result["execution"]) != `"client"` || string(result["status"]) != `"completed"` {
		return item, false
	}
	if tools, changed := describeChatTools(result["tools"]); changed {
		result["tools"] = tools
		if updated, err := json.Marshal(result, json.Deterministic(true)); err == nil {
			return updated, true
		}
	}
	return item, false
}
