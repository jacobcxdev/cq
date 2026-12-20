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
	req := antigravity.Request{Dir: cwd, CodexProfile: true, Model: "gemini-helium-low", Instructions: geminiAgentInstructions, Prompt: "Call read_batch exactly once. Retrieve its entire result via the continuation tool until no cursor remains. Return the three proof codes labelled First, Middle and Last exactly in that order. Do not run other tools."}
	closeTools, err := geminiTools(ctx, &req, []antigravity.Tool{{
		Name: "read_batch", Description: "Read the test batch with proof codes.", InputSchema: map[string]any{"type": "object", "properties": map[string]any{}}, Call: func(context.Context, json.RawMessage) (string, error) {
			if requests.Add(1) > 1 {
				return "", antigravity.ToolError("Duplicate read")
			}
			return payload, nil
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer closeTools()
	var answer strings.Builder
	_, err = antigravity.Run(ctx, "", req, func(s string) error { answer.WriteString(s); return nil })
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
