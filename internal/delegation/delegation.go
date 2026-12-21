// Package delegation recognises the standalone envelopes that Codex Desktop
// delivers between chats. Recognition confers no authority on their contents.
package delegation

import (
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"regexp"
	"strings"
)

// Desktop escapes the task text. A versioned task can instead carry its
// orbit inside input. Preserve the original bytes, including entities.
var envelope = regexp.MustCompile(`^<codex_delegation>\s*<source_thread_id>[^<>\s]+</source_thread_id>\s*(?:<source_orbit_id>[^<>\s]+</source_orbit_id>\s*)?<input>\s*[^<\s][^<]*</input>\s*</codex_delegation>$`)
var orbitEnvelope = regexp.MustCompile(`^<codex_delegation>\s*<source_thread_id>[^<>\s]+</source_thread_id>\s*<input>\s*<codex_delegation_content version="1">\s*<source_orbit_id>[^<>\s]+</source_orbit_id>\s*<task>\s*[^<\s][^<]*</task>\s*</codex_delegation_content>\s*</input>\s*</codex_delegation>$`)

// Valid requires both the native delivery operation and a complete envelope.
// Never use the envelope alone to reclassify user text or a tool result.
func Valid(namespace, name, output string) bool {
	switch namespace {
	case "codex_app":
		if name != "send_message_to_thread" && name != "create_thread" && name != "handoff_thread" {
			return false
		}
	case "cloud_threads":
		if name != "send_message" {
			return false
		}
	default:
		return false
	}
	s := strings.TrimSpace(output)
	return envelope.MatchString(s) || orbitEnvelope.MatchString(s)
}

// Output recognises saved Responses items. A result paired with an actual
// tool call stays with that call, regardless of its name or contents.
func Output(raw json.RawMessage) (string, bool) {
	var item struct {
		Type      string `json:"type"`
		Namespace string `json:"namespace"`
		Name      string `json:"name"`
		Output    string `json:"output"`
		CallID    string `json:"call_id"`
		Status    string `json:"status"`
		ID        string `json:"id"`
		// Native rollout bookkeeping is not part of the task.
		Metadata *struct {
			TurnID  string  `json:"turn_id"`
			Created float64 `json:"create_time"`
		} `json:"internal_chat_message_metadata_passthrough"`
	}
	if jsonv2.Unmarshal(raw, &item, jsonv2.RejectUnknownMembers(true)) != nil || item.Type != "function_call_output" || item.CallID != "" ||
		(item.Status != "" && item.Status != "completed") ||
		!Valid(item.Namespace, item.Name, item.Output) {
		return "", false
	}
	return item.Output, true
}
