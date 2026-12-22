package codexdesktop

import (
	"context"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/antigravity"
)

func TestGeminiResumeTrigger(t *testing.T) {
	for _, tc := range []struct {
		trigger, input string
		valid          bool
	}{
		{"resume_interrupted_task", "[]", true},
		{"composer", "[]", false},
		{"", "[]", false},
		{"resume_interrupted_task", "null", false},
		{"resume_interrupted_task", `[{"type":"text","text":"  "}]`, false},
	} {
		p := cloudMessage{"turnTrigger": cloudHarnessRaw(tc.trigger), "input": []byte(tc.input)}
		task, err := geminiTurnInput(p)
		if tc.valid != (err == nil) || tc.valid && task.Prompt == "" {
			t.Errorf("trigger=%q input=%s error=%v", tc.trigger, tc.input, err)
		}
	}
}

// The native Resume button submits no new user text. Interrupt the provider,
// then reopen the same history with a new bridge before pressing Resume.
func TestGeminiInstalledResumeInterruptedTask(t *testing.T) {
	exe := os.Getenv("CQ_DOTS_HARNESS_INSTALLED_CODEX")
	if !filepath.IsAbs(exe) {
		t.Skip("requires installed Codex")
	}
	for _, tc := range []struct{ prior, image bool }{{false, false}, {true, false}, {false, true}, {true, true}} {
		prior := tc.prior
		name := "first-turn"
		if prior {
			name = "existing-session"
		}
		if tc.image {
			name += "-image"
		}
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
			defer cancel()
			seen := make(chan antigravity.Request, 4)
			const marker = "UNFINISHED_FIXTURE"
			const png = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+jRZkAAAAASUVORK5CYII="
			model := geminiPrefix + "gemini-pro-orchestrator-neon"
			local := filepath.Join(home, "fixture.png")
			if tc.image {
				model = geminiPrefix + "gemini-4-neon"
				data, err := base64.StdEncoding.DecodeString(png)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(local, data, 0600); err != nil {
					t.Fatal(err)
				}
			}
			open := func(interrupt bool) (*harnessInstalledRPC, func()) {
				g := testGemini(t)
				g.models = func(context.Context, string, string) ([]antigravity.Model, error) {
					return []antigravity.Model{
						{ID: "gemini-pro-orchestrator", Name: "Orchestrator (Carbon)"},
						{ID: "gemini-pro-orchestrator-neon", Name: "Orchestrator (Neon)"},
						{ID: "gemini-4-neon-xhigh", Name: "Gemini Neon (XHigh)"},
						{ID: "gemini-4-hydrogen-high", Name: "Gemini Hydrogen (High)"},
					}, nil
				}
				g.run = func(c context.Context, _ string, r antigravity.Request, emit func(string) error) (string, error) {
					seen <- r
					if interrupt && strings.Contains(r.Prompt, marker) {
						<-c.Done()
						return "", c.Err()
					}
					return "session", emit("fixture response")
				}
				return geminiInstalledBridgeWithAgent(t, ctx, home, exe, "http://127.0.0.1:1", g)
			}
			rpc, finish := open(true)
			defer func() { finish() }()
			id := cloudThreadID(rpc.call("thread/start", map[string]any{"model": model, "cwd": home, "permissions": ":read-only", "approvalPolicy": "never"}))
			wait := func(want string) {
				t.Helper()
				for {
					ev := rpc.next()
					if ev.Method != "turn/completed" {
						continue
					}
					if got := cloudHarnessString(cloudHarnessObject(cloudHarnessObject(ev.Params)["turn"]), "status"); got != want {
						t.Fatalf("status %q, want %q", got, want)
					}
					return
				}
			}
			start := func(text string) string {
				input := []map[string]string{{"type": "text", "text": text}}
				if tc.image {
					input = append(input, map[string]string{"type": "image", "url": "data:image/png;base64," + png})
					input = append(input, map[string]string{"type": "localImage", "path": local})
				}
				reply := cloudHarnessObject(rpc.call("turn/start", map[string]any{"threadId": id, "effort": "xhigh", "input": input}))
				return cloudHarnessString(cloudHarnessObject(reply["turn"]), "id")
			}
			if prior {
				start("COMPLETED_FIXTURE")
				wait("completed")
				if len(seen) != 1 {
					t.Fatal("missing initial request")
				}
				<-seen
			}
			turn := start(marker)
			select {
			case req := <-seen:
				if tc.image && (len(req.Images) != 2 || req.Images[0].Data != png || req.Images[1].Data != png) {
					t.Fatal("missing initial image")
				}
			case <-ctx.Done():
				t.Fatal("missing interrupted request")
			}
			rpc.call("turn/interrupt", map[string]any{"threadId": id, "turnId": turn})
			wait("interrupted")
			finish()
			rpc, finish = open(false)
			rpc.call("thread/resume", map[string]string{"threadId": id})
			rpc.call("turn/start", map[string]any{"threadId": id, "input": []any{}, "turnTrigger": "resume_interrupted_task"})
			wait("completed")
			if len(seen) != 1 {
				t.Fatal("resume request missing or repeated")
			}
			got := <-seen
			if strings.Count(got.Prompt, marker) != 1 || strings.Contains(got.Prompt, "COMPLETED_FIXTURE") || (got.SessionID == "session") != prior {
				t.Error("resume lost unfinished work or replayed confirmed history")
			}
			if tc.image {
				if len(got.Images) != 2 || got.Images[0].Data != png || got.Images[1].Data != png {
					t.Error("resume lost or duplicated the interrupted image")
				}
			} else if got.Orchestrator.Planner != "gemini-4-neon-xhigh" || got.Orchestrator.Executor != "gemini-4-hydrogen-high" {
				t.Fatal("changed orchestrator selection")
			}
		})
	}
}
