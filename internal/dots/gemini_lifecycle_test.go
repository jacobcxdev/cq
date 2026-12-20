package dots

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
	g.threads = map[string]geminiThread{"A": {model: model, turn: "current", ticket: "ticket", provider: geminiProvider}}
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
	receive(antigravity.Activity{Kind: "notice", Notice: "access_token=invalid"})
	receive(antigravity.Activity{Kind: "plan", Plan: []antigravity.PlanEntry{{Content: "token=invalid", Status: "completed"}}})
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
		t.Fatalf("stale or sensitive activity %s", out.String())
	}
}

func TestGeminiPlanAsyncQuestionsAndCancellation(t *testing.T) {
	offers := []geminiOffer{{Type: "function", Name: "request_user_input_async"}, {Type: "function", Name: "request_user_input_async_other"}, {Type: "function", Name: "update_plan"}, {Type: "namespace", Name: "untrusted", Tools: []geminiOffer{{Type: "function", Name: "request_user_input_async"}}}}
	got := geminiPlanOffers(offers)
	if len(got) != 2 || got[0].Name != "request_user_input_async" || got[1].Name != "update_plan" {
		t.Errorf("missing or expanded permissions: %+v", got)
	}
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

func TestGeminiSlowLocalToolProgress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var buf bytes.Buffer
		turn := geminiTurn{b: &cloudBridge{ctx: t.Context(), output: &buf}, thread: "test", turn: "turn"}
		tool := turn.observeTool(antigravity.Tool{Name: "read_file", Call: func(context.Context, json.RawMessage) (string, error) {
			time.Sleep(135 * time.Second)
			return "private", nil
		}})
		if _, err := tool.Call(t.Context(), json.RawMessage(`{"path":"private"}`)); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Minute)
		s := buf.String()
		if strings.Count(s, "item/mcpToolCall/progress") != 2 || strings.LastIndex(s, "item/mcpToolCall/progress") > strings.Index(s, "item/completed") || strings.Contains(s, "private") {
			t.Fatalf("incorrect progress %s", s)
		}
	})
}
