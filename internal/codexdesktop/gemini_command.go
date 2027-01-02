package codexdesktop

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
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

// Match the field names accepted by encoding/json without treating
// different separators in call IDs or metadata fields as equivalent.
var geminiResponseNames = jsonv2.JoinOptions(jsonv2.MatchCaseInsensitiveNames(true), json.MatchCaseSensitiveDelimiter(true))

// Codex replays the entire transcript on every Responses POST, including
// tool continuations. Consume one item at a time after the route is bound.
// The agent's context window does not bound the size of this history.
type geminiResponseInput func(*jsontext.Decoder) error

func (visit geminiResponseInput) UnmarshalJSONFrom(d *jsontext.Decoder) error {
	if d.PeekKind() != '[' {
		// A string is also valid Responses input, but has no typed context.
		return d.SkipValue()
	}
	if _, err := d.ReadToken(); err != nil {
		return err
	}
	for d.PeekKind() != ']' {
		if err := visit(d); err != nil {
			return err
		}
	}
	_, err := d.ReadToken()
	return err
}

// Codex may end an SSE response at a commentary boundary to deliver a
// child's reply without a tool result. Match the exact completed item and
// take only subsequent direct-child text, never earlier input or instructions.
func childContinuation(r io.Reader, comment, recipient string) string {
	if recipient == "" {
		recipient = "/root"
	}
	var req struct {
		Input geminiResponseInput `json:"input"`
	}
	found := false
	var messages []map[string]string
	req.Input = func(d *jsontext.Decoder) error {
		var item struct {
			Type, ID, Role, Phase, Author, Recipient string
			Content                                  jsontext.Value
		}
		if err := jsonv2.UnmarshalDecode(d, &item); err != nil {
			return err
		}
		if item.Type == "message" && item.Role == "assistant" && item.Phase == "commentary" && item.ID == comment {
			if found {
				return geminiUnsupportedOutput
			}
			found = true
			return nil
		}
		if !found {
			return nil
		}
		if item.Type == "message" && item.Role == "developer" {
			return nil
		}
		child, ok := strings.CutPrefix(item.Author, recipient+"/")
		if item.Type != "agent_message" || item.Recipient != recipient || !ok || child == "" || strings.Contains(child, "/") {
			return geminiUnsupportedOutput
		}
		var parts []struct{ Type, Text string }
		if json.Unmarshal(item.Content, &parts) != nil {
			return geminiUnsupportedOutput
		}
		for _, part := range parts {
			if part.Type == "input_text" && part.Text != "" {
				messages = append(messages, map[string]string{"author": item.Author, "text": part.Text})
			}
		}
		return nil
	}
	if comment == "" || jsonv2.UnmarshalRead(r, &req, geminiResponseNames) != nil {
		return ""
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
	geminiSteerInterrupted  = antigravity.ToolError("New input interrupted the tool request. Check the operation before retrying.")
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
		Input geminiResponseInput `json:"input"`
	}
	var result geminiToolOutput
	found := false
	var user, referenced bool
	reject := func(reason antigravity.ToolError) error {
		result = geminiToolOutput{failure: reason}
		found = true
		return nil
	}
	request.Input = func(d *jsontext.Decoder) error {
		var v struct {
			Type, Role        string
			ID                string `json:"call_id"`
			Output, Tools     jsontext.Value
			Execution, Status string
			IsError           bool
			Success           *bool
			Author, Recipient string
			Content           jsontext.Value
		}
		if err := jsonv2.UnmarshalDecode(d, &v); err != nil {
			return err
		}
		if result.failure != "" {
			return nil
		}
		user = user || v.Type == "message" && v.Role == "user"
		referenced = referenced || v.ID == a.id
		if a.kind == "tool_search_call" {
			if v.ID == a.id && v.Type == "tool_search_output" {
				if found || v.Execution != "client" || len(v.Tools) == 0 || v.Tools[0] != '[' {
					return geminiUnsupportedOutput
				}
				result.text, found = string(v.Tools), true
			}
			return nil
		}
		// V2 appends fresh child replies after the matching tool result.
		// Ignore all history, other recipients, and non-text content.
		if found && v.Type == "agent_message" && a.recipient != "" && v.Recipient == a.recipient {
			child, ok := strings.CutPrefix(v.Author, v.Recipient+"/")
			if !ok || child == "" || strings.Contains(child, "/") {
				return nil
			}
			var parts []struct{ Type, Text string }
			if json.Unmarshal(v.Content, &parts) == nil {
				for _, part := range parts {
					if part.Type == "input_text" && part.Text != "" {
						result.text += "\n" + part.Text
					}
				}
			}
			return nil
		}
		if v.ID != a.id || v.Type != a.kind+"_output" {
			return nil
		}
		if found {
			return reject(geminiDuplicateOutput)
		}
		if failure := geminiToolFailure(v.Status, v.IsError || v.Success != nil && !*v.Success); failure != "" {
			return reject(failure)
		}
		if len(v.Output) == 0 {
			return reject(geminiUnsupportedOutput)
		}
		if v.Output[0] == '"' {
			if json.Unmarshal(v.Output, &result.text) != nil {
				return reject(geminiUnsupportedOutput)
			}
		} else {
			var parts []struct {
				Type string
				Text *string
				URL  string `json:"image_url"`
			}
			if json.Unmarshal(v.Output, &parts) != nil || parts == nil {
				return reject(geminiUnsupportedOutput)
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
					return reject(geminiUnsupportedOutput)
				}
				lines = append(lines, *part.Text)
			}
			result.text = strings.Join(lines, "\n")
		}
		found = true
		return nil
	}
	if jsonv2.UnmarshalRead(r, &request, geminiResponseNames) != nil {
		return geminiToolOutput{}, false
	}
	// Codex can replace the stream before it sees the offered call. This
	// is still a missing result unless the display verifies a fresh steer.
	if user && !referenced {
		return geminiToolOutput{failure: geminiSteerInterrupted}, false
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
		Input        geminiResponseInput
	}
	var items []geminiInputItem
	var last json.RawMessage
	request.Input = func(d *jsontext.Decoder) error {
		var item geminiInputItem
		if task.nativeAssignment {
			raw, err := d.ReadValue()
			if err != nil {
				return err
			}
			if err := jsonv2.Unmarshal(raw, &item, geminiResponseNames); err != nil {
				return err
			}
			last = nil
			if item.Type == "agent_message" {
				last = append(last, raw...)
			}
		} else if err := jsonv2.UnmarshalDecode(d, &item); err != nil {
			return err
		}
		switch {
		case item.Type == "message" && (item.Role == "developer" || item.Role == "user"):
			items = append(items, item)
		case item.Role == "assistant" || item.Type == "function_call" || item.Type == "custom_tool_call":
			items = append(items, geminiInputItem{Type: item.Type, Role: item.Role})
		}
		return nil
	}
	if err := jsonv2.UnmarshalRead(r, &request, geminiResponseNames); err != nil {
		return geminiNative{}, err
	}
	native := geminiNative{task: task, base: request.Instructions, blocks: geminiBlocks(items), rendered: geminiDeveloperItems(items)}
	if task.nativeAssignment {
		native.assignment = nativeChildAssignment(last, task.path)
	}
	if task.queuedTurn != "" {
		native.goal = geminiGoalContext(items, task.queuedTurn)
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
