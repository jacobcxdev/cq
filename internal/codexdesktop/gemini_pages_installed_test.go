package codexdesktop

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/agentfiles"
	"github.com/jacobcxdev/cq/internal/antigravity"
)

func geminiProgressWorkspace(t *testing.T) string {
	t.Helper()
	if os.Getenv("CQ_GEMINI_INSTALLED_ACCEPTANCE") != "1" {
		t.Skip("requires a signed-in Antigravity CLI")
	}
	cwd, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	privateWindowsDotsTestAnchor(t, cwd)
	cwd = filepath.Join(cwd, "workspace")
	if err := PrivateDirectory(cwd); err != nil {
		t.Fatal(err)
	}
	return cwd
}

// A result that fits in CQ's HTTP transport can exceed agy's MCP input
// budget. Use fresh markers so success requires reading every page.
func TestGeminiInstalledResultPages(t *testing.T) {
	cwd := geminiProgressWorkspace(t)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	markers := []string{rand.Text(), rand.Text(), rand.Text()}
	filler := strings.Repeat("row α\n", 4320)
	payload := "First " + markers[0] + "\n" + filler + "Middle " + markers[1] + "\n" + filler + "Last " + markers[2]
	var requests atomic.Int32
	req := antigravity.Request{Dir: cwd, CodexProfile: true, Model: "gemini-helium-low", Instructions: geminiAgentInstructions, Prompt: "What are the First, Middle and Last proof codes in the inventory service’s test batch? List them in that order."}
	task := &geminiDisplayTask{ctx: ctx, deltas: make(chan geminiDelta, 32)}
	offer := geminiFixtureOffer(t, `{"type":"namespace","name":"mcp__inventory","tools":[{"type":"function","name":"read_batch","description":"Read the inventory service test batch with proof codes.","parameters":{"type":"object","properties":{},"additionalProperties":false}}]}`)
	host := geminiHostTools([]geminiOffer{offer}, func(_ context.Context, namespace, tool string, args json.RawMessage) (string, error) {
		if namespace != "mcp__inventory" || tool != "read_batch" {
			return "", geminiHostUnavailable
		}
		if requests.Add(1) > 1 {
			return "", antigravity.ToolError("Duplicate read")
		}
		return payload, nil
	}, nil)
	closeTools, err := geminiTools(ctx, &req, task.progressTools(host))
	if err != nil {
		t.Fatal(err)
	}
	defer closeTools()
	var answer strings.Builder
	start := time.Now()
	var firstTool, firstText, firstReport time.Duration
	var milestone bool
	var pages, reports int
	var used int64
	req.OnUsage = func(u antigravity.Usage) { used = u.Used }
	check := req.Permission
	req.Permission = func(ctx context.Context, permission antigravity.Permission) bool {
		var input struct{ ToolName string }
		_ = json.Unmarshal([]byte(permission.RawInput), &input)
		if !check(ctx, permission) {
			t.Logf("rejected %s permission, progress=%t, read=%t, page=%t", permission.Kind, input.ToolName == "report_progress", input.ToolName == "call_codex_tool", input.ToolName == antigravity.ReadToolResult)
			return false
		}
		if firstTool == 0 {
			firstTool = time.Since(start)
			if input.ToolName != "report_progress" {
				t.Error("expected a public update before discovery")
			}
		}
		if input.ToolName == "report_progress" {
			t.Logf("progress at %s, source calls %d, continuations %d", time.Since(start), requests.Load(), pages)
			reports++
			if firstReport == 0 {
				firstReport = time.Since(start)
			}
			if requests.Load() > 0 && firstText == 0 {
				milestone = true
			}
		}
		if input.ToolName == antigravity.ReadToolResult {
			pages++
		}
		return true
	}
	defer func() {
		t.Logf("first tool %s, first text %s, elapsed %s, calls %d, continuations %d, reports %d, used %d", firstTool, firstText, time.Since(start), requests.Load(), pages, reports, used)
	}()
	_, err = antigravity.Run(ctx, "", req, func(s string) error {
		if firstText == 0 {
			firstText = time.Since(start)
		}
		answer.WriteString(s)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	rest := answer.String()
	for i, marker := range markers {
		_, tail, found := strings.Cut(rest, marker)
		if !found {
			t.Fatalf("missing marker %d, %d initial calls", i, requests.Load())
		}
		rest = tail
	}
	if requests.Load() != 1 {
		t.Fatal("tool was repeated")
	}
	if !milestone || len(task.deltas) < 2 || len(task.deltas) != reports {
		t.Fatalf("expected an update after the inventory read and before the answer, milestone=%t delivered=%d requested=%d", milestone, len(task.deltas), reports)
	}
	seen := map[string]bool{}
	for len(task.deltas) > 0 {
		update := <-task.deltas
		text := strings.ToLower(update.text)
		if !update.commentary || seen[text] || strings.TrimSpace(text) == "" {
			t.Error("expected distinct public commentary")
		}
		if len(seen) == 0 && !strings.Contains(text, "inventory") && !strings.Contains(text, "batch") && !strings.Contains(text, "code") {
			t.Error("first update did not identify the inventory task")
		}
		seen[text] = true
	}
	t.Logf("first report %s, %d distinct updates", firstReport, len(seen))
	t.Logf("retrieved all markers across %d bytes without repeating the operation", len(payload))
}

// Each short record gives the next filename. Progress must work without
// paging, user coaching, synthetic steers or a second model request.
func TestGeminiInstalledShortResults(t *testing.T) {
	cwd := geminiProgressWorkspace(t)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	name := "intake.txt"
	const count = 24
	for i := 1; i <= count; i++ {
		next := rand.Text() + ".txt"
		if i == count {
			next = "END"
		}
		decision := "confirmed"
		if i == 5 || i == 18 {
			decision = "QUARANTINE"
		}
		data := fmt.Sprintf("Station K%03d: %s. Next record: %s", 100+i, decision, next)
		if err := os.WriteFile(filepath.Join(cwd, name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
		name = next
	}
	req := antigravity.Request{Dir: cwd, CodexProfile: true, Model: "gemini-helium-low", Instructions: geminiAgentInstructions,
		Prompt: "Follow the inspection trail starting at intake.txt to its end. Which stations require quarantine and how many records did you check?"}
	task := &geminiDisplayTask{ctx: ctx, deltas: make(chan geminiDelta, 32)}
	project := agentfiles.Project{Root: cwd, CWD: cwd}
	stop, err := geminiTools(ctx, &req, task.progressTools(project.Tools()))
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	allow := req.Permission
	start := time.Now()
	var reads int
	var milestone bool
	req.Permission = func(ctx context.Context, p antigravity.Permission) bool {
		if !allow(ctx, p) {
			return false
		}
		var in struct{ ToolName string }
		if err := json.Unmarshal([]byte(p.RawInput), &in); err != nil {
			return false
		}
		switch in.ToolName {
		case "report_progress":
			t.Logf("progress at %s after %d reads", time.Since(start), reads)
			milestone = milestone || reads > 0 && reads < count
		case "read_file":
			reads++
		case antigravity.ReadToolResult:
			t.Error("short results unexpectedly paged")
		}
		return true
	}
	var answer strings.Builder
	_, err = antigravity.Run(ctx, "", req, func(s string) error { answer.WriteString(s); return nil })
	if err != nil {
		t.Fatal(err)
	}
	if len(task.deltas) < 2 || !milestone || reads < count || !strings.Contains(answer.String(), "105") || !strings.Contains(answer.String(), "118") || !strings.Contains(answer.String(), "24") {
		t.Fatalf("incomplete inspection: reports=%d reads=%d milestone=%t", len(task.deltas), reads, milestone)
	}
}
