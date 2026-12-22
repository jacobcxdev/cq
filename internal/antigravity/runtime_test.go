package antigravity

import (
	"context"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRuntimeACP(t *testing.T) {
	var r Runtime
	defer r.Close()
	dir := profileWorkspace(t)
	req := Request{Dir: dir, Model: testModel, CodexProfile: true}
	warm, cancel := context.WithCancel(t.Context())
	if err := r.Prewarm(warm, os.Args[0], req); err != nil {
		t.Fatal(err)
	}
	cancel()
	first := r.acp
	if first == nil || first.id != "" {
		t.Fatal("prewarm must not start a conversation")
	}
	run := func(task string) error {
		t.Helper()
		req.Prompt = task
		var b strings.Builder
		id, err := r.Run(t.Context(), os.Args[0], req, func(s string) error { b.WriteString(s); return nil })
		if err == nil {
			if id != "active" || b.String() != "hello world" {
				t.Fatal("reply contaminated or missing")
			}
			req.SessionID = id
		}
		return err
	}
	req.Instructions = "one"
	for range 2 {
		if err := run("ready"); err != nil {
			t.Fatal(err)
		}
		if r.acp != first {
			t.Fatal("did not reuse warm process")
		}
	}
	req.Instructions = "two"
	if err := run("ready"); err != nil || r.acp == first {
		t.Fatalf("instruction change did not reload session: %v", err)
	}
	if err := run("empty"); err == nil || r.acp != nil {
		t.Fatal("previous output masked empty turn")
	}
	if err := run("ready"); err != nil {
		t.Fatal(err)
	}
	if err := r.acp.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := run("ready"); err != nil {
		t.Fatalf("failed to recover dead process before next prompt: %v", err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(run("ready"), context.Canceled) {
		t.Fatal("closed runtime accepted work")
	}
}

func TestRuntimeStop(t *testing.T) {
	var r Runtime
	defer r.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	req := Request{Dir: profileWorkspace(t), Model: testModel, CodexProfile: true, Prompt: "cancel"}
	_, err := r.Run(ctx, os.Args[0], req, func(s string) error { cancel(); return nil })
	if !errors.Is(err, context.Canceled) || r.acp != nil {
		t.Fatalf("cancel: %v", err)
	}
}

func TestRuntimeOrchestrator(t *testing.T) {
	var r Runtime
	defer r.Close()
	req := Request{CodexProfile: true, Dir: profileWorkspace(t), SessionID: "existing", Model: "gemini-pro-orchestrator-opus-low", Orchestrator: OrchestratorVariant{Planner: "claude-opus-5-5-low", Executor: hydrogenHigh}, UserContext: []string{"rule-probe"}, Instructions: "instruction-probe"}
	run := func(name string) error {
		t.Helper()
		req.Prompt = name
		var count int
		req.OnOrchestrator = func(receipt OrchestratorReceipt) {
			count++
			if receipt.PlannerCalls != 1 || (receipt.ExecutorCalls == 1) != (name == "both") {
				t.Error("mixed role receipts")
			}
		}
		var out string
		session, err := r.Run(t.Context(), os.Args[0], req, func(text string) error { out += text; return nil })
		if err == nil && (count != 1 || session != req.SessionID || out != "answer") {
			t.Fatal("missing reply or role proof")
		}
		return err
	}
	if err := run("both"); err != nil {
		t.Fatal(err)
	}
	first := r.stream
	if err := run("planner"); err != nil || first != r.stream {
		t.Fatalf("lost reuse: %v", err)
	}
	req.Instructions += " updated"
	if err := run("planner"); err != nil || first == r.stream {
		t.Fatalf("stale instructions: %v", err)
	}
	if err := r.stream.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := r.stream.wait(); err == nil {
		t.Fatal("expected interrupted stream")
	}
	if err := run("planner"); err != nil {
		t.Fatalf("dead before submission: %v", err)
	}
	if err := run("dropped"); !errors.Is(err, ErrDisconnected) || r.stream != nil {
		t.Fatalf("ambiguous result: %v", err)
	}
	if raw, err := os.ReadFile(filepath.Join(req.Dir, "dispatch")); err != nil || string(raw) != "1" {
		t.Fatal("did not dispatch exactly once")
	}
	if err := run("both"); err != nil {
		t.Fatal(err)
	}
	if err := run("no-hooks"); !errors.Is(err, errProtocol) || r.stream != nil {
		t.Fatal("accepted stale role proof")
	}
}

func TestRuntimeACPPermissions(t *testing.T) {
	var r Runtime
	defer r.Close()
	req := Request{CodexProfile: true, Dir: profileWorkspace(t), Model: testModel, Instructions: "follow project rules", MCPServers: projectServer(), Prompt: "project", Images: []Image{{MIMEType: "image/png", Data: testPNG}}}
	run := func(ok bool) error {
		req.Permission = func(context.Context, Permission) bool { return ok }
		id, err := r.Run(t.Context(), os.Args[0], req, func(string) error { return nil })
		if err == nil {
			req.SessionID = id
		}
		return err
	}
	if err := run(true); err != nil {
		t.Fatal(err)
	}
	if err := run(false); !errors.Is(err, ErrPermissionDenied) {
		t.Fatalf("stale permission: %v", err)
	}
}

func TestRuntimeACPInstalled(t *testing.T) {
	if os.Getenv("CQ_GEMINI_INSTALLED_ACCEPTANCE") != "1" {
		t.Skip("uses signed-in Helium for two turns in a disposable workspace")
	}
	var r Runtime
	defer r.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	req := Request{CodexProfile: true, Dir: profileWorkspace(t), Model: "gemini-helium-low"}
	start := time.Now()
	if err := r.Prewarm(ctx, "", req); err != nil {
		t.Fatal(err)
	}
	first := r.acp
	t.Logf("initialised in %v", time.Since(start))
	marker := rand.Text()
	req.Prompt = "Repeat this booking code exactly, with no other text. " + marker
	req.Instructions = "Answer the user directly. No tools."
	for turn := range 2 {
		start = time.Now()
		var output strings.Builder
		var usage Usage
		req.OnUsage = func(u Usage) { usage = u }
		id, err := r.Run(ctx, "", req, func(s string) error { output.WriteString(s); return nil })
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("turn %d finished in %v, occupancy %d/%d", turn, time.Since(start), usage.Used, usage.Size)
		if strings.TrimSpace(output.String()) != marker || first != r.acp || id == "" || turn == 1 && id != req.SessionID || usage.Size <= 0 || usage.Used <= 0 {
			t.Fatal("missing recall, changed session or missing meter")
		}
		req.SessionID = id
		req.Prompt = "What was the previous booking code? Reply with the exact code alone."
	}
}

func TestRuntimeConfigOnlyRechecksBeforeDispatch(t *testing.T) {
	session := configSession("gemini-neon", "default", "low")
	for _, connected := range []bool{false, true} {
		replies := []string{session}
		if connected {
			replies = append(replies, session)
		}
		c, wire, err := configClient(t, "", replies...)
		if err != nil {
			t.Fatal(err)
		}
		wire.Reset()
		r := Runtime{acp: c, stop: func() {}}
		err = r.prepareACP(t.Context(), Request{Model: "gemini-neon-low", SessionID: c.id}, false)
		if (err == nil) != connected || !strings.Contains(wire.String(), "session/set_config_option") || strings.Contains(wire.String(), "session/prompt") {
			t.Fatalf("connected=%v, err=%v, preflight=%s", connected, err, wire)
		}
	}
}
