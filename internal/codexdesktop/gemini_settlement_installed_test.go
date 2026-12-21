package codexdesktop

import (
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/antigravity"
)

// Codex owns the terminal session after the initial ACP task and its
// per-turn tool server are gone. The next turn must use the same session.
func TestGeminiInstalledCommandAfterTurn(t *testing.T) {
	exe := os.Getenv("CQ_DOTS_HARNESS_INSTALLED_CODEX")
	if !filepath.IsAbs(exe) {
		t.Skip("requires the installed Codex app server")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	g := testGemini(t)
	receipt := rand.Text()
	var terminal atomic.Int64
	g.run = func(ctx context.Context, _ string, req antigravity.Request, emit func(string) error) (string, error) {
		if strings.HasSuffix(req.Prompt, "begin") {
			command := `printf 'ready\n'; read -r code && printf 'received-%s\n' "$code"`
			if runtime.GOOS == "windows" {
				command = "Write-Output ready; $code = Read-Host; Write-Output ('received-' + $code)"
			}
			out, err := geminiFixtureCall(ctx, req, "exec_command", map[string]any{
				"cmd": command, "tty": true, "login": false, "yield_time_ms": 3000,
			})
			match := regexp.MustCompile(`(?i)session ID ([0-9]+)`).FindStringSubmatch(out)
			if err != nil || len(match) != 2 || !strings.Contains(out, "ready") {
				t.Errorf("missing native terminal: %s, %v", out, err)
				return "", fmt.Errorf("missing terminal")
			}
			id, err := strconv.ParseInt(match[1], 10, 64)
			if err != nil || !terminal.CompareAndSwap(0, id) {
				return "", fmt.Errorf("unexpected terminal")
			}
			return "parent", emit("waiting")
		}
		if req.SessionID != "parent" || !strings.HasSuffix(req.Prompt, "continue") {
			return "", fmt.Errorf("lost parent")
		}
		line := receipt + "\n"
		if runtime.GOOS == "windows" {
			line = receipt + "\r"
		}
		out, err := geminiFixtureCall(ctx, req, "write_stdin", map[string]any{
			"session_id": terminal.Load(), "chars": line, "yield_time_ms": 2000,
		})
		if err != nil || strings.Count(out, "received-"+receipt) != 1 {
			t.Errorf("incorrect terminal continuation: %s, %v", out, err)
			return "", fmt.Errorf("missing terminal receipt")
		}
		return "parent", emit("finished")
	}
	rpc, finish := geminiInstalledBridgeWithAgent(t, ctx, geminiCommandHome(t), exe, "http://127.0.0.1:1", g)
	defer finish()
	id := cloudThreadID(rpc.call("thread/start", map[string]any{"model": geminiPrefix + "gemini-4-neon", "cwd": t.TempDir(), "permissions": ":read-only", "approvalPolicy": "never"}))
	for _, text := range []string{"begin", "continue"} {
		rpc.call("turn/start", map[string]any{"threadId": id, "effort": "low", "input": []map[string]string{{"type": "text", "text": text}}})
		for {
			ev := rpc.next()
			if ev.Method != "turn/completed" {
				continue
			}
			turn := cloudHarnessObject(cloudHarnessObject(ev.Params)["turn"])
			if cloudHarnessString(turn, "status") != "completed" {
				t.Fatalf("failed stage %s", text)
			}
			break
		}
	}
}

// Native V2 children outlive the parent's turn. Subsequent assignments
// must bind to their original child, with exactly one owner per task.
func TestGeminiInstalledChildrenAfterTurn(t *testing.T) {
	exe := os.Getenv("CQ_DOTS_HARNESS_INSTALLED_CODEX")
	if !filepath.IsAbs(exe) {
		t.Skip("requires the installed Codex app server")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 35*time.Second)
	defer cancel()
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte("[features]\nmulti_agent_v2=true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	g := testGemini(t)
	ready, release := make(chan struct{}, 2), make(chan struct{})
	stopped := make(chan struct{})
	var runs [2]atomic.Int32
	names := []string{"alpha", "beta"}
	g.run = func(ctx context.Context, _ string, req antigravity.Request, emit func(string) error) (string, error) {
		for i, name := range names {
			if strings.HasSuffix(req.Prompt, "job "+name) {
				if runs[i].Add(1) != 1 {
					return "", fmt.Errorf("child replayed")
				}
				ready <- struct{}{}
				select {
				case <-release:
					return name, emit(name + " result")
				case <-ctx.Done():
					return "", ctx.Err()
				}
			}
		}
		switch {
		case strings.HasSuffix(req.Prompt, "begin"):
			for _, name := range names {
				out, err := geminiFixtureCall(ctx, req, "spawn_agent", map[string]any{"task_name": name, "message": "job " + name, "fork_turns": "none"})
				if err != nil || !strings.Contains(out, "/"+name) {
					t.Errorf("spawn %s: %s %v", name, out, err)
					return "", fmt.Errorf("spawn failed")
				}
			}
			for range names {
				select {
				case <-ready:
				case <-ctx.Done():
					return "", ctx.Err()
				}
			}
			return "parent", emit("both started")
		case strings.HasSuffix(req.Prompt, "pause alpha"):
			if req.SessionID != "alpha" || runs[0].Add(1) != 2 {
				return "", fmt.Errorf("lost first child assignment")
			}
			ready <- struct{}{}
			<-ctx.Done()
			close(stopped)
			return "", ctx.Err()
		case strings.HasSuffix(req.Prompt, "stop"):
			late, err := geminiFixtureCall(ctx, req, "list_agents", map[string]any{})
			if err != nil || strings.Count(late, "alpha result") != 1 || strings.Count(late, "beta result") != 1 {
				t.Errorf("missing late completions %v: %.240s", err, late)
				return "", fmt.Errorf("missing late completions")
			}
			if _, err := geminiFixtureCall(ctx, req, "followup_task", map[string]any{"target": "/root/alpha", "message": "pause alpha"}); err != nil {
				return "", err
			}
			select {
			case <-ready:
			case <-ctx.Done():
				return "", ctx.Err()
			}
			if _, err := geminiFixtureCall(ctx, req, "interrupt_agent", map[string]any{"target": "/root/alpha"}); err != nil {
				t.Errorf("interrupting child: %v", err)
				return "", err
			}
			select {
			case <-stopped:
				return "parent", emit("stopped")
			case <-ctx.Done():
				return "", ctx.Err()
			}
		case strings.HasSuffix(req.Prompt, "resume alpha"):
			if req.SessionID != "alpha" || runs[0].Add(1) != 3 {
				return "", fmt.Errorf("lost child session")
			}
			return "alpha", emit("alpha resumed")
		case strings.HasSuffix(req.Prompt, "continue"):
			if req.SessionID != "parent" {
				return "", fmt.Errorf("lost parent")
			}
			out, err := geminiFixtureCall(ctx, req, "followup_task", map[string]any{"target": "/root/alpha", "message": "resume alpha"})
			if err != nil {
				t.Errorf("followup failed: %s %v", out, err)
				return "", err
			}
			for range 3 {
				out, err = geminiFixtureCall(ctx, req, "wait_agent", map[string]any{"timeout_ms": 10000})
				if err != nil {
					return "", err
				}
				if strings.Contains(out, "alpha resumed") {
					return "parent", emit("received follow-up")
				}
			}
		}
		t.Errorf("unexpected input for session %q", req.SessionID)
		return "", fmt.Errorf("unexpected input")
	}
	rpc, finish := geminiInstalledBridgeWithAgent(t, ctx, home, exe, "http://127.0.0.1:1", g)
	defer finish()
	id := cloudThreadID(rpc.call("thread/start", map[string]any{"model": geminiPrefix + "gemini-4-neon", "cwd": t.TempDir(), "permissions": ":read-only", "approvalPolicy": "never"}))
	for _, text := range []string{"begin", "stop", "continue"} {
		rpc.call("turn/start", map[string]any{"threadId": id, "effort": "low", "input": []map[string]string{{"type": "text", "text": text}}})
		children := map[string]bool{}
		settled := false
		for {
			ev := rpc.next()
			params := cloudHarnessObject(ev.Params)
			thread := cloudHarnessString(params, "threadId")
			if ev.Method != "turn/completed" {
				continue
			}
			status := cloudHarnessString(cloudHarnessObject(params["turn"]), "status")
			want := "completed"
			if text == "stop" && thread != id {
				want = "interrupted"
			}
			if status != want {
				t.Fatalf("stage=%s, parent=%t, status=%s", text, thread == id, status)
			}
			if thread == id {
				if settled {
					t.Fatal("parent replayed")
				}
				settled = true
				if text == "begin" {
					close(release)
				}
			} else {
				if text == "begin" && !settled {
					t.Fatal("child finished before parent")
				}
				children[thread] = true
			}
			if settled && (text == "begin" && len(children) == 2 || text != "begin" && len(children) == 1) {
				break
			}
		}
	}
	if runs[0].Load() != 3 || runs[1].Load() != 1 {
		t.Fatal("unexpected child execution count")
	}
}
