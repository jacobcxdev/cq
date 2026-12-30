package antigravity

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/jacobcxdev/cq/internal/httputil"
)

const hookCommand = "__orchestrator-hook"

func hookAction(endpoint string) (fields, error) {
	exe, err := os.Executable()
	if err != nil || !filepath.IsAbs(exe) {
		return nil, ErrUnavailable
	}
	command := "'" + strings.ReplaceAll(exe, "'", "'\\''") + "'"
	if runtime.GOOS == "windows" {
		command = `"` + exe + `"`
	}
	command += " " + hookCommand + " " + endpoint
	return fields{"type": "command", "command": command}, nil
}

func artifactMatchers(action fields) []fields {
	return []fields{{"matcher": "write_file", "hooks": []fields{action}}, {"matcher": "edit_file", "hooks": []fields{action}}}
}

func prepareOrchestrator(dir, endpoint string, req Request) error {
	action, err := hookAction(endpoint)
	if err != nil {
		return err
	}
	hooks := fields{"PostToolUse": artifactMatchers(action), "PreInvocation": []fields{action}, "PostInvocation": []fields{action}, "PreToolUse": []fields{{"matcher": "*", "hooks": []fields{action}}}}
	agents := filepath.Join(dir, ".agents")
	if err := os.Mkdir(agents, 0o700); err != nil {
		return err
	}
	data, err := json.Marshal(fields{"cq-orchestrator": hooks})
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(agents, "hooks.json"), data, 0o600); err != nil {
		return err
	}
	return writeOrchestratorTools(dir, req)
}

func writeOrchestratorTools(dir string, req Request) error {
	servers := fields{}
	if len(req.MCPServers) > 0 {
		s := req.MCPServers[0]
		addr, _ := s["url"].(string)
		if len(req.MCPServers) != 1 || s["type"] != "http" || s["name"] != "cq" || !loopbackAddress.MatchString(addr) || req.Permission == nil {
			return ErrPermissionDenied
		}
		tools := fields{}
		for _, name := range req.ToolNames {
			if !toolName.MatchString(name) {
				return ErrPermissionDenied
			}
			tools[name] = fields{"eager": true}
		}
		servers["cq"] = fields{"serverUrl": addr, "tools": tools}
	}
	data, err := json.Marshal(fields{"mcpServers": servers})
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, ".agents", "mcp_config.json"), data, 0o600)
}

// Only invocation metadata and public tool captions or artefact paths cross the hook
// boundary. Never forward the full arguments, transcript or user input.
type roleEvent struct {
	Event, Session, Model, Tool string
	Artifact                    string `json:",omitempty"`
	ReadPath                    string `json:",omitempty"`
	Summary                     string `json:",omitempty"`
	Index                       int
}

// RunOrchestratorHook runs before CLI setup so hook processes never start
// services or discover credentials. An unreachable turn cannot authorise work.
func RunOrchestratorHook(args []string, in io.Reader, out io.Writer) bool {
	if len(args) == 0 || args[0] != hookCommand {
		return false
	}
	var v struct {
		HookEventName, ConversationID, ModelName, ArtifactDirectoryPath, Error string
		InvocationNum                                                          int
		ToolCall                                                               struct {
			Name string
			Args json.RawMessage
		}
	}
	if len(args) == 2 && (args[1] == "artifact" || loopbackAddress.MatchString(args[1])) && json.NewDecoder(io.LimitReader(in, 64<<20)).Decode(&v) == nil {
		event := roleEvent{Event: v.HookEventName, Session: v.ConversationID, Model: v.ModelName, Index: v.InvocationNum, Tool: v.ToolCall.Name}
		if (event.Tool == "write_file" || event.Tool == "edit_file") && v.ArtifactDirectoryPath != "" && v.Error == "" {
			event.Artifact = artifactPath(event.Session, v.ArtifactDirectoryPath, v.ToolCall.Args)
		}
		if args[1] == "artifact" {
			reply := stopHook(v.HookEventName, v.ToolCall.Name)
			if event.Event == "PreToolUse" && event.Artifact != "" {
				reply = approveArtifact(event.Artifact)
			}
			_ = json.NewEncoder(out).Encode(reply)
			return true
		}
		// stream-json strips toolSummary from the parameters. A missing or
		// malformed optional caption must not change the permission decision.
		if event.Event == "PreToolUse" {
			var args struct{ ToolSummary, Path any }
			if json.Unmarshal(v.ToolCall.Args, &args) == nil {
				summary, _ := args.ToolSummary.(string)
				event.Summary = strings.TrimSpace(summary)
				if event.Tool == "read_file" {
					event.ReadPath, _ = args.Path.(string)
				}
			}
		}
		data, err := json.Marshal(event)
		if len(data) > hookEventLimit && event.Summary != "" {
			event.Summary = ""
			data, err = json.Marshal(event)
		}
		if err == nil {
			c := http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
			resp, err := c.Post(args[1], "application/json", bytes.NewReader(data))
			if err == nil {
				defer resp.Body.Close()
				if reply, err := httputil.ReadBodyLimit(resp.Body, 64<<20); err == nil && resp.StatusCode == http.StatusOK && json.Valid(reply) {
					_, _ = out.Write(reply)
					return true
				}
			}
		}
	}
	_ = json.NewEncoder(out).Encode(stopHook(v.HookEventName, v.ToolCall.Name))
	return true
}

func approveArtifact(path string) fields {
	return fields{"decision": "auto_approve", "overwrite": fields{"Path": path}}
}

func stopHook(event, tool string) fields {
	if event == "PostToolUse" {
		return fields{}
	}
	if event == "PreToolUse" {
		if tool == "write_file" || tool == "edit_file" {
			return fields{"decision": "deny", "reason": "For a native artefact, supply ArtifactMetadata and a Path relative to the conversation's artefact directory. Use Codex tools for project files."}
		}
		return fields{"decision": "deny", "reason": "Use only the current Codex tools on the cq server."}
	}
	return fields{"terminationBehavior": "terminate", "injectSteps": []fields{{"errorMessage": fields{"userMessage": "CQ could not verify the selected Orchestrator roles."}}}}
}

type orchestratorState struct {
	images          orchestratorImages
	req             Request
	mu              sync.Mutex
	session, active string
	index           int
	receipt         OrchestratorReceipt
	err             error
}

const hookEventLimit = 4096

func (h *orchestratorState) handler(host, path string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.Host != host || r.RequestURI != path || len(r.Header.Values("Origin")) != 0 || r.Header.Get("Sec-Fetch-Site") != "" || r.Header.Get("Content-Type") != "application/json" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		var event roleEvent
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, hookEventLimit)).Decode(&event) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(h.handle(r.Context(), event))
	})
}

func (h *orchestratorState) handle(ctx context.Context, e roleEvent) fields {
	h.mu.Lock()
	defer h.mu.Unlock()
	deny := stopHook(e.Event, e.Tool)
	if h.err != nil {
		return deny
	}
	if !sessionID.MatchString(e.Session) || h.req.SessionID != "" && h.req.SessionID != e.Session || h.session != "" && h.session != e.Session {
		h.err = ErrSessionUnavailable
		return deny
	}
	pair := h.req.Orchestrator
	switch e.Event {
	case "PreInvocation":
		if e.Model != pair.Planner && (e.Model != pair.Executor || h.receipt.PlannerCalls == 0) {
			h.err = ErrModelUnavailable
			return deny
		}
		if h.active != "" || e.Index != h.receipt.PlannerCalls+h.receipt.ExecutorCalls {
			h.err = errProtocol
			return deny
		}
		h.active, h.index, h.session = e.Model, e.Index, e.Session
		if e.Index == 0 {
			instructions := h.req.Instructions + "\nUse only the MCP tools on the cq server for all Codex operations. Use Antigravity's own planning handoff to delegate execution."
			instructions += "\nFor attached images only, use Antigravity's built-in read_file with the supplied attachment path to see the pixels. These images are outside the Codex project."
			return fields{"injectSteps": []fields{{"systemMessage": fields{"systemMessage": instructions}}}}
		}
		if h.req.Steer != nil {
			select {
			case s, ok := <-h.req.Steer:
				if ok {
					if !validImages(s.Images) {
						h.err = errTurn
						return deny
					}
					prompt, err := h.images.attach(s.Prompt, s.Images)
					if err != nil {
						h.err = err
						return deny
					}
					return fields{"injectSteps": []fields{{"userMessage": prompt}}}
				}
			default:
			}
		}
	case "PostInvocation":
		if h.active == "" || h.active != e.Model || e.Index != h.index {
			h.err = errProtocol
			return deny
		}
		h.active = ""
		if e.Model == pair.Planner {
			h.receipt.PlannerCalls++
		} else {
			h.receipt.ExecutorCalls++
		}
	case "PostToolUse":
		if h.active != "" && h.active == e.Model && (e.Tool == "write_file" || e.Tool == "edit_file") {
			publishArtifact(e.Artifact, h.req.OnActivity)
		}
	case "PreToolUse":
		if h.active == "" || h.active != e.Model {
			return deny
		}
		if e.Tool == "read_file" {
			for _, path := range h.images.paths {
				if e.ReadPath == path || e.ReadPath == filepath.Base(path) {
					return fields{"decision": "auto_approve", "overwrite": fields{"Path": path}}
				}
			}
			return deny
		}
		if (e.Tool == "write_file" || e.Tool == "edit_file") && e.Artifact != "" {
			return approveArtifact(e.Artifact)
		}
		if e.Tool == "exit_plan_mode" || e.Tool == "enter_plan_mode" {
			return fields{"decision": "allow"}
		}
		name, ok := strings.CutPrefix(e.Tool, "mcp_cq_")
		if !ok || !toolName.MatchString(name) || h.req.Permission == nil {
			return deny
		}
		raw, _ := json.Marshal(fields{"ServerName": "cq", "ToolName": name})
		if !h.req.Permission(ctx, Permission{Kind: "execute", RawInput: string(raw)}) {
			return deny
		}
		if name != "report_progress" && e.Summary != "" && h.req.OnActivity != nil {
			h.req.OnActivity(Activity{Kind: "tool_summary", Notice: e.Summary})
		}
		return fields{"decision": "allow"}
	default:
		return deny
	}
	return fields{}
}

func (h *orchestratorState) verified() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.err != nil {
		return h.err
	}
	if h.session == "" {
		return errProtocol
	}
	return nil
}

func (h *orchestratorState) result(id string) (OrchestratorReceipt, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.err != nil {
		return OrchestratorReceipt{}, h.err
	}
	if id == "" || id != h.session || h.active != "" || h.receipt.PlannerCalls == 0 {
		return OrchestratorReceipt{}, errProtocol
	}
	h.receipt.OrchestratorVariant = h.req.Orchestrator
	return h.receipt, nil
}
