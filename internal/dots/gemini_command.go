package dots

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"encoding/json/jsontext"
	"io"
	"strings"

	"github.com/jacobcxdev/cq/internal/antigravity"
)

// A native action is executed by Codex inside the current turn. CQ cannot
// override its sandbox, reviewer, working directory policy or approval rules.
type geminiAction struct {
	id, kind, namespace, name, args string
	recipient                       string
	result                          chan string
}

func (a *geminiAction) item() map[string]any {
	item := map[string]any{"id": "fc_" + rand.Text(), "type": a.kind, "name": a.name, "call_id": a.id, "status": "completed"}
	if a.namespace != "" {
		item["namespace"] = a.namespace
	}
	if a.kind == "custom_tool_call" {
		item["input"] = a.args
	} else {
		item["arguments"] = a.args
	}
	return item
}

// Only the output paired to our fresh call ID can be returned to the agent.
// Ignore other calls, prior turns, instructions and all transcript content.
func (a *geminiAction) output(r io.Reader) (string, bool) {
	var request struct {
		Input []struct {
			Type              string
			ID                string `json:"call_id"`
			Output            json.RawMessage
			Author, Recipient string
			Content           json.RawMessage
		}
	}
	if json.NewDecoder(r).Decode(&request) != nil {
		return "", false
	}
	var text string
	found := false
	for _, v := range request.Input {
		// V2 appends fresh child replies after the matching tool result.
		// Ignore all history, other recipients, and non-text content.
		if found && v.Type == "agent_message" && a.recipient != "" && v.Recipient == a.recipient {
			child, ok := strings.CutPrefix(v.Author, v.Recipient+"/")
			if !ok || child == "" || strings.Contains(child, "/") {
				continue
			}
			var parts []struct{ Type, Text string }
			if json.Unmarshal(v.Content, &parts) == nil {
				for _, part := range parts {
					if part.Type == "input_text" && part.Text != "" {
						text += "\n" + part.Text
					}
				}
			}
			continue
		}
		if v.ID != a.id || v.Type != a.kind+"_output" {
			continue
		}
		if found || len(v.Output) == 0 {
			return "", false
		}
		if v.Output[0] == '"' {
			if json.Unmarshal(v.Output, &text) != nil {
				return "", false
			}
		} else {
			var parts []struct {
				Type string
				Text *string
			}
			if json.Unmarshal(v.Output, &parts) != nil || parts == nil {
				return "", false
			}
			var lines []string
			for _, part := range parts {
				if part.Type == "input_image" {
					lines = append(lines, "[Image omitted from text tool output]")
					continue
				}
				if part.Type != "input_text" || part.Text == nil {
					return "", false
				}
				lines = append(lines, *part.Text)
			}
			text = strings.Join(lines, "\n")
		}
		found = true
	}
	return text, found
}

type geminiNative struct {
	tools  []antigravity.Tool
	offers []geminiOffer
	resume *antigravity.Steer
	steer  <-chan antigravity.Steer
	task   *geminiDisplayTask
}

type geminiOffer struct {
	Type, Name, Description string
	Parameters              json.RawMessage
	Tools                   []geminiOffer
}

func (task *geminiDisplayTask) nativeTools(r io.Reader) (geminiNative, error) {
	var request struct{ Tools []geminiOffer }
	if err := json.NewDecoder(r).Decode(&request); err != nil {
		return geminiNative{}, err
	}
	native := geminiNative{offers: request.Tools, task: task}
	for _, spec := range native.offers {
		if spec.Type == "namespace" {
			switch spec.Name {
			case "multi_agent_v1", "multi_agent_v2", "collaboration":
				for _, child := range spec.Tools {
					native.addTool(spec.Name, child)
				}
			}
			continue
		}
		native.addTool("", spec)
	}
	return native, nil
}

// Keep the exact namespace and schema offered by this turn, including
// native depth, disabled-tool and model restrictions.
func (n *geminiNative) addTool(namespace string, spec geminiOffer) {
	name := spec.Name
	tool := antigravity.Tool{Name: name, Description: spec.Description}
	switch name {
	case "spawn_agent", "send_input", "wait_agent", "close_agent", "resume_agent", "list_agents", "send_message", "followup_task", "interrupt_agent", "list_agent_models":
	case "exec_command", "write_stdin", "shell", "shell_command", "apply_patch":
		if namespace != "" {
			return
		}
	default:
		return
	}
	if name == "apply_patch" {
		if spec.Type != "custom" {
			return
		}
		tool.Description = "Apply edits through Codex. Use the complete plain-text patch, e.g. *** Begin Patch\n*** Update File: path\n@@\n-old\n+new\n*** End Patch. For new files use *** Add File: path and + lines."
		tool.InputSchema = map[string]any{"type": "object", "properties": map[string]any{"patch": map[string]string{"type": "string"}}, "required": []string{"patch"}, "additionalProperties": false}
	} else if spec.Type != "function" || len(spec.Parameters) > 64<<10 || json.Unmarshal(spec.Parameters, &tool.InputSchema) != nil || tool.InputSchema["type"] != "object" {
		return
	}
	task := n.task
	tool.Call = func(ctx context.Context, raw json.RawMessage) (string, error) {
		return task.callNative(ctx, namespace, name, raw)
	}
	n.tools = append(n.tools, tool)
}

func (task *geminiDisplayTask) callNative(ctx context.Context, namespace, name string, raw json.RawMessage) (string, error) {
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if len(raw) == 0 || raw[0] != '{' || !jsontext.Value(raw).IsValid() {
		return "", antigravity.ToolError("Invalid Codex tool arguments.")
	}
	if name == "spawn_agent" && (namespace == "" || namespace == "multi_agent_v1" || namespace == "multi_agent_v2" || namespace == "collaboration") {
		args := cloudHarnessObject(raw)
		if taskText := cloudHarnessString(args, "task"); taskText != "" && len(args["message"]) == 0 {
			args["message"] = args["task"]
			delete(args, "task")
		}
		// Delegate the assignment only. Never copy history across providers.
		if namespace == "collaboration" {
			delete(args, "fork_context")
			if len(args["fork_turns"]) == 0 || cloudHarnessString(args, "model") == geminiAstra {
				args["fork_turns"] = cloudHarnessRaw("none")
			}
		} else if cloudHarnessString(args, "model") == geminiAstra {
			args["fork_context"] = cloudHarnessRaw(false)
		}
		raw = cloudHarnessRaw(args)
	}
	a := &geminiAction{id: "call_" + rand.Text(), kind: "function_call", namespace: namespace, name: name, args: string(raw), result: make(chan string, 1)}
	if namespace == "" && name == "apply_patch" {
		var args struct{ Patch string }
		if json.Unmarshal(raw, &args) != nil || strings.TrimSpace(args.Patch) == "" {
			return "", antigravity.ToolError("Provide a patch string.")
		}
		a.kind, a.args = "custom_tool_call", args.Patch
	}
	select {
	case task.actions <- a:
	case <-ctx.Done():
		return "", ctx.Err()
	}
	select {
	case output := <-a.result:
		return output, nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}
