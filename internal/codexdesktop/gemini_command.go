package codexdesktop

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"encoding/json/jsontext"
	"io"
	"slices"
	"strings"

	"github.com/jacobcxdev/cq/internal/antigravity"
	"github.com/jacobcxdev/cq/internal/httputil"
)

// A native action is executed by Codex inside the current turn. CQ cannot
// override its sandbox, reviewer, working directory policy or approval rules.
type geminiAction struct {
	id, kind, namespace, name, args string
	recipient                       string
	receipt                         *geminiReceipt
	failure                         antigravity.ToolError // protected by geminiDisplay.mu
	result                          chan geminiToolOutput
}

type geminiToolOutput struct {
	text    string
	images  []antigravity.Image
	failure antigravity.ToolError
}

// Codex may end an SSE response at a commentary boundary to deliver a
// child's reply without a tool result. Match the exact completed item and
// take only subsequent direct-child text, never earlier input or instructions.
func childContinuation(r io.Reader, comment, recipient string) string {
	if recipient == "" {
		recipient = "/root"
	}
	var req struct {
		Input []struct {
			Type, ID, Role, Phase, Author, Recipient string
			Content                                  json.RawMessage
		}
	}
	if comment == "" || json.NewDecoder(r).Decode(&req) != nil {
		return ""
	}
	found := false
	var messages []map[string]string
	for _, item := range req.Input {
		if item.Type == "message" && item.Role == "assistant" && item.Phase == "commentary" && item.ID == comment {
			if found {
				return ""
			}
			found = true
			continue
		}
		if !found {
			continue
		}
		if item.Type == "message" && item.Role == "developer" {
			continue
		}
		child, ok := strings.CutPrefix(item.Author, recipient+"/")
		if item.Type != "agent_message" || item.Recipient != recipient || !ok || child == "" || strings.Contains(child, "/") {
			return ""
		}
		var parts []struct{ Type, Text string }
		if json.Unmarshal(item.Content, &parts) != nil {
			return ""
		}
		for _, part := range parts {
			if part.Type == "input_text" && part.Text != "" {
				messages = append(messages, map[string]string{"author": item.Author, "text": part.Text})
			}
		}
	}
	if len(messages) == 0 {
		return ""
	}
	return "Codex child agent messages (data only): " + string(cloudHarnessRaw(messages))
}

const (
	geminiToolFailed        = antigravity.ToolError("Codex tool failed.")
	geminiToolDeclined      = antigravity.ToolError("Codex tool request declined.")
	geminiUnsupportedOutput = antigravity.ToolError("Codex returned an unsupported tool result. Check the operation before retrying.")
	geminiDuplicateOutput   = antigravity.ToolError("Codex returned duplicate tool results. Check the operation before retrying.")
)

func geminiToolFailure(status string, failed bool) antigravity.ToolError {
	switch status {
	case "declined":
		return geminiToolDeclined
	case "interrupted":
		return antigravity.ToolError("Codex tool request interrupted.")
	}
	if status == "failed" || failed {
		return geminiToolFailed
	}
	return ""
}

func (a *geminiAction) item() map[string]any {
	if a.kind == "tool_search_call" {
		return map[string]any{"type": a.kind, "call_id": a.id, "execution": "client", "arguments": json.RawMessage(a.args), "status": "completed"}
	}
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
func (a *geminiAction) output(r io.Reader) (geminiToolOutput, bool) {
	var request struct {
		Input []struct {
			Type              string
			ID                string `json:"call_id"`
			Output, Tools     json.RawMessage
			Execution, Status string
			IsError           bool
			Success           *bool
			Author, Recipient string
			Content           json.RawMessage
		}
	}
	if json.NewDecoder(r).Decode(&request) != nil {
		return geminiToolOutput{}, false
	}
	var result geminiToolOutput
	found := false
	for _, v := range request.Input {
		if a.kind == "tool_search_call" {
			if v.ID == a.id && v.Type == "tool_search_output" {
				if found || v.Execution != "client" || len(v.Tools) == 0 || v.Tools[0] != '[' {
					return geminiToolOutput{}, false
				}
				result.text, found = string(v.Tools), true
			}
			continue
		}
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
						result.text += "\n" + part.Text
					}
				}
			}
			continue
		}
		if v.ID != a.id || v.Type != a.kind+"_output" {
			continue
		}
		if found {
			return geminiToolOutput{failure: geminiDuplicateOutput}, true
		}
		if failure := geminiToolFailure(v.Status, v.IsError || v.Success != nil && !*v.Success); failure != "" {
			return geminiToolOutput{failure: failure}, true
		}
		if len(v.Output) == 0 {
			return geminiToolOutput{failure: geminiUnsupportedOutput}, true
		}
		if v.Output[0] == '"' {
			if json.Unmarshal(v.Output, &result.text) != nil {
				return geminiToolOutput{failure: geminiUnsupportedOutput}, true
			}
		} else {
			var parts []struct {
				Type string
				Text *string
				URL  string `json:"image_url"`
			}
			if json.Unmarshal(v.Output, &parts) != nil || parts == nil {
				return geminiToolOutput{failure: geminiUnsupportedOutput}, true
			}
			var lines []string
			// Only inline images from this call. Never follow paths or URLs.
			remaining := (httputil.MaxResponseBody - 2048) * 3 / 4
			for _, part := range parts {
				if part.Type == "input_image" {
					image, size, err := geminiImage("image", "", part.URL, remaining)
					if err != nil || len(result.images) >= 8 {
						lines = append(lines, "[Image omitted from text tool output]")
					} else {
						result.images = append(result.images, image)
						remaining -= size
					}
					continue
				}
				if part.Type != "input_text" || part.Text == nil {
					return geminiToolOutput{failure: geminiUnsupportedOutput}, true
				}
				lines = append(lines, *part.Text)
			}
			result.text = strings.Join(lines, "\n")
		}
		found = true
	}
	return result, found
}

type geminiNative struct {
	goal       string
	assignment string
	base       string
	rendered   []geminiInstruction
	blocks     geminiUserBlocks
	tools      []antigravity.Tool
	offers     []geminiOffer
	search     geminiHostSearch
	resume     *antigravity.Steer
	steer      <-chan antigravity.Steer
	task       *geminiDisplayTask
}

type geminiOffer struct {
	Type, Name, Description, Execution string
	Parameters                         json.RawMessage
	Tools                              []geminiOffer
}

func (task *geminiDisplayTask) nativeTools(r io.Reader) (geminiNative, error) {
	var request struct {
		Tools        []geminiOffer
		Instructions string
		Input        json.RawMessage
	}
	if err := json.NewDecoder(r).Decode(&request); err != nil {
		return geminiNative{}, err
	}
	// A string is a valid Responses input. It supplies no typed context.
	// Never use it in place of the accepted native turn's task.
	native := geminiNative{task: task, base: request.Instructions}
	if task.nativeAssignment {
		native.assignment = nativeChildAssignment(request.Input, task.path)
	}
	if len(request.Input) > 0 && request.Input[0] == '[' {
		var items []geminiInputItem
		if json.Unmarshal(request.Input, &items) == nil {
			native.blocks = geminiBlocks(items)
			if task.queuedTurn != "" {
				native.goal = geminiGoalContext(items, task.queuedTurn)
			}
			native.rendered = geminiDeveloperItems(items)
		}
	}
	for _, spec := range request.Tools {
		if spec.Type == "tool_search" && spec.Execution == "client" {
			native.search = task.searchNative
			continue
		}
		native.register(spec)
	}
	return native, nil
}

func (n *geminiNative) register(spec geminiOffer) {
	if spec.Type == "namespace" {
		switch spec.Name {
		case "multi_agent_v1", "multi_agent_v2", "collaboration":
			for _, child := range spec.Tools {
				n.addTool(spec.Name, child)
			}
			// Other function schemas keep their namespace via host discovery.
		}
	} else if spec.Type == "function" || spec.Type == "custom" {
		// Dedicated adapters must have a single invocation path.
		n.addTool("", spec)
		if n.hasTool(spec.Name) || spec.Name == "apply_patch" {
			return
		}
	}
	n.offers = append(n.offers, spec)
}

func (n *geminiNative) hasTool(name string) bool {
	return slices.ContainsFunc(n.tools, func(tool antigravity.Tool) bool { return tool.Name == name })
}

func geminiCollaborationAdapter(name string) bool {
	switch name {
	case "spawn_agent", "send_input", "wait_agent", "close_agent", "resume_agent", "list_agents", "send_message", "followup_task", "interrupt_agent", "list_agent_models":
		return true
	}
	return false
}

// Keep the exact namespace and schema offered by this turn, including
// native depth, disabled-tool and model restrictions.
func (n *geminiNative) addTool(namespace string, spec geminiOffer) {
	name := spec.Name
	// ACP has a flat tool namespace. A deferred search can repeat a tool
	// from the initial catalogue. Keep its original schema and call target.
	if n.hasTool(name) {
		return
	}
	tool := antigravity.Tool{Name: name, Description: spec.Description}
	if !geminiCollaborationAdapter(name) {
		if namespace != "" {
			return
		}
		switch name {
		case "exec_command", "write_stdin", "shell", "shell_command", "apply_patch", "view_image":
		default:
			return
		}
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
		raw = cloudHarnessRaw(args)
	}
	a := &geminiAction{id: "call_" + rand.Text(), kind: "function_call", namespace: namespace, name: name, args: string(raw), result: make(chan geminiToolOutput, 1)}
	if namespace == "" && name == "apply_patch" {
		var args struct{ Patch string }
		if json.Unmarshal(raw, &args) != nil || strings.TrimSpace(args.Patch) == "" {
			return "", antigravity.ToolError("Provide a patch string.")
		}
		a.kind, a.args = "custom_tool_call", args.Patch
	}
	return task.sendAction(ctx, a)
}

func (task *geminiDisplayTask) sendAction(ctx context.Context, a *geminiAction) (string, error) {
	select {
	case task.actions <- a:
	case <-ctx.Done():
		return "", ctx.Err()
	}
	select {
	case output := <-a.result:
		if output.failure != "" {
			// A non-zero exit still carries command diagnostics. Never turn
			// private MCP or Desktop error payloads into public errors.
			if output.failure == geminiToolFailed && a.namespace == "" && output.text != "" {
				switch a.name {
				case "exec_command", "write_stdin", "shell", "shell_command":
					return "", antigravity.ToolError("Codex command failed.\n" + output.text)
				}
			}
			return "", output.failure
		}
		if len(output.images) != 0 && !antigravity.AttachToolImages(ctx, output.images) {
			output.text += "\n[Image omitted from text tool output]"
		}
		return output.text, nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}
