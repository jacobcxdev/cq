package codexdesktop

import (
	"encoding/json"
	jsonv2 "encoding/json/v2"

	"github.com/jacobcxdev/cq/internal/delegation"
)

// Convert only retained standalone Desktop deliveries before provider
// selection. The original turn and clientUserMessageId then produce a
// reconcilable userMessage. Never submit a second turn or copy permissions
// from another chat. Ordinary tool results retain their native role.
func desktopDelegationInput(params cloudMessage) bool {
	// Older Desktop clients omitted kind. An explicit kind must match.
	tool := struct {
		Kind      string `json:"kind"`
		Namespace string `json:"namespace"`
		Name      string `json:"name"`
		Output    string `json:"output"`
		Retain    bool   `json:"retain"`
	}{Kind: "delegation"}
	var input []json.RawMessage
	if raw := params["toolOutput"]; len(raw) == 0 || jsonv2.Unmarshal(raw, &tool, jsonv2.RejectUnknownMembers(true)) != nil ||
		tool.Kind != "delegation" || !tool.Retain || !delegation.Valid(tool.Namespace, tool.Name, tool.Output) ||
		json.Unmarshal(params["input"], &input) != nil || input == nil || len(input) != 0 {
		return false
	}
	params["input"] = cloudHarnessRaw([]map[string]string{{"type": "text", "text": tool.Output}})
	delete(params, "toolOutput")
	return true
}
