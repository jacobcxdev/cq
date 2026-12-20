package dots

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/antigravity"
)

// A result that fits in CQ's HTTP transport can exceed agy's MCP input
// budget. Use fresh markers so success requires reading every page.
func TestGeminiInstalledResultPages(t *testing.T) {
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
	var firstTool, firstText time.Duration
	var pages int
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
		}
		if input.ToolName == antigravity.ReadToolResult {
			pages++
		}
		return true
	}
	defer func() {
		t.Logf("first tool %s, first text %s, elapsed %s, calls %d, continuations %d, updates %d, used %d", firstTool, firstText, time.Since(start), requests.Load(), pages, len(task.deltas), used)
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
	t.Logf("retrieved all markers across %d bytes without repeating the operation", len(payload))
}
