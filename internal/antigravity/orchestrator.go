package antigravity

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/jacobcxdev/cq/internal/executil"
	"github.com/jacobcxdev/cq/internal/provider/gemini"
)

// OrchestratorVariant uses exact model IDs including their effort suffixes.
// The outer Orchestrator model alone does not identify either role.
type OrchestratorVariant struct{ Planner, Executor string }

// OrchestratorReceipt counts matched pre/post invocation events. A question
// can be answered by the planner without ever invoking the executor.
type OrchestratorReceipt struct {
	OrchestratorVariant
	PlannerCalls, ExecutorCalls int
}

const (
	carbonOrchestrator = "gemini-pro-orchestrator"
	neonOrchestrator   = carbonOrchestrator + "-neon"
	hydrogenHigh       = "gemini-4-hydrogen-high"
)

// agy 1.6.1 silently defaults when given the IDs in --settings. Only
// exact labels select the requested effort. Keep the mapping restricted
// to the planner families and levels supported by the runtime.
func planner(id string) (slug, label string) {
	i := strings.LastIndexByte(id, '-')
	if i < 0 {
		return "", ""
	}
	family, effort := id[:i], id[i+1:]
	switch family {
	case "gemini-4-neon":
		slug, label = neonOrchestrator, "Gemini Neon"
	case "gemini-4-carbon":
		slug, label = carbonOrchestrator, "Gemini Carbon"
	case "claude-opus-5-5":
		slug, label = carbonOrchestrator+"-opus", "Claude Opus 5.5"
	default:
		return "", ""
	}
	switch effort {
	case "low", "medium", "high":
		label += " (" + strings.ToUpper(effort[:1]) + effort[1:] + ")"
	case "xhigh":
		if slug != neonOrchestrator {
			return "", ""
		}
		label += " (XHigh)"
	default:
		return "", ""
	}
	return slug + "-" + effort, label
}

// OrchestratorVariants intersects the signed-in catalogue with the
// documented planner roles and default Hydrogen High executor. A Carbon-only
// catalogue exposes the fixed enterprise pair. Keep bare ACP IDs intact.
func OrchestratorVariants(models []Model) []OrchestratorVariant {
	if !hasModel(models, hydrogenHigh) || !hasModel(models, carbonOrchestrator) {
		return nil
	}
	custom := hasModel(models, neonOrchestrator)
	var pairs []OrchestratorVariant
	for _, m := range models {
		if !custom && m.ID != "gemini-4-carbon-high" {
			continue
		}
		if _, label := planner(m.ID); label != "" {
			pairs = append(pairs, OrchestratorVariant{Planner: m.ID, Executor: hydrogenHigh})
		}
	}
	return pairs
}

const orchestratorTextOnly = ToolError("Antigravity Orchestrator accepts text only. Select a standalone model for image attachments.")

// ACP currently exposes neither role selector. Use the official CLI's
// session-only settings with the same signed-in account and CQ MCP bridge.
func runOrchestrator(ctx context.Context, binary string, req Request, emit func(string) error) (string, error) {
	p, err := startOrchestrator(ctx, binary, req)
	if err != nil {
		return "", err
	}
	defer p.close()
	id, totals, err := p.prompt(ctx, req, emit, true)
	if err == nil && req.OnUsage != nil {
		readOrchestratorUsage(ctx, p.binary, req.Dir, id, totals, req.OnUsage)
	}
	return id, err
}

var errStreamUnsent = errors.New("Orchestrator exited before accepting input")

type orchestratorProcess struct {
	binary, dir, session string
	cmd                  *exec.Cmd
	in                   io.WriteCloser
	stream               *orchestratorStream
	state                orchestratorState
	cancel               context.CancelFunc
	closeServer          func()
	wait                 func() error
}

func (p *orchestratorProcess) close() {
	p.cancel()
	if p.in != nil {
		_ = p.in.Close()
	}
	if p.wait != nil {
		_ = p.wait()
	}
	if p.closeServer != nil {
		p.closeServer()
	}
	if p.dir != "" {
		_ = os.RemoveAll(p.dir)
	}
}

func startOrchestrator(ctx context.Context, binary string, req Request) (*orchestratorProcess, error) {
	id, label := planner(req.Orchestrator.Planner)
	if label == "" || req.Model != id || req.Orchestrator.Executor != hydrogenHigh {
		return nil, ErrModelUnavailable
	}
	if !req.CodexProfile || !filepath.IsAbs(req.Dir) {
		return nil, ErrPermissionDenied
	}
	if len(req.Images) > 0 {
		return nil, orchestratorTextOnly
	}
	if req.SessionID != "" && !sessionID.MatchString(req.SessionID) {
		return nil, ErrSessionUnavailable
	}
	if binary == "" {
		var err error
		binary, err = gemini.Executable()
		if err != nil {
			return nil, ErrUnavailable
		}
	}
	if !filepath.IsAbs(binary) {
		return nil, ErrUnavailable
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := ensureCodexProfile(req.Dir); err != nil {
		return nil, ErrPermissionDenied
	}
	ctx, cancel := context.WithCancel(ctx)
	p := &orchestratorProcess{binary: binary, session: req.SessionID, cancel: cancel}
	started := false
	defer func() {
		if !started {
			p.close()
		}
	}()
	endpoint, closeServer, err := serveTurn(ctx, p.state.handler)
	if err != nil {
		return nil, err
	}
	p.closeServer = closeServer
	dir, err := os.MkdirTemp(req.Dir, "orchestrator-")
	if err != nil {
		return nil, err
	}
	p.dir = dir
	if err := prepareOrchestrator(dir, endpoint, req); err != nil {
		return nil, err
	}
	// A blanket read denial also denies native artefact writes. The pre-tool
	// hook routes project access through Codex and checks artefact ownership.
	settings := fields{
		"model":        "Orchestrator (Carbon)",
		"orchestrator": fields{"planner": label, "executor": "Gemini Hydrogen (High)"},
		"agentMode":    "", "allowNonWorkspaceAccess": false,
		"permissions": fields{"allow": []string{"mcp(cq/*)"}, "deny": []string{"command(*)", "read_url(*)", "execute_url(*)", "download_url(*)"}},
	}
	encoded, err := json.Marshal(settings)
	if err != nil {
		return nil, err
	}
	args := []string{"--no-server", "--sandbox", "--disable-slash-commands", "--settings", string(encoded), "--input-format", "stream-json", "--output-format", "stream-json"}
	if req.SessionID != "" {
		args = append(args, "--conversation", req.SessionID)
	}
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Dir, cmd.Env = dir, gemini.CommandEnv()
	// On Windows, also give the CLI's hook processes a hidden console
	// to inherit. Detaching the parent alone lets child consoles appear.
	executil.UseHiddenConsole(cmd)
	cmd.WaitDelay = 3 * time.Second
	p.cmd = cmd
	p.in, err = cmd.StdinPipe()
	if err != nil {
		return nil, ErrUnavailable
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, ErrUnavailable
	}
	if err = cmd.Start(); err != nil {
		out.Close()
		return nil, ErrUnavailable
	}
	// A descendant can retain stdout after the CLI exits. Stop must release
	// the reader even if the child never closes its copy of the pipe.
	context.AfterFunc(ctx, func() { _ = out.Close() })
	p.wait = sync.OnceValue(cmd.Wait)
	p.stream = newOrchestratorStream(out)
	started = true
	return p, nil
}

func (p *orchestratorProcess) prompt(ctx context.Context, req Request, emit func(string) error, once bool) (string, TurnUsage, error) {
	var totals TurnUsage
	if len(req.Images) > 0 {
		return "", totals, orchestratorTextOnly
	}
	if len(req.MCPServers) > 0 && req.Permission == nil {
		return "", totals, ErrPermissionDenied
	}
	// Keep inputs off argv, the environment and the private hook files.
	var blocks []fields
	for _, text := range req.UserContext {
		blocks = append(blocks, fields{"type": "text", "text": text})
	}
	blocks = append(blocks, fields{"type": "text", "text": req.Prompt})
	data, err := json.Marshal(fields{"event": "user", "message": fields{"content": blocks}})
	if err != nil {
		return "", totals, err
	}

	h := &p.state
	h.mu.Lock()
	h.req, h.session, h.active, h.receipt, h.err = req, "", "", OrchestratorReceipt{}, nil
	h.mu.Unlock()
	defer func() { h.mu.Lock(); h.req = Request{}; h.mu.Unlock() }()
	// The CLI can fill stdout with its init event before reading stdin.
	// Drain both pipes concurrently and join the writer before reuse.
	written := make(chan error, 1)
	go func() {
		var failure error
		defer func() {
			if recover() != nil {
				failure = ErrDisconnected
			}
			if failure != nil {
				p.cancel()
			}
			written <- failure
		}()
		if n, err := p.in.Write(append(data, '\n')); err != nil {
			failure = ErrDisconnected
			if n == 0 && !once {
				failure = errStreamUnsent
			}
		}
		if once {
			_ = p.in.Close()
		}
	}()
	result, readErr := p.stream.read(req, &totals, func(text string) error {
		if err := h.verified(); err != nil {
			return err
		}
		return emit(text)
	})
	if readErr != nil {
		p.cancel()
	}
	writeErr := <-written
	receipt, roleErr := h.result(result)
	if ctx.Err() != nil {
		return "", totals, ctx.Err()
	}
	if writeErr != nil {
		return "", totals, writeErr
	}
	if roleErr != nil && roleErr != errProtocol {
		return "", totals, roleErr
	}
	if readErr != nil {
		return "", totals, readErr
	}
	if once && p.wait() != nil {
		return "", totals, ErrDisconnected
	}
	if roleErr != nil {
		return "", totals, roleErr
	}
	p.session = result
	if req.OnOrchestrator != nil {
		req.OnOrchestrator(receipt)
	}
	return result, totals, nil
}

// Per-turn totals come from print mode. The current window and occupancy
// come from the agent's passive usage_update after loading the same session.
// Do not send a prompt or select a model just to read this metadata.
func readOrchestratorUsage(ctx context.Context, binary, dir, id string, totals TurnUsage, send func(Usage)) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	c, err := open(ctx, binary, Request{Dir: dir, SessionID: id, CodexProfile: true})
	if err != nil {
		return
	}
	defer c.close()
	c.onUsage = func(u Usage) {
		if totals.TotalTokens > 0 {
			u.Turn = &totals
		}
		send(u)
	}
	for {
		select {
		case <-ctx.Done():
			return
		case msg, ok := <-c.incoming:
			if !ok || len(msg.ID) > 0 {
				return
			}
			if msg.Method == "session/update" && msg.Params.SessionID == id && msg.Params.Update.SessionUpdate == "usage_update" {
				c.activity(msg)
				return
			}
		}
	}
}
