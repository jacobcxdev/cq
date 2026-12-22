package antigravity

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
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
	id, label := planner(req.Orchestrator.Planner)
	if label == "" || req.Model != id || req.Orchestrator.Executor != hydrogenHigh {
		return "", ErrModelUnavailable
	}
	if !req.CodexProfile || !filepath.IsAbs(req.Dir) {
		return "", ErrPermissionDenied
	}
	if len(req.Images) > 0 {
		return "", orchestratorTextOnly
	}
	if req.SessionID != "" && !sessionID.MatchString(req.SessionID) {
		return "", ErrSessionUnavailable
	}
	if binary == "" {
		var err error
		binary, err = gemini.Executable()
		if err != nil {
			return "", ErrUnavailable
		}
	}
	if !filepath.IsAbs(binary) {
		return "", ErrUnavailable
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := ensureCodexProfile(req.Dir); err != nil {
		return "", ErrPermissionDenied
	}
	parent := ctx
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	state := &orchestratorState{req: req}
	endpoint, closeServer, err := serveTurn(ctx, state.handler)
	if err != nil {
		return "", err
	}
	defer closeServer()
	// Scope the hook and ephemeral MCP address to this invocation only.
	// Resuming via --conversation restores agy's own state, not old endpoints.
	dir, err := os.MkdirTemp(req.Dir, "orchestrator-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	if err := prepareOrchestrator(dir, endpoint, req); err != nil {
		return "", err
	}
	settings := fields{
		"model":        "Orchestrator (Carbon)",
		"orchestrator": fields{"planner": label, "executor": "Gemini Hydrogen (High)"},
		"agentMode":    "", "allowNonWorkspaceAccess": false,
		"permissions": fields{"allow": []string{"mcp(cq/*)"}, "deny": []string{"command(*)", "write_file(*)", "read_file(*)", "read_url(*)", "execute_url(*)", "download_url(*)"}},
	}
	encoded, err := json.Marshal(settings)
	if err != nil {
		return "", err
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
	// Keep inputs off argv, the environment and the private hook files.
	var blocks []fields
	for _, text := range req.UserContext {
		blocks = append(blocks, fields{"type": "text", "text": text})
	}
	blocks = append(blocks, fields{"type": "text", "text": req.Prompt})
	data, err := json.Marshal(fields{"event": "user", "message": fields{"content": blocks}})
	if err != nil {
		return "", err
	}
	cmd.Stdin = bytes.NewReader(append(data, '\n'))
	cmd.WaitDelay = 3 * time.Second
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return "", ErrUnavailable
	}
	if err = cmd.Start(); err != nil {
		stdout.Close()
		return "", ErrUnavailable
	}
	// A child can inherit stdout and outlive the CLI. Stop must also
	// unblock the scanner in that case.
	defer context.AfterFunc(ctx, func() { _ = stdout.Close() })()
	// Read only this invocation's stream. A missing or incorrect role
	// must never put an unverified response in the user's chat.
	var totals TurnUsage
	result, readErr := readOrchestrator(stdout, req, &totals, func(text string) error {
		if err := state.verified(); err != nil {
			return err
		}
		return emit(text)
	})
	if readErr != nil {
		cancel()
	}
	waitErr := cmd.Wait()
	receipt, roleErr := state.result(result)
	if err := parent.Err(); err != nil {
		return "", err
	}
	if roleErr != nil && roleErr != errProtocol {
		return "", roleErr
	}
	if readErr != nil {
		return "", readErr
	}
	if waitErr != nil {
		return "", ErrDisconnected
	}
	if roleErr != nil {
		return "", roleErr
	}
	if req.OnOrchestrator != nil {
		req.OnOrchestrator(receipt)
	}
	if req.OnUsage != nil {
		readOrchestratorUsage(ctx, binary, req.Dir, result, totals, req.OnUsage)
	}
	return result, nil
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
