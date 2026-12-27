package codexdesktop

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jacobcxdev/cq/internal/antigravity"
)

func TestGeminiActivityRequiresLiveSelection(t *testing.T) {
	g := testGemini(t)
	var out bytes.Buffer
	const model = geminiPrefix + "gemini-helium"
	g.threads = map[string]geminiThread{"A": {model: model, turn: "current", ticket: "ticket", provider: "openai"}}
	turn := geminiTurn{g: g, b: &cloudBridge{ctx: t.Context(), output: &out}, thread: "A", turn: "current"}
	turn.usageFor("gemini-helium-low")(antigravity.Usage{Used: 997, Size: 1000, Turn: &antigravity.TurnUsage{TotalTokens: 1050}})
	out.Reset()
	receive, finish := turn.activityFor("gemini-helium-low")
	step := antigravity.Activity{Kind: "plan", Plan: []antigravity.PlanEntry{{Content: "Check status", Status: "in_progress"}}}
	receive(step)
	receive(antigravity.Activity{Kind: "notice", Notice: "Capacity low"})
	if !strings.Contains(out.String(), "turn/plan/updated") || !strings.Contains(out.String(), "inProgress") || !strings.Contains(out.String(), "Capacity low") {
		t.Fatalf("missing public updates: %s", out.String())
	}
	out.Reset()
	a := antigravity.Activity{Kind: "compaction", Status: "in_progress", ID: "provider-owned"}
	receive(a)
	a.Status = "completed"
	receive(a)
	lines := bytes.Split(bytes.TrimSpace(out.Bytes()), []byte("\n"))
	if len(lines) != 2 || strings.Contains(out.String(), a.ID) {
		t.Fatalf("invalid compact events %s", out.String())
	}
	var id string
	for i, line := range lines {
		var event struct {
			Method string
			Params struct{ Item struct{ ID, Type string } }
		}
		if json.Unmarshal(line, &event) != nil || event.Method != []string{"item/started", "item/completed"}[i] || event.Params.Item.Type != "contextCompaction" || event.Params.Item.ID == "" || i > 0 && event.Params.Item.ID != id {
			t.Fatalf("event %s", line)
		}
		id = event.Params.Item.ID
	}
	if u := g.threads["A"].usage; u.due(0) || u.Last.Tokens != 0 || u.Total.Tokens != 1050 {
		t.Fatalf("stale meter %+v", u)
	}
	turn.usageFor("gemini-helium-low")(antigravity.Usage{Used: 230, Size: 1000})
	if g.threads["A"].usage.Last.Tokens != 230 {
		t.Fatal("fresh reading ignored")
	}
	out.Reset()
	long := strings.Repeat("界", 520)
	receive(antigravity.Activity{Kind: "notice", Notice: long})
	receive(antigravity.Activity{Kind: "plan", Plan: []antigravity.PlanEntry{{Content: long, Status: "completed"}}})
	if strings.Count(out.String(), long) != 2 {
		t.Error("lost a long notice or plan entry")
	}
	out.Reset()
	receive(antigravity.Activity{Kind: "notice", Notice: "  "})
	receive(antigravity.Activity{Kind: "plan", Plan: []antigravity.PlanEntry{{Content: "  ", Status: "completed"}}})
	receive(antigravity.Activity{Kind: "plan", Plan: []antigravity.PlanEntry{{Content: "check", Status: "unknown"}}})
	other, _ := turn.activityFor("gemini-carbon-low")
	other(step)
	if out.Len() != 0 {
		t.Fatalf("invalid activity %s", out.String())
	}
	receive(antigravity.Activity{Kind: "compaction", ID: "orphan", Status: "in_progress"})
	g.threads["A"] = geminiThread{model: model, turn: "next", ticket: "next"}
	finish()
	finish()
	if strings.Count(out.String(), "item/completed") != 1 {
		t.Fatal("interrupted indicator not closed exactly once")
	}
	out.Reset()
	receive(step)
	receive(a)
	if out.Len() != 0 {
		t.Fatalf("stale or invalid activity %s", out.String())
	}
}

func TestGeminiCancellationPreservesQueuedInput(t *testing.T) {
	d := &geminiDisplay{}
	task := &geminiDisplayTask{}
	task.steering.input = make(chan antigravity.Steer, 1)
	task.steering.input <- antigravity.Steer{Prompt: "held"}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if d.nextSteer(ctx, task) != nil || len(task.steering.input) != 1 {
		t.Fatal("consumed queued input after Stop")
	}
}

func TestGeminiQuietTurnCaptions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		task := &geminiDisplayTask{ctx: t.Context(), deltas: make(chan geminiDelta, 1)}
		if !task.showCaption("Read current inventory") || task.showCaption("Update inventory") {
			t.Fatal("expected the first caption only")
		}
		time.Sleep(50 * time.Second)
		if err := task.commentary(t.Context(), "The invoice matches."); err != nil {
			t.Fatal(err)
		}
		if d := <-task.deltas; !d.commentary || d.text != "The invoice matches." {
			t.Fatal("explicit progress was suppressed")
		}
		time.Sleep(15 * time.Second)
		if task.showCaption("Verify inventory") {
			t.Fatal("caption ignored recent public progress")
		}
		time.Sleep(45 * time.Second)
		if task.showCaption("Read current inventory") || !task.showCaption("Verify inventory") {
			t.Fatal("expected a distinct caption after a quiet minute")
		}
	})
}

func TestGeminiSlowLocalToolProgress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var buf bytes.Buffer
		task := &geminiDisplayTask{ctx: t.Context(), actions: make(chan *geminiAction, 1)}
		turn := geminiTurn{b: &cloudBridge{ctx: t.Context(), output: &buf}, thread: "test", turn: "turn", display: task}
		finish := turn.observeTool(t.Context(), "read_file", json.RawMessage(`{"path":"private"}`))
		action := <-task.actions
		time.Sleep(135 * time.Second)
		action.result <- geminiToolOutput{}
		finish(json.RawMessage(`{"content":[{"type":"text","text":"private"}]}`))
		time.Sleep(2 * time.Minute)
		s := buf.String()
		if strings.Count(s, "item/mcpToolCall/progress") != 2 || strings.Count(s, action.id) != 2 || strings.Contains(s, "private") ||
			!strings.Contains(s, `"message":"1m0s"`) || !strings.Contains(s, `"message":"2m0s"`) || strings.Contains(s, "agentMessage") {
			t.Fatalf("incorrect progress %s", s)
		}
	})
}
