// Package antigravity delegates complete tasks to the official Antigravity
// agent. The runtime owns authentication, inference, tools and conversation state.
package antigravity

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/jacobcxdev/cq/internal/executil"
	"github.com/jacobcxdev/cq/internal/provider/gemini"
)

var (
	ErrIncompatible       = ToolError("This Antigravity CLI lacks the ACP features required for this task. Update agy and try again.")
	ErrModeUnavailable    = ToolError("Antigravity could not select the required permission mode. Check agy settings.")
	ErrDisconnected       = ToolError("Antigravity disconnected before finishing. Check the last action before retrying.")
	ErrUnavailable        = errors.New("Antigravity unavailable. Install agy and sign in")
	ErrModelUnavailable   = errors.New("Gemini model unavailable. Check agy models")
	ErrSessionUnavailable = errors.New("Antigravity could not resume this session")
	ErrPermissionDenied   = errors.New("Antigravity requested a permission that CQ cannot grant")
	errProtocol           = errors.New("invalid response from Antigravity")
	errTurn               = errors.New("Antigravity did not complete the task")
	modelID               = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$`)
	sessionID             = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}$`)
	loopbackAddress       = regexp.MustCompile(`^http://127\.0\.0\.1:[0-9]{1,5}/[a-zA-Z0-9_-]+$`)
)

type Model struct {
	ID     string `json:"modelId"`
	Name   string `json:"name"`
	Effort string `json:"-"` // Explicit ACP thought_level for a picker variant.
}

type Request struct {
	// CodexProfile is only for CQ's private, per-thread ACP workspace.
	// Never enable it for a user's project or the discovery directory.
	CodexProfile   bool
	Dir            string
	SessionID      string
	Model          string
	Orchestrator   OrchestratorVariant
	OnOrchestrator func(OrchestratorReceipt)
	ToolNames      []string
	Prompt         string
	// UserContext contains ordered user-level input blocks, never system instructions.
	UserContext  []string
	Instructions string
	Images       []Image
	MCPServers   []map[string]any
	// Permission must explicitly approve each requested action. A nil
	// callback, cancellation or missing allow_once option denies the action.
	Permission func(context.Context, Permission) bool
	OnTool     func(ToolUpdate)
	OnUsage    func(Usage)
	// OnDeferredUsage accepts one late Orchestrator meter for the completed turn.
	OnDeferredUsage func(Usage)
	OnActivity      func(Activity)
	ToolActive      func() bool
	// Called before the first public chunk with a different message ID.
	OnMessageBoundary func()
	// Steer accepts additional user input during this prompt only.
	Steer <-chan Steer
}

type Steer struct {
	Prompt string
	Images []Image
}

func (s Steer) params(session string, before ...string) fields {
	var prompt []fields
	for _, text := range before {
		prompt = append(prompt, fields{"type": "text", "text": text})
	}
	if s.Prompt != "" {
		prompt = append(prompt, fields{"type": "text", "text": s.Prompt})
	}
	for _, img := range s.Images {
		prompt = append(prompt, fields{"type": "image", "data": img.Data, "mimeType": img.MIMEType})
	}
	return fields{"sessionId": session, "prompt": prompt}
}

const maxImageBytes = 10 << 20

// Image is a base64-encoded, inline ACP prompt attachment. A request accepts
// images with a combined decoded size of up to 10 MiB.
type Image struct {
	Data, MIMEType string
}

// Permission identifies one ACP tool invocation. RawInput is its original
// JSON payload, which may contain private project data.
type Permission struct {
	ID, Title, Kind, RawInput string
	Locations                 []string
}

// ToolUpdate omits tool inputs, outputs and model thoughts.
type ToolUpdate struct {
	ID, Title, Kind, Status string
}

// Models returns the Gemini variants offered by the signed-in runtime in its
// original order. Discovery starts no prompt.
func Models(ctx context.Context, binary, dir string) ([]Model, error) {
	c, err := open(ctx, binary, Request{Dir: dir})
	if err != nil {
		return nil, err
	}
	defer c.close()
	return c.pickerModels(), nil
}

func validateTurn(req Request, emit func(string) error) error {
	if !modelID.MatchString(req.Model) {
		return ErrModelUnavailable
	}
	if emit == nil || (strings.TrimSpace(req.Prompt) == "" && len(req.Images) == 0) || !validImages(req.Images) {
		return errTurn
	}
	if req.SessionID != "" && !sessionID.MatchString(req.SessionID) {
		return ErrSessionUnavailable
	}
	return nil
}

// Run forwards one user task and emits only new assistant text. SessionID is
// an opaque ID returned by a previous successful turn in the same workspace.
func Run(ctx context.Context, binary string, req Request, emit func(string) error) (string, error) {
	if err := validateTurn(req, emit); err != nil {
		return "", err
	}
	if req.Orchestrator != (OrchestratorVariant{}) {
		return runOrchestrator(ctx, binary, req, emit)
	}
	c, err := open(ctx, binary, req)
	if err != nil {
		return "", err
	}
	defer c.close()
	if err := c.selectModel(req.Model); err != nil {
		return "", err
	}
	id, err := c.prompt(req, emit)
	if err == nil {
		c.drainActivity()
	}
	return id, err
}

func (c *client) prompt(req Request, emit func(string) error) (string, error) {
	c.onUsage, c.onActivity, c.toolActive = req.OnUsage, req.OnActivity, req.ToolActive
	c.onMessageBoundary = req.OnMessageBoundary
	c.emit, c.onTool, c.permission, c.steer = emit, req.OnTool, req.Permission, req.Steer
	prompt := Steer{req.Prompt, req.Images}
	if err := c.call("session/prompt", prompt.params(c.id, req.UserContext...), nil); err != nil {
		c.cancel()
		return "", err
	}
	if !c.text {
		return "", ToolError("Gemini ended the turn without a final message.")
	}
	return c.id, nil
}

func (c *client) selectModel(model string) error {
	if c.config != nil {
		return c.selectConfigModel(model)
	}
	if !hasModel(c.models, model) {
		return ErrModelUnavailable
	}
	if c.mode != "default" {
		if err := c.call("session/set_mode", fields{"sessionId": c.id, "modeId": "default"}, nil); err != nil {
			return err
		}
	}
	if err := c.call("session/set_model", fields{"sessionId": c.id, "modelId": model}, nil); err != nil {
		if errors.Is(err, errTurn) {
			return ErrModelUnavailable
		}
		return err
	}
	return nil
}

func validImages(images []Image) bool {
	remaining := maxImageBytes
	for _, img := range images {
		switch img.MIMEType {
		case "image/png", "image/jpeg", "image/gif", "image/webp":
		default:
			return false
		}
		if len(img.Data) > base64.StdEncoding.EncodedLen(remaining) || strings.ContainsAny(img.Data, "\r\n") {
			return false
		}
		data, err := base64.StdEncoding.Strict().DecodeString(img.Data)
		if err != nil || len(data) > remaining || http.DetectContentType(data) != img.MIMEType {
			return false
		}
		remaining -= len(data)
	}
	return true
}

type fields map[string]any
type client struct {
	ctx         context.Context
	cmd         *exec.Cmd
	in          io.WriteCloser
	out         io.ReadCloser
	incoming    chan message
	closed      chan struct{}
	steer       <-chan Steer
	images      bool
	caps        agentCapabilities
	seq         int
	id          string
	mode        string
	models      []Model
	config      sessionConfig
	emit        func(string) error
	permission  func(context.Context, Permission) bool
	onTool      func(ToolUpdate)
	onUsage     func(Usage)
	onActivity  func(Activity)
	toolActive  func() bool
	compactions map[string]string
	usage       Usage
	tools       map[string]toolCall
	text        bool
	prompting   atomic.Bool
	cancelOnce  sync.Once

	onMessageBoundary func()
	messageID         string
	messageText       bool
	pendingWarning    string
}

func open(ctx context.Context, binary string, req Request) (*client, error) {
	if req.SessionID != "" && !sessionID.MatchString(req.SessionID) {
		return nil, ErrSessionUnavailable
	}
	c, err := start(ctx, binary, req.Dir, req.CodexProfile)
	if err != nil {
		return nil, err
	}
	if err := c.initialise(req); err != nil {
		c.close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	return c, nil
}

type agentCapabilities struct {
	LoadSession        bool
	PromptCapabilities struct{ Image bool }
	MCPCapabilities    struct{ HTTP bool }
	Meta               struct {
		Antigravity struct{ SystemPrompt struct{ Append bool } }
	} `json:"_meta"`
}

func (c *client) initialise(req Request) error {
	if err := c.handshake(req.clientCapabilities()); err != nil {
		return err
	}
	return c.load(req)
}

func (c *client) handshake(capabilities fields) error {
	var init struct {
		ProtocolVersion   int
		AgentCapabilities agentCapabilities
	}
	err := c.call("initialize", fields{"protocolVersion": 1, "clientCapabilities": capabilities, "clientInfo": fields{"name": "cq", "version": "1"}}, &init)
	if err != nil {
		return err
	}
	if init.ProtocolVersion != 1 {
		return ErrIncompatible
	}

	c.caps = init.AgentCapabilities
	return nil
}

func (c *client) load(req Request) error {
	caps := c.caps
	c.images = caps.PromptCapabilities.Image
	if len(req.Images) > 0 && !caps.PromptCapabilities.Image || len(req.MCPServers) > 0 && !caps.MCPCapabilities.HTTP {
		return ErrIncompatible
	}
	// Only CQ's ephemeral HTTP bridge may expose tools. Never pass a
	// caller-provided command, environment or credentials to the runtime.
	servers := make([]fields, 0, len(req.MCPServers))
	for _, s := range req.MCPServers {
		addr, _ := s["url"].(string)
		if s["type"] != "http" || s["name"] != "cq" || !loopbackAddress.MatchString(addr) {
			return ErrUnavailable
		}
		servers = append(servers, fields{"type": "http", "name": "cq", "url": addr, "headers": []fields{}})
	}
	id := req.SessionID
	method := "session/new"
	params := fields{"cwd": req.Dir, "mcpServers": servers}
	if req.Instructions != "" {
		if !caps.Meta.Antigravity.SystemPrompt.Append {
			return ErrIncompatible
		}
		params["_meta"] = fields{"antigravity": fields{"systemPrompt": fields{"append": req.Instructions}}}
	}
	if id != "" {
		if !caps.LoadSession {
			return ErrSessionUnavailable
		}
		params["sessionId"] = id
		method = "session/load"
	}
	var session struct {
		SessionID     string
		Models        struct{ AvailableModels []Model }
		Modes         struct{ CurrentModeID string }
		ConfigOptions json.RawMessage
	}
	if err := c.call(method, params, &session); err != nil {
		if errors.Is(err, errTurn) {
			if id != "" {
				return ErrSessionUnavailable
			}
			return ErrUnavailable
		}
		return err
	}
	if id == "" {
		id = session.SessionID
	}
	if !sessionID.MatchString(id) || session.SessionID != "" && session.SessionID != id {
		return ErrSessionUnavailable
	}
	c.id, c.mode = id, session.Modes.CurrentModeID
	models := session.Models.AvailableModels
	// Prefer agy's established exact variants when both APIs are present.
	if len(models) == 0 && len(session.ConfigOptions) > 0 {
		config, err := parseConfig(session.ConfigOptions)
		if err != nil {
			return err
		}
		c.config = config
		models = config["model"].values
	}
	seen := map[string]bool{}
	for _, m := range models {
		if !modelID.MatchString(m.ID) || seen[m.ID] || strings.TrimSpace(m.Name) == "" ||
			len(m.Name) > 128 || strings.IndexFunc(m.Name, unicode.IsControl) >= 0 {
			continue
		}
		seen[m.ID] = true
		c.models = append(c.models, m)
	}
	if len(c.models) == 0 {
		return ErrModelUnavailable
	}
	return nil
}

// Keep the child's environment independent of any credentials in the proxy
// process, including provider API keys that could change billing.
func start(ctx context.Context, binary, dir string, codexProfile bool) (*client, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if binary == "" {
		var err error
		binary, err = gemini.Executable()
		if err != nil {
			return nil, ErrUnavailable
		}
	}
	if !filepath.IsAbs(dir) || !filepath.IsAbs(binary) {
		return nil, ErrUnavailable
	}
	args := []string{"acp", "--disable-telemetry", "--include-default-customizations=false", "--sandbox"}
	if codexProfile {
		if err := ensureCodexProfile(dir); err != nil {
			return nil, errors.New("could not prepare the private Codex agent profile")
		}
		args = append(args, "--agent", "cq-codex")
	}
	cmd := exec.CommandContext(ctx, binary, args...)
	executil.SuppressConsoleWindow(cmd)
	cmd.Dir = dir
	cmd.Env = gemini.CommandEnv()
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, ErrUnavailable
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		_ = in.Close()
		return nil, ErrUnavailable
	}
	c := &client{ctx: ctx, cmd: cmd, in: in, out: out, incoming: make(chan message), closed: make(chan struct{})}
	cmd.Cancel = func() error { c.cancel(); return nil }
	if err := cmd.Start(); err != nil {
		return nil, ErrUnavailable
	}
	go c.readMessages()
	return c, nil
}

// A single reader leaves the caller free to steer an active prompt while
// the agent is thinking or waiting for a tool. Only the caller dispatches RPCs.
func (c *client) readMessages() {
	defer func() { _ = recover(); close(c.incoming) }()
	scanner := bufio.NewScanner(c.out)
	// session/load can replay an entire encoded image in a single update.
	scanner.Buffer(nil, (4<<20)+base64.StdEncoding.EncodedLen(maxImageBytes))
	for scanner.Scan() {
		var msg message
		if json.Unmarshal(scanner.Bytes(), &msg) != nil || msg.JSONRPC != "2.0" {
			return
		}
		select {
		case c.incoming <- msg:
		case <-c.closed:
			return
		}
	}
}

// Bound shutdown even when a stalled process stops draining its pipes.
func (c *client) stopTimer() *time.Timer {
	return time.AfterFunc(time.Second, func() { _ = c.cmd.Process.Kill() })
}

func (c *client) cancel() {
	c.cancelOnce.Do(func() {
		timer := c.stopTimer()
		defer timer.Stop()
		if c.prompting.Load() {
			_ = json.NewEncoder(c.in).Encode(fields{"jsonrpc": "2.0", "method": "session/cancel", "params": fields{"sessionId": c.id}})
		}
		_ = c.in.Close()
		_ = c.out.Close()
	})
}

func (c *client) close() {
	close(c.closed)
	timer := c.stopTimer()
	defer timer.Stop()
	_ = c.in.Close()
	_ = c.out.Close()
	_ = c.cmd.Wait()
}

type toolCall struct {
	ToolCallID, Title, Kind, Status string
	RawInput                        json.RawMessage
	Locations                       []struct{ Path string }
}

type message struct {
	JSONRPC string
	ID      json.RawMessage
	Method  string
	Error   json.RawMessage
	Result  json.RawMessage
	Params  struct {
		SessionID string
		ToolCall  toolCall
		Options   []struct{ OptionID, Kind string }
		Update    struct {
			toolCall
			SessionUpdate          string
			MessageID              string
			CompactionID, Severity string
			Entries                json.RawMessage
			Used, Size             json.RawMessage
			Content                json.RawMessage
		}
	}
}

func (c *client) call(method string, params fields, result any) error {
	pending := make(map[string]bool)
	send := func(p fields) error {
		if c.ctx.Err() != nil {
			return c.ctx.Err()
		}
		c.seq++
		if err := json.NewEncoder(c.in).Encode(fields{"jsonrpc": "2.0", "id": c.seq, "method": method, "params": p}); err != nil {
			if c.ctx.Err() != nil {
				return c.ctx.Err()
			}
			return errTurn
		}
		pending[strconv.Itoa(c.seq)] = true
		return nil
	}
	if err := send(params); err != nil {
		return err
	}
	// A valid tool call can wait indefinitely for human approval. Neither
	// passive telemetry nor traffic from a different session shows progress.
	const quiet = 5 * time.Minute
	timer := time.NewTimer(quiet)
	defer timer.Stop()
	var steer <-chan Steer
	waiting := method == "session/prompt" && c.steer != nil
	if method == "session/prompt" {
		c.prompting.Store(true)
	}
	// agy steers on a concurrent session/prompt. It can acknowledge the
	// superseded request before emitting any text for the latest prompt.
	for len(pending) > 0 {
		select {
		case <-c.ctx.Done():
			return c.ctx.Err()
		case <-timer.C:
			if c.toolActive != nil && c.toolActive() {
				timer.Reset(quiet)
				continue
			}
			return ToolError("Antigravity stopped responding for five minutes. Check the last action before retrying.")
		case input, ok := <-steer:
			if !ok {
				steer = nil
				continue
			}
			if len(input.Images) > 0 && !c.images {
				return ErrUnavailable
			}
			if (strings.TrimSpace(input.Prompt) == "" && len(input.Images) == 0) || !validImages(input.Images) {
				return errTurn
			}
			if err := send(input.params(c.id)); err != nil {
				return err
			}
		case msg, ok := <-c.incoming:
			if c.ctx.Err() != nil {
				return c.ctx.Err()
			}
			if !ok {
				return ErrDisconnected
			}
			if msg.Method != "" {
				if err := c.receive(msg); err != nil {
					return err
				}
				// agy cannot accept a concurrent prompt while the first
				// one is starting. Leave input in the caller's queue until
				// the active session does work, or for the next turn if
				// this prompt completes first.
				if msg.Params.SessionID == c.id && promptActive(msg) {
					timer.Reset(quiet)
					if waiting {
						steer, waiting = c.steer, false
					}
				}
				continue
			}
			if !pending[string(msg.ID)] {
				return errProtocol
			}
			delete(pending, string(msg.ID))
			if len(msg.Error) > 0 {
				err := rpcFailure(msg.Error)
				if errors.Is(err, errTurn) && (method == "session/set_mode" || method == "session/set_config_option" && params["configId"] == c.config["mode"].id && c.config["mode"].id != "") {
					return ErrModeUnavailable
				}
				return err
			}
			// Mode and model switches require a successful ACP result object.
			if len(msg.Result) == 0 || msg.Result[0] != '{' || result != nil && json.Unmarshal(msg.Result, result) != nil {
				return errProtocol
			}
			if method == "session/prompt" {
				var outcome struct {
					StopReason string
					Usage      json.RawMessage
				}
				if json.Unmarshal(msg.Result, &outcome) != nil || outcome.StopReason != "end_turn" {
					return errTurn
				}
				c.finishUsage(outcome.Usage)
			}
		}
	}
	if method == "session/prompt" && strings.TrimSpace(c.pendingWarning) == quotaWarning {
		return errUsageLimit
	}
	return c.flushWarning()
}

// agy may send this warning as text followed by a successful end_turn.
// Hold only a possible standalone warning. Never scan normal replies for
// error keywords or buffer an unbounded amount of surrounding whitespace.
const quotaWarning = "⚠ RESOURCE_EXHAUSTED (code 429): Resource has been exhausted (e.g. check quota)."

func (c *client) flushWarning() error {
	if c.pendingWarning == "" {
		return nil
	}
	s := c.pendingWarning
	c.pendingWarning = ""
	c.text, c.messageText = true, true
	return c.emit(s)
}

func promptActive(msg message) bool {
	if msg.Method == "session/request_permission" {
		return len(msg.ID) != 0
	}
	if msg.Method != "session/update" || len(msg.ID) != 0 {
		return false
	}
	u := msg.Params.Update
	switch u.SessionUpdate {
	case "agent_message_chunk", "agent_thought_chunk":
		return len(u.Content) != 0
	case "tool_call", "tool_call_update":
		return u.ToolCallID != ""
	}
	return false
}

func (c *client) receive(msg message) error {
	if len(msg.ID) > 0 {
		reply := fields{"jsonrpc": "2.0", "id": msg.ID}
		if msg.Method == "session/request_permission" {
			option := c.approve(msg)
			if err := c.ctx.Err(); err != nil {
				return err
			}
			if option == "" {
				reply["result"] = fields{"outcome": fields{"outcome": "cancelled"}}
				_ = json.NewEncoder(c.in).Encode(reply)
				return ErrPermissionDenied
			}
			reply["result"] = fields{"outcome": fields{"outcome": "selected", "optionId": option}}
		} else {
			reply["error"] = fields{"code": -32601, "message": "unsupported"}
		}
		if json.NewEncoder(c.in).Encode(reply) != nil {
			return errProtocol
		}
		return nil
	}
	// session/load may replay the entire previous conversation.
	if msg.Method == "session/update" && c.prompting.Load() && msg.Params.SessionID == c.id {
		u := msg.Params.Update
		switch u.SessionUpdate {
		case "usage_update", "compaction_update", "plan", "notice":
			c.activity(msg)
		case "tool_call", "tool_call_update":
			if err := c.flushWarning(); err != nil {
				return err
			}
			if u.ToolCallID != "" && c.messageID == "" {
				c.messageText = false
			}
			if u.ToolCallID == "" || c.permission == nil && c.onTool == nil {
				return nil
			}
			call := u.toolCall
			if u.SessionUpdate == "tool_call_update" {
				call.merge(c.tools[call.ToolCallID])
			}
			if call.Kind == "edit" && call.Status == "completed" && c.onActivity != nil {
				publishArtifact(artifactPath(c.id, "", call.RawInput), c.onActivity)
			}
			if call.Status == "completed" || call.Status == "failed" {
				delete(c.tools, call.ToolCallID)
			} else {
				if c.tools == nil {
					c.tools = make(map[string]toolCall)
				}
				c.tools[call.ToolCallID] = call
			}
			if c.onTool != nil {
				c.onTool(ToolUpdate{call.ToolCallID, call.Title, call.Kind, call.Status})
			}
		case "agent_message_chunk":
			var content struct{ Type, Text string }
			if json.Unmarshal(u.Content, &content) != nil {
				return errProtocol
			}
			// Codex assistant messages are text-only. Never dereference an
			// agent-supplied URI or print opaque binary data as a fallback.
			switch content.Type {
			case "":
				return errProtocol
			case "text":
				if content.Text == "" {
					return nil
				}
			case "image", "audio", "resource", "resource_link":
				kind := strings.ReplaceAll(content.Type, "_", " ")
				content.Text = "\n[CQ cannot display this Gemini " + kind + " in a text reply.]\n"
			default:
				content.Text = "\n[CQ cannot display this Gemini reply format.]\n"
			}
			// Only public messages establish boundaries. Older agents omit IDs.
			if u.MessageID != "" {
				if c.messageID != "" && c.messageID != u.MessageID {
					if err := c.flushWarning(); err != nil {
						return err
					}
					c.messageText = false
					if c.onMessageBoundary != nil {
						c.onMessageBoundary()
					}
				}
				c.messageID = u.MessageID
			}
			if !c.messageText && len(c.pendingWarning)+len(content.Text) <= 256 {
				candidate := c.pendingWarning + content.Text
				if strings.HasPrefix(quotaWarning, strings.TrimSpace(candidate)) {
					c.pendingWarning = candidate
					return nil
				}
			}
			if err := c.flushWarning(); err != nil {
				return err
			}
			c.text, c.messageText = true, true
			return c.emit(content.Text)
		}
	}
	return nil
}

// ACP updates and permission prompts may omit unchanged fields. The snapshot
// comes exclusively from this prompt, scoped by both session and tool call ID.
func (t *toolCall) merge(old toolCall) bool {
	// Never present an earlier operation's input for a different tool.
	if (old.Kind != "" && t.Kind != "" && old.Kind != t.Kind) ||
		(old.Title != "" && t.Title != "" && old.Title != t.Title) {
		return false
	}
	if t.Title == "" {
		t.Title = old.Title
	}
	if t.Kind == "" {
		t.Kind = old.Kind
	}
	if t.Status == "" {
		t.Status = old.Status
	}
	if t.RawInput == nil {
		t.RawInput = old.RawInput
	}
	if t.Locations == nil {
		t.Locations = old.Locations
	}
	return true
}

func (c *client) approve(msg message) string {
	p := msg.Params
	call := p.ToolCall
	if !c.prompting.Load() || p.SessionID != c.id || c.permission == nil || c.ctx.Err() != nil || strings.TrimSpace(call.ToolCallID) == "" {
		return ""
	}
	var once string
	ids := make(map[string]bool)
	for _, o := range p.Options {
		if strings.TrimSpace(o.OptionID) == "" || ids[o.OptionID] {
			return ""
		}
		ids[o.OptionID] = true
		if o.Kind == "allow_once" {
			if once != "" {
				return ""
			}
			once = o.OptionID
		}
	}
	if once == "" || !call.merge(c.tools[call.ToolCallID]) ||
		strings.TrimSpace(call.Title) == "" || strings.TrimSpace(call.Kind) == "" {
		return ""
	}
	req := Permission{ID: call.ToolCallID, Title: call.Title, Kind: call.Kind, RawInput: string(call.RawInput)}
	for _, loc := range call.Locations {
		req.Locations = append(req.Locations, loc.Path)
	}
	if !c.permission(c.ctx, req) {
		return ""
	}
	return once
}
