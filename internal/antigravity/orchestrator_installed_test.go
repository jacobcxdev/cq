package antigravity

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Exercises real role handoff and a cold, tool-free follow-up. Record
// model names and counts only. Never depend on the model's self-description.
func TestOrchestratorInstalled(t *testing.T) {
	runInstalledOrchestrator(t, false)
}

func TestOrchestratorWarmInstalled(t *testing.T) {
	runInstalledOrchestrator(t, true)
}

func runInstalledOrchestrator(t *testing.T, warm bool) {
	requested := os.Getenv("CQ_TEST_ORCHESTRATOR_PLANNER")
	if requested == "" {
		t.Skip("set CQ_TEST_ORCHESTRATOR_PLANNER to an exact signed-in planner ID for live inference")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	workspace := profileWorkspace(t)
	models, err := Models(ctx, "", workspace)
	if err != nil {
		t.Fatal(err)
	}
	var selected OrchestratorVariant
	for _, pair := range OrchestratorVariants(models) {
		if pair.Planner == requested {
			selected = pair
		}
	}
	if selected.Planner == "" {
		t.Fatal("unavailable planner")
	}
	var writes, count atomic.Int32
	count.Store(15)
	receipt := rand.Text()
	tools := []Tool{
		{Name: "read_inventory", Description: "Read current inventory quantity and receipt", InputSchema: fields{"type": "object", "properties": fields{}}, Call: func(context.Context, json.RawMessage) (string, error) {
			return fmt.Sprintf("quantity %d, receipt %s", count.Load(), receipt), nil
		}},
		{Name: "update_inventory", Description: "Update current inventory quantity", InputSchema: fields{"type": "object", "properties": fields{"quantity": fields{"type": "integer"}}, "required": []string{"quantity"}}, Call: func(_ context.Context, raw json.RawMessage) (string, error) {
			var update struct{ Quantity int32 }
			if json.Unmarshal(raw, &update) != nil || update.Quantity != 18 {
				return "", ToolError("wrong quantity")
			}
			writes.Add(1)
			count.Store(update.Quantity)
			return "updated", nil
		}},
	}
	server, close, err := ServeTools(ctx, tools)
	if err != nil {
		t.Fatal(err)
	}
	defer close()
	id, _ := planner(selected.Planner)
	var proof OrchestratorReceipt
	var occupancy Usage
	req := Request{CodexProfile: true, Dir: workspace, Model: id, Orchestrator: selected, Instructions: "Use cq inventory tools only. Do not use any shell or filesystem tools.", Prompt: "Read current inventory, add three to the quantity, update it once and verify by reading it back. Answer only with the new quantity and the exact receipt.",
		MCPServers: []map[string]any{server}, ToolNames: []string{"read_inventory", "update_inventory"}, Permission: func(_ context.Context, p Permission) bool {
			var v struct{ ServerName, ToolName string }
			return json.Unmarshal([]byte(p.RawInput), &v) == nil && v.ServerName == "cq" && (v.ToolName == "read_inventory" || v.ToolName == "update_inventory")
		}, OnUsage: func(u Usage) { occupancy = u }, OnOrchestrator: func(r OrchestratorReceipt) { proof = r }}
	var runtime Runtime
	defer runtime.Close()
	run := Run
	var first *orchestratorProcess
	late := make(chan Usage, 2)
	if warm {
		if err := runtime.Prewarm(ctx, "", Request{CodexProfile: true, Dir: workspace, Model: id, Orchestrator: selected}); err != nil {
			t.Fatal(err)
		}
		first = runtime.stream
		run = runtime.Run
		req.OnDeferredUsage = func(u Usage) { late <- u }
	}
	for turn := range 2 {
		var output strings.Builder
		proof = OrchestratorReceipt{}
		occupancy = Usage{}
		start := time.Now()
		session, err := run(ctx, "", req, func(text string) error { output.WriteString(text); return nil })
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("turn %d, planner %s x%d, executor %s x%d", turn, proof.Planner, proof.PlannerCalls, proof.Executor, proof.ExecutorCalls)
		if warm {
			if runtime.stream != first || occupancy.Size != 0 {
				t.Fatal("lost warm process or blocked on usage")
			}
			t.Logf("public reply in %v", time.Since(start))
			select {
			case occupancy = <-late:
			case <-time.After(9 * time.Second):
				t.Fatal("no late meter")
			}
			t.Logf("with usage %v", time.Since(start))
		}
		if occupancy.Size <= 0 || occupancy.Used <= 0 || occupancy.Turn == nil {
			t.Fatalf("missing confirmed occupancy or totals: %+v", occupancy)
		}
		t.Logf("context %d/%d, turn %d", occupancy.Used, occupancy.Size, occupancy.Turn.TotalTokens)
		if proof.OrchestratorVariant != selected || proof.PlannerCalls == 0 || turn == 0 && proof.ExecutorCalls == 0 || writes.Load() != 1 || !strings.Contains(output.String(), receipt) || !strings.Contains(output.String(), "18") || turn == 1 && session != req.SessionID {
			t.Fatalf("unexpected session, roles, write count (%d) or receipt", writes.Load())
		}
		req.SessionID = session
		req.Prompt = "Repeat the same quantity and exact receipt. No tools."
		if warm {
			continue
		}
		req.MCPServers = nil
		req.ToolNames = nil
		req.Permission = nil
	}
}
