package codexdesktop

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/jacobcxdev/cq/internal/harness"
)

func TestCloudHarnessHeldGoalUntilConfigurationApplied(t *testing.T) {
	h, store, id, methods := cloudHarnessFailureFixture(t)
	thread := h.threads[id]
	thread.active, thread.activeTurnID = true, "current"
	goal := map[string]any{"threadId": id, "objective": "private goal objective", "status": "active", "createdAt": 1, "updatedAt": 2, "tokenBudget": nil, "tokensUsed": 10, "timeUsedSeconds": 1}
	base := h.b.local.input
	h.b.local.input = cloudTestWriter{write: func(raw []byte) (int, error) {
		request := cloudHarnessObject(raw)
		if request.method() != "thread/goal/get" && request.method() != "thread/goal/set" {
			if goal["status"] != "paused" && request.method() == "thread/unsubscribe" {
				t.Fatal("configuration reload raced automatic continuation")
			}
			return base.Write(raw)
		}
		*methods = append(*methods, request.method())
		if request.method() == "thread/goal/set" {
			params := cloudHarnessObject(request["params"])
			if len(params["objective"]) != 0 || len(params["tokenBudget"]) != 0 || cloudHarnessString(params, "origin") != "automatic" {
				t.Fatal("hold changed goal intent or budget")
			}
			if cloudHarnessString(params, "status") == "active" && !thread.minimal {
				t.Fatal("goal resumed before verified application")
			}
			goal["status"] = cloudHarnessString(params, "status")
			goal["updatedAt"] = 3
		}
		h.calls[string(request["id"])] <- cloudMessage{"result": cloudHarnessRaw(map[string]any{"goal": goal})}
		return len(raw), nil
	}}
	if err := h.reconcile(id, "", ""); err != nil {
		t.Fatal(err)
	}
	if goal["status"] != "paused" || !thread.active || strings.Contains(strings.Join(*methods, ","), "thread/unsubscribe") {
		t.Fatalf("pending reload did not hold continuation safely: goal=%v active=%v methods=%v", goal["status"], thread.active, *methods)
	}
	receipt, err := store.Load(id)
	if err != nil || !strings.Contains(string(cloudHarnessRaw(receipt)), "goal_hold") || strings.Contains(string(cloudHarnessRaw(receipt)), "private goal objective") {
		t.Fatalf("hold recovery receipt unavailable or leaked objective: %v", err)
	}
	thread.active, thread.activeTurnID = false, ""
	if err := h.reconcile(id, "", ""); err != nil {
		t.Fatal(err)
	}
	if goal["status"] != "active" || !thread.minimal || thread.receiptState == "pending" || thread.receiptState == "failed" {
		t.Fatalf("goal not restored after application: goal=%v receipt=%s", goal["status"], thread.receiptState)
	}
	receipt, err = store.Load(id)
	if err != nil || strings.Contains(string(cloudHarnessRaw(receipt)), "goal_hold") || strings.Contains(strings.Join(receipt.Issues, ","), "native_goal_resume_pending") {
		t.Fatalf("completed hold retained recovery marker: %v", err)
	}
}

func TestCloudHarnessGoalHoldPendingInactiveAwaitedApplication(t *testing.T) {
	h, store, id, _, goal := cloudHarnessGoalFixture(t)
	if err := h.reconcile(id, "", ""); err != nil {
		t.Fatal(err)
	}
	thread := h.threads[id]
	thread.active, thread.activeTurnID = false, ""
	if thread.receiptState != "pending" {
		t.Fatalf("fixture did not retain pending application: %q", thread.receiptState)
	}
	if err := h.finishGoalHold(id, false); err != nil {
		t.Fatal(err)
	}
	receipt, err := store.Load(id)
	if err != nil || receipt.GoalHold == nil || goal["status"] != "paused" {
		t.Fatalf("inactive pending application resumed goal early: goal=%v marker=%#v err=%v", goal["status"], receipt.GoalHold, err)
	}
	thread.receiptState = "applied"
	if err := h.finishGoalHold(id, false); err != nil {
		t.Fatal(err)
	}
	receipt, err = store.Load(id)
	if err != nil || receipt.GoalHold != nil || goal["status"] != "active" {
		t.Fatalf("verified application did not release goal: goal=%v marker=%#v err=%v", goal["status"], receipt.GoalHold, err)
	}
}

func TestCloudHarnessActiveInventoryRefreshKeptAppliedGoal(t *testing.T) {
	h, store, id, methods, goal := cloudHarnessGoalFixture(t)
	thread := h.threads[id]
	thread.active, thread.activeTurnID = false, ""
	policy := harness.Policy{Version: 2, Enabled: true, Tasks: map[string]harness.Scope{id: {All: harness.Binding{Changes: harness.Changes{Default: harness.Disabled}}}}}
	h.b.deps.readHarnessPolicy = func() (harness.Policy, error) { return policy, nil }
	h.b.deps.readHarnessInventory = func(string) (harness.Inventory, error) { return harness.Inventory{}, nil }
	if err := h.reconcile(id, "", ""); err != nil {
		t.Fatal(err)
	}
	// This fixture does not model runtime attestation. Start from the
	// previously verified receipt whose refresh is under test.
	thread.runtimeIssues = nil
	if err := h.record(id, thread.selection, "applied"); err != nil {
		t.Fatal(err)
	}
	before := len(*methods)
	plan := thread.profilePlan.key
	thread.active, thread.activeTurnID, thread.profileRefresh = true, "automatic-next-turn", true
	if err := h.reconcile(id, "", ""); err != nil {
		t.Fatal(err)
	}
	receipt, err := store.Load(id)
	if err != nil || receipt.State != "applied" || receipt.GoalHold != nil || thread.profileRefresh || !thread.active || thread.activeTurnID != "automatic-next-turn" || thread.profilePlan.key != plan || goal["status"] != "active" {
		t.Fatalf("unchanged refresh displaced applied state or active goal: receipt=%#v refresh=%v active=%v goal=%v err=%v", receipt, thread.profileRefresh, thread.active, goal["status"], err)
	}
	for _, method := range (*methods)[before:] {
		if method != "config/read" {
			t.Fatalf("unchanged active refresh mutated native state: %v", (*methods)[before:])
		}
	}
}

func TestCloudHarnessActiveRecoveryDoesNotHoldGoalWithoutAppliedPlan(t *testing.T) {
	for _, alreadyHeld := range []bool{false, true} {
		name := "active_goal"
		if alreadyHeld {
			name = "stale_hold"
		}
		t.Run(name, func(t *testing.T) {
			h, store, id, methods, goal := cloudHarnessGoalFixture(t)
			thread := h.threads[id]
			policy := harness.Policy{Version: 2, Enabled: true, Tasks: map[string]harness.Scope{id: {All: harness.Binding{Changes: harness.Changes{Default: harness.Disabled}}}}}
			h.b.deps.readHarnessPolicy = func() (harness.Policy, error) { return policy, nil }
			h.b.deps.readHarnessInventory = func(string) (harness.Inventory, error) { return harness.Inventory{}, nil }
			selection := policy.Resolve(thread.model, thread.cwd, id)
			thread.plugins = []string{"manual@market"}
			receipt := harness.Receipt{Version: 1, ChatID: id, Mode: "full", State: "applied", Profile: selection.Profile, Source: selection.Source, Fingerprint: selection.Fingerprint, Model: thread.model, Cwd: thread.cwd, BaselinePlugins: thread.plugins, AppliedPlugins: thread.plugins}
			lease, err := store.Acquire(id)
			if err != nil {
				t.Fatal(err)
			}
			saveErr := store.Save(receipt)
			if err := errors.Join(saveErr, lease.Close()); err != nil {
				t.Fatal(err)
			}
			if alreadyHeld {
				if err := h.acquire(id); err != nil {
					t.Fatal(err)
				}
				if err := h.holdGoal(id, "old-broker"); err != nil {
					t.Fatal(err)
				}
			}
			before := len(*methods)
			if err := h.reconcile(id, "", ""); err != nil {
				t.Fatal(err)
			}
			receipt, err = store.Load(id)
			if err != nil || receipt.State != "pending" || receipt.GoalHold != nil || goal["status"] != "active" || !thread.active || thread.activeTurnID != "current" {
				t.Fatalf("recovery changed the active goal or turn: receipt=%#v goal=%v methods=%v err=%v", receipt, goal["status"], (*methods)[before:], err)
			}
			for _, method := range (*methods)[before:] {
				if method == "thread/unsubscribe" || method == "thread/resume" || method == "thread/settings/update" || method == "thread/goal/set" && !alreadyHeld {
					t.Fatalf("active recovery changed native state: %v", (*methods)[before:])
				}
			}
			thread.active, thread.activeTurnID = false, ""
			if err := h.reconcile(id, "", ""); err != nil {
				t.Fatal(err)
			}
			if thread.restorePlugins || thread.profilePlan == nil || thread.receiptState == "pending" || goal["status"] != "active" {
				t.Fatalf("recovery did not apply at idle: state=%s goal=%v", thread.receiptState, goal["status"])
			}
		})
	}
}

func TestCloudHarnessEquivalentPolicyEditDoesNotHoldActiveGoal(t *testing.T) {
	h, store, id, methods, goal := cloudHarnessGoalFixture(t)
	thread := h.threads[id]
	thread.active, thread.activeTurnID = false, ""
	policy := harness.Policy{Version: 2, Enabled: true, Tasks: map[string]harness.Scope{id: {All: harness.Binding{Changes: harness.Changes{Default: harness.Disabled}}}}}
	h.b.deps.readHarnessPolicy = func() (harness.Policy, error) { return policy, nil }
	h.b.deps.readHarnessInventory = func(string) (harness.Inventory, error) { return harness.Inventory{}, nil }
	if err := h.reconcile(id, "", ""); err != nil {
		t.Fatal(err)
	}
	before := len(*methods)
	previous := thread.profileFingerprint
	thread.active, thread.activeTurnID = true, "current"
	policy.Tasks[id] = harness.Scope{All: harness.Binding{Changes: harness.Changes{Default: harness.Disabled, MCP: map[string]harness.Decision{"absent": harness.Disabled}}}}
	if err := h.reconcile(id, "", ""); err != nil {
		t.Fatal(err)
	}
	receipt, err := store.Load(id)
	if err != nil || receipt.Fingerprint == previous || receipt.State == "pending" || receipt.GoalHold != nil || goal["status"] != "active" || thread.activeTurnID != "current" {
		t.Fatalf("equivalent policy edit changed goal or turn: receipt=%#v goal=%v err=%v", receipt, goal["status"], err)
	}
	if !slices.Equal((*methods)[before:], []string{"config/read"}) {
		t.Fatalf("equivalent policy edit used more than config discovery: %v", (*methods)[before:])
	}
}

func TestCloudHarnessChangedInventoryHeldGoalUntilIdle(t *testing.T) {
	h, store, id, methods, goal := cloudHarnessGoalFixture(t)
	thread := h.threads[id]
	thread.active, thread.activeTurnID = false, ""
	policy := harness.Policy{Version: 2, Enabled: true, Tasks: map[string]harness.Scope{id: {All: harness.Binding{Changes: harness.Changes{Default: harness.Disabled}}}}}
	inventory := harness.Inventory{}
	h.b.deps.readHarnessPolicy = func() (harness.Policy, error) { return policy, nil }
	h.b.deps.readHarnessInventory = func(string) (harness.Inventory, error) { return inventory, nil }
	if err := h.reconcile(id, "", ""); err != nil {
		t.Fatal(err)
	}
	before := len(*methods)
	plan := thread.profilePlan.key
	inventory.Capabilities = []harness.Capability{{Kind: harness.MCPKind, ID: "new", NativeID: "new", Available: true}}
	thread.active, thread.activeTurnID, thread.profileRefresh = true, "current", true
	if err := h.reconcile(id, "", ""); err != nil {
		t.Fatal(err)
	}
	receipt, err := store.Load(id)
	if err != nil || receipt.State != "pending" || receipt.GoalHold == nil || goal["status"] != "paused" || thread.profilePlan.key != plan {
		t.Fatalf("changed inventory did not hold continuation: receipt=%#v goal=%v err=%v", receipt, goal["status"], err)
	}
	for _, method := range (*methods)[before:] {
		if method == "thread/unsubscribe" || method == "thread/resume" || method == "thread/settings/update" {
			t.Fatalf("changed inventory reloaded active turn: %v", (*methods)[before:])
		}
	}
	thread.active, thread.activeTurnID = false, ""
	if err := h.reconcile(id, "", ""); err != nil {
		t.Fatal(err)
	}
	receipt, err = store.Load(id)
	if err != nil || receipt.GoalHold != nil || goal["status"] != "active" || thread.profilePlan.key == plan || receipt.State == "pending" || receipt.State == "failed" {
		t.Fatalf("idle refresh failed to apply and restore goal: receipt=%#v goal=%v err=%v", receipt, goal["status"], err)
	}
	// A later inventory change has the same policy fingerprint but needs its
	// own hold even if the native active notification raced restoration.
	thread.runtimeIssues = nil
	thread.active, thread.activeTurnID, thread.profileRefresh = true, "next", true
	inventory.Capabilities = append(inventory.Capabilities, harness.Capability{Kind: harness.MCPKind, ID: "another", NativeID: "another", Available: true})
	if err := h.reconcile(id, "", ""); err != nil {
		t.Fatal(err)
	}
	receipt, err = store.Load(id)
	if err != nil || receipt.GoalHold == nil || goal["status"] != "paused" {
		t.Fatalf("second inventory change reused completed hold: receipt=%#v goal=%v err=%v", receipt, goal["status"], err)
	}
}

func cloudHarnessGoalFixture(t *testing.T) (*cloudHarness, harness.Receipts, string, *[]string, map[string]any) {
	t.Helper()
	h, store, id, methods := cloudHarnessFailureFixture(t)
	h.threads[id].active, h.threads[id].activeTurnID = true, "current"
	h.threads[id].pluginsKnown = true
	goal := map[string]any{"threadId": id, "objective": "private objective", "status": "active", "createdAt": 1, "updatedAt": 2, "tokenBudget": nil}
	base := h.b.local.input
	h.b.local.input = cloudTestWriter{write: func(raw []byte) (int, error) {
		request := cloudHarnessObject(raw)
		if request.method() != "thread/goal/get" && request.method() != "thread/goal/set" {
			return base.Write(raw)
		}
		*methods = append(*methods, request.method())
		if request.method() == "thread/goal/set" {
			goal["status"] = cloudHarnessString(cloudHarnessObject(request["params"]), "status")
			goal["updatedAt"] = 3
		}
		h.calls[string(request["id"])] <- cloudMessage{"result": cloudHarnessRaw(map[string]any{"goal": goal})}
		return len(raw), nil
	}}
	return h, store, id, methods, goal
}

func TestCloudHarnessGoalResultRejectedInvalidNativeState(t *testing.T) {
	const id = "00000000-0000-0000-0000-000000000001"
	valid := map[string]any{"threadId": id, "objective": "private objective", "status": "active", "createdAt": 1, "updatedAt": 2, "tokenBudget": 1000}
	for _, test := range []struct {
		name   string
		mutate func(map[string]any)
	}{
		{"missing_goal", func(goal map[string]any) {}},
		{"wrong_thread", func(goal map[string]any) { goal["threadId"] = "00000000-0000-0000-0000-000000000002" }},
		{"unknown_status", func(goal map[string]any) { goal["status"] = "futureStatus" }},
		{"negative_budget", func(goal map[string]any) { goal["tokenBudget"] = -1 }},
	} {
		t.Run(test.name, func(t *testing.T) {
			goal := map[string]any{}
			for key, value := range valid {
				goal[key] = value
			}
			test.mutate(goal)
			result := cloudMessage{"goal": cloudHarnessRaw(goal)}
			if test.name == "missing_goal" {
				delete(result, "goal")
			}
			if _, err := cloudHarnessGoalResult(id, result); err == nil {
				t.Fatal("invalid native goal state was accepted")
			}
		})
	}
	if goal, err := cloudHarnessGoalResult(id, cloudMessage{"goal": cloudHarnessRaw(nil)}); err != nil || goal != nil {
		t.Fatalf("valid null goal was rejected: %#v %v", goal, err)
	}
}

func TestCloudHarnessGoalHoldRespectedExistingGoalState(t *testing.T) {
	for _, name := range []string{"paused", "complete", "ephemeral"} {
		t.Run(name, func(t *testing.T) {
			h, store, id, methods, goal := cloudHarnessGoalFixture(t)
			switch name {
			case "ephemeral":
				h.threads[id].ephemeral = true
			default:
				goal["status"] = name
			}
			if err := h.reconcile(id, "", ""); err != nil {
				t.Fatal(err)
			}
			receipt, err := store.Load(id)
			if err != nil || receipt.GoalHold != nil || strings.Contains(strings.Join(*methods, ","), "thread/goal/set") {
				t.Fatalf("goal was held unexpectedly: methods=%v err=%v", *methods, err)
			}
		})
	}
}

func TestCloudHarnessGoalHoldRecoveredAndRespectedUserChanges(t *testing.T) {
	for _, change := range []string{"none", "intent-only", "objective", "paused-again", "complete"} {
		t.Run(change, func(t *testing.T) {
			h, store, id, _, goal := cloudHarnessGoalFixture(t)
			if err := h.reconcile(id, "", ""); err != nil {
				t.Fatal(err)
			}
			if change == "intent-only" {
				receipt, err := store.Load(id)
				if err != nil {
					t.Fatal(err)
				}
				receipt.GoalHold.UpdatedAt = 0
				if err := store.Save(receipt); err != nil {
					t.Fatal(err)
				}
			}
			h.release(id)
			thread := h.threads[id]
			thread.goalHold, thread.goalHoldLoaded = nil, false
			thread.active, thread.activeTurnID = false, ""
			switch change {
			case "objective":
				goal["objective"] = "user edited objective"
			case "paused-again":
				goal["updatedAt"] = 4
			case "complete":
				goal["status"] = "complete"
			}
			err := h.reconcile(id, "", "")
			if change == "intent-only" {
				if err == nil {
					t.Fatal("ambiguous stage-zero pause was reported as restored")
				}
			} else if err != nil {
				t.Fatal(err)
			}
			want := "paused"
			if change == "none" {
				want = "active"
			} else if change == "complete" {
				want = "complete"
			}
			receipt, err := store.Load(id)
			if change == "intent-only" {
				if err != nil || receipt.GoalHold == nil || receipt.State == "applied" || !slices.Contains(receipt.Issues, "native_goal_restore_ambiguous") || goal["status"] != "paused" {
					t.Fatalf("ambiguous stage-zero pause lost recovery truth: goal=%v receipt=%#v err=%v", goal["status"], receipt, err)
				}
				h.release(id)
				thread.goalHold, thread.goalHoldLoaded = nil, false
				if err := h.reconcile(id, "", ""); err == nil {
					t.Fatal("second recovery silently cleared ambiguous hold")
				}
				recovered, err := store.Load(id)
				if err != nil || recovered.GoalHold == nil || recovered.State != "partial" || !slices.Contains(recovered.Issues, "native_goal_restore_ambiguous") {
					t.Fatalf("second recovery lost ambiguous marker: %#v %v", recovered, err)
				}
				return
			}
			if err != nil || receipt.GoalHold != nil || goal["status"] != want {
				t.Fatalf("goal recovery ignored ownership: goal=%v want=%s receipt=%#v err=%v", goal["status"], want, receipt.GoalHold, err)
			}
		})
	}
}

func TestCloudHarnessGoalHoldRestoredAfterReloadFailure(t *testing.T) {
	h, store, id, _, goal := cloudHarnessGoalFixture(t)
	if err := h.reconcile(id, "", ""); err != nil {
		t.Fatal(err)
	}
	base := h.b.local.input
	failed := false
	h.b.local.input = cloudTestWriter{write: func(raw []byte) (int, error) {
		request := cloudHarnessObject(raw)
		if request.method() == "thread/resume" && !failed {
			failed = true
			h.calls[string(request["id"])] <- cloudMessage{"error": cloudHarnessRaw(map[string]any{"code": -32000, "message": "fixture rejection"})}
			return len(raw), nil
		}
		return base.Write(raw)
	}}
	h.threads[id].active, h.threads[id].activeTurnID = false, ""
	if err := h.reconcile(id, "", ""); err == nil {
		t.Fatal("reload failure disappeared")
	}
	receipt, err := store.Load(id)
	if err != nil || receipt.GoalHold != nil || receipt.State != "failed" || goal["status"] != "active" {
		t.Fatalf("reload failure stranded goal: status=%v receipt=%#v err=%v", goal["status"], receipt, err)
	}
}

func TestCloudHarnessGoalHoldReadFailureRetried(t *testing.T) {
	h, store, id, methods, goal := cloudHarnessGoalFixture(t)
	base := h.b.local.input
	failed := false
	h.b.local.input = cloudTestWriter{write: func(raw []byte) (int, error) {
		request := cloudHarnessObject(raw)
		if request.method() == "thread/goal/get" && !failed {
			failed = true
			h.calls[string(request["id"])] <- cloudMessage{"error": cloudHarnessRaw(map[string]any{"code": -32000, "message": "fixture rejection"})}
			return len(raw), nil
		}
		return base.Write(raw)
	}}
	if err := h.reconcile(id, "", ""); err != nil {
		t.Fatal(err)
	}
	if !failed || goal["status"] != "active" {
		t.Fatalf("failed read changed goal: failed=%v status=%v", failed, goal["status"])
	}
	initial, err := store.Load(id)
	if err != nil || slices.Contains(initial.Issues, "native_goal_api_unavailable") {
		t.Fatalf("transient native rejection was classified as unsupported: %#v %v", initial, err)
	}
	if err := h.reconcile(id, "", ""); err != nil {
		t.Fatal(err)
	}
	receipt, err := store.Load(id)
	if err != nil || receipt.GoalHold == nil || goal["status"] != "paused" || strings.Count(strings.Join(*methods, ","), "thread/goal/get") < 1 {
		t.Fatalf("transient read was not retried: goal=%v marker=%#v methods=%v err=%v", goal["status"], receipt.GoalHold, *methods, err)
	}
}

func TestCloudHarnessUnsupportedGoalReadExplainsPending(t *testing.T) {
	for _, name := range []string{"method_not_found", "malformed_result"} {
		t.Run(name, func(t *testing.T) {
			h, store, id, methods, goal := cloudHarnessGoalFixture(t)
			base := h.b.local.input
			unsupported := true
			h.b.local.input = cloudTestWriter{write: func(raw []byte) (int, error) {
				request := cloudHarnessObject(raw)
				if request.method() == "thread/goal/get" && unsupported {
					response := cloudMessage{"result": cloudHarnessRaw(map[string]any{})}
					if name == "method_not_found" {
						response = cloudMessage{"error": cloudHarnessRaw(map[string]any{"code": -32601, "message": "private native error"})}
					}
					h.calls[string(request["id"])] <- response
					return len(raw), nil
				}
				return base.Write(raw)
			}}
			if err := h.reconcile(id, "", ""); err == nil {
				t.Fatal("unsupported native goal API was accepted")
			}
			receipt, err := store.Load(id)
			if err != nil || receipt.State != "pending" || !slices.Contains(receipt.Issues, "native_goal_api_unavailable") || receipt.GoalHold != nil || goal["status"] != "active" || strings.Contains(strings.Join(*methods, ","), "thread/goal/set") || strings.Contains(string(cloudHarnessRaw(receipt)), "private native error") {
				t.Fatalf("unsupported goal API hid pending reason or changed native state: goal=%v receipt=%#v methods=%v err=%v", goal["status"], receipt, *methods, err)
			}
			h.release(id)
			h.threads[id].goalAPIUnavailable = false // Simulate a new broker acquiring the persisted receipt.
			if err := h.acquire(id); err != nil || !h.threads[id].goalAPIUnavailable {
				t.Fatalf("reacquired receipt lost unavailable native API: %v", err)
			}
			h.threads[id].active, h.threads[id].activeTurnID = false, ""
			_ = h.reconcile(id, "", "")
			receipt, err = store.Load(id)
			if err != nil || receipt.State != "pending" || !slices.Contains(receipt.Issues, "native_goal_api_unavailable") || receipt.GoalHold != nil || goal["status"] != "active" || strings.Contains(strings.Join(*methods, ","), "thread/unsubscribe") || strings.Contains(strings.Join(*methods, ","), "thread/resume") || strings.Contains(strings.Join(*methods, ","), "thread/settings/update") {
				t.Fatalf("idle signal bypassed unavailable goal safety: goal=%v receipt=%#v methods=%v err=%v", goal["status"], receipt, *methods, err)
			}
			h.threads[id].active, h.threads[id].activeTurnID = true, "current"
			unsupported = false
			if err := h.reconcile(id, "", ""); err != nil {
				t.Fatal(err)
			}
			receipt, err = store.Load(id)
			if err != nil || slices.Contains(receipt.Issues, "native_goal_api_unavailable") || receipt.GoalHold == nil || goal["status"] != "paused" {
				t.Fatalf("supported goal API did not recover: goal=%v receipt=%#v err=%v", goal["status"], receipt, err)
			}
		})
	}
}

func TestCloudHarnessUnsupportedGoalSetExplainsPending(t *testing.T) {
	for _, name := range []string{"method_not_found", "malformed_result"} {
		t.Run(name, func(t *testing.T) {
			h, store, id, methods, goal := cloudHarnessGoalFixture(t)
			base := h.b.local.input
			unsupported := true
			h.b.local.input = cloudTestWriter{write: func(raw []byte) (int, error) {
				request := cloudHarnessObject(raw)
				if request.method() == "thread/goal/set" && unsupported {
					response := cloudMessage{"result": cloudHarnessRaw(map[string]any{})}
					if name == "method_not_found" {
						response = cloudMessage{"error": cloudHarnessRaw(map[string]any{"code": -32601, "message": "private native error"})}
					}
					h.calls[string(request["id"])] <- response
					return len(raw), nil
				}
				return base.Write(raw)
			}}
			if err := h.reconcile(id, "", ""); err == nil {
				t.Fatal("unsupported native goal setter was accepted")
			}
			receipt, err := store.Load(id)
			if err != nil || receipt.State != "pending" || !slices.Contains(receipt.Issues, "native_goal_api_unavailable") || receipt.GoalHold != nil || goal["status"] != "active" || strings.Contains(string(cloudHarnessRaw(receipt)), "private native error") {
				t.Fatalf("unsupported goal setter hid pending reason or changed native state: goal=%v receipt=%#v err=%v", goal["status"], receipt, err)
			}
			h.threads[id].active, h.threads[id].activeTurnID = false, ""
			_ = h.reconcile(id, "", "")
			receipt, err = store.Load(id)
			if err != nil || receipt.State != "pending" || !slices.Contains(receipt.Issues, "native_goal_api_unavailable") || strings.Contains(strings.Join(*methods, ","), "thread/unsubscribe") || strings.Contains(strings.Join(*methods, ","), "thread/resume") || strings.Contains(strings.Join(*methods, ","), "thread/settings/update") {
				t.Fatalf("unavailable setter allowed idle configuration write: receipt=%#v methods=%v err=%v", receipt, *methods, err)
			}
			unsupported = false
			h.threads[id].active, h.threads[id].activeTurnID = true, "current"
			if err := h.reconcile(id, "", ""); err != nil {
				t.Fatal(err)
			}
			receipt, err = store.Load(id)
			if err != nil || slices.Contains(receipt.Issues, "native_goal_api_unavailable") || receipt.GoalHold == nil || goal["status"] != "paused" {
				t.Fatalf("recovered goal setter did not hold continuation: goal=%v receipt=%#v err=%v", goal["status"], receipt, err)
			}
		})
	}
}

func TestCloudHarnessMalformedGoalSetAfterPauseRetainsAmbiguity(t *testing.T) {
	h, store, id, methods, goal := cloudHarnessGoalFixture(t)
	base := h.b.local.input
	malformed := true
	h.b.local.input = cloudTestWriter{write: func(raw []byte) (int, error) {
		request := cloudHarnessObject(raw)
		if request.method() == "thread/goal/set" && malformed {
			goal["status"], goal["updatedAt"] = "paused", 3
			h.calls[string(request["id"])] <- cloudMessage{"result": cloudHarnessRaw(map[string]any{})}
			return len(raw), nil
		}
		return base.Write(raw)
	}}
	if err := h.reconcile(id, "", ""); err == nil {
		t.Fatal("malformed pause reply was accepted")
	}
	receipt, err := store.Load(id)
	if err != nil || receipt.State != "partial" || receipt.GoalHold == nil || receipt.GoalHold.UpdatedAt != 0 || !slices.Contains(receipt.Issues, "native_goal_api_unavailable") || !slices.Contains(receipt.Issues, "native_goal_restore_ambiguous") || goal["status"] != "paused" {
		t.Fatalf("malformed pause reply lost ambiguous recovery: goal=%v receipt=%#v err=%v", goal["status"], receipt, err)
	}
	h.threads[id].active, h.threads[id].activeTurnID = false, ""
	_ = h.reconcile(id, "", "")
	receipt, err = store.Load(id)
	if err != nil || receipt.GoalHold == nil || goal["status"] != "paused" || strings.Contains(strings.Join(*methods, ","), "thread/unsubscribe") {
		t.Fatalf("ambiguous pause was discarded or configuration reached: goal=%v receipt=%#v methods=%v err=%v", goal["status"], receipt, *methods, err)
	}
	request := cloudMessage{"id": cloudHarnessRaw(12), "method": cloudHarnessRaw("thread/goal/set"), "params": cloudHarnessRaw(map[string]any{"threadId": id, "status": "active", "origin": "user"})}
	if _, err := h.prepare(request, cloudHarnessRaw(request)); err != nil {
		t.Fatal(err)
	}
	goal["status"], goal["updatedAt"] = "active", 4
	h.observe(cloudHarnessRaw(map[string]any{"id": 12, "result": map[string]any{"goal": goal}}))
	malformed = false
	if err := h.reconcile(id, "", ""); err != nil {
		t.Fatal(err)
	}
	receipt, err = store.Load(id)
	if err != nil || h.threads[id].goalAPIUnavailable || receipt.GoalHold == nil || receipt.GoalHold.UpdatedAt == 0 || goal["status"] != "paused" {
		t.Fatalf("user resume left recovered goal API permanently pending: goal=%v receipt=%#v err=%v", goal["status"], receipt, err)
	}
}

func TestCloudHarnessGoalHoldPauseRejectionRetried(t *testing.T) {
	h, store, id, _, goal := cloudHarnessGoalFixture(t)
	base := h.b.local.input
	rejected := false
	h.b.local.input = cloudTestWriter{write: func(raw []byte) (int, error) {
		request := cloudHarnessObject(raw)
		if request.method() == "thread/goal/set" && !rejected {
			rejected = true
			h.calls[string(request["id"])] <- cloudMessage{"error": cloudHarnessRaw(map[string]any{"code": -32000, "message": "fixture rejection"})}
			return len(raw), nil
		}
		return base.Write(raw)
	}}
	if err := h.reconcile(id, "", ""); err == nil {
		t.Fatal("native pause rejection disappeared")
	}
	receipt, err := store.Load(id)
	if err != nil || receipt.GoalHold != nil || goal["status"] != "active" {
		t.Fatalf("rejected pause left a hold: goal=%v marker=%#v err=%v", goal["status"], receipt.GoalHold, err)
	}
	if err := h.reconcile(id, "", ""); err != nil {
		t.Fatal(err)
	}
	receipt, err = store.Load(id)
	if err != nil || receipt.GoalHold == nil || goal["status"] != "paused" {
		t.Fatalf("rejected pause not retried: goal=%v marker=%#v err=%v", goal["status"], receipt.GoalHold, err)
	}
}

func TestCloudHarnessGoalHoldUnknownPauseResultRemainsExplicit(t *testing.T) {
	h, store, id, _, goal := cloudHarnessGoalFixture(t)
	base := h.b.local.input
	failed := false
	h.b.local.input = cloudTestWriter{write: func(raw []byte) (int, error) {
		request := cloudHarnessObject(raw)
		if request.method() == "thread/goal/set" && !failed {
			failed = true
			goal["status"], goal["updatedAt"] = "paused", 3
			return 0, errors.New("fixture lost reply after native pause")
		}
		return base.Write(raw)
	}}
	if err := h.reconcile(id, "", ""); err == nil {
		t.Fatal("unknown pause result was accepted")
	}
	h.threads[id].active, h.threads[id].activeTurnID = false, ""
	if err := h.reconcile(id, "", ""); err == nil {
		t.Fatal("ambiguous paused goal was reported as restored")
	}
	receipt, err := store.Load(id)
	if err != nil || receipt.GoalHold == nil || receipt.State != "partial" || !slices.Contains(receipt.Issues, "native_goal_restore_ambiguous") || goal["status"] != "paused" {
		t.Fatalf("unknown pause result discarded ownership: goal=%v receipt=%#v err=%v", goal["status"], receipt, err)
	}
}

func TestCloudHarnessGoalHoldSameIntentPausePreserved(t *testing.T) {
	h, store, id, _, goal := cloudHarnessGoalFixture(t)
	if err := h.reconcile(id, "", ""); err != nil {
		t.Fatal(err)
	}
	goal["updatedAt"] = 4 // User or agent paused the same goal again.
	h.threads[id].active, h.threads[id].activeTurnID = false, ""
	if err := h.reconcile(id, "", ""); err != nil {
		t.Fatal(err)
	}
	receipt, err := store.Load(id)
	if err != nil || receipt.GoalHold != nil || goal["status"] != "paused" {
		t.Fatalf("same-intent pause was overridden: goal=%v marker=%#v err=%v", goal["status"], receipt.GoalHold, err)
	}
}

func TestCloudHarnessGoalHoldTerminalStatesNotReactivated(t *testing.T) {
	for _, status := range []string{"complete", "blocked", "budgetLimited", "usageLimited"} {
		t.Run(status, func(t *testing.T) {
			h, store, id, methods, goal := cloudHarnessGoalFixture(t)
			if err := h.reconcile(id, "", ""); err != nil {
				t.Fatal(err)
			}
			goal["status"], goal["updatedAt"] = status, 4
			h.threads[id].active, h.threads[id].activeTurnID = false, ""
			if err := h.finishGoalHold(id, true); err != nil {
				t.Fatal(err)
			}
			receipt, err := store.Load(id)
			if err != nil || receipt.GoalHold != nil || goal["status"] != status || strings.Count(strings.Join(*methods, ","), "thread/goal/set") != 1 {
				t.Fatalf("terminal goal was overwritten: goal=%v marker=%#v methods=%v err=%v", goal["status"], receipt.GoalHold, *methods, err)
			}
		})
	}
}

func TestCloudHarnessGoalHoldRestoreReadFailureRetainsMarker(t *testing.T) {
	h, store, id, _, goal := cloudHarnessGoalFixture(t)
	if err := h.reconcile(id, "", ""); err != nil {
		t.Fatal(err)
	}
	base := h.b.local.input
	failed := false
	h.b.local.input = cloudTestWriter{write: func(raw []byte) (int, error) {
		request := cloudHarnessObject(raw)
		if request.method() == "thread/goal/get" && !failed {
			failed = true
			h.calls[string(request["id"])] <- cloudMessage{"error": cloudHarnessRaw(map[string]any{"code": -32000})}
			return len(raw), nil
		}
		return base.Write(raw)
	}}
	h.threads[id].active, h.threads[id].activeTurnID = false, ""
	if err := h.finishGoalHold(id, true); err == nil {
		t.Fatal("failed restore read was accepted")
	}
	receipt, err := store.Load(id)
	if err != nil || receipt.GoalHold == nil || goal["status"] != "paused" {
		t.Fatalf("failed restore read lost marker: goal=%v marker=%#v err=%v", goal["status"], receipt.GoalHold, err)
	}
	if err := h.finishGoalHold(id, true); err != nil {
		t.Fatal(err)
	}
	receipt, err = store.Load(id)
	if err != nil || receipt.GoalHold != nil || goal["status"] != "active" {
		t.Fatalf("restore read did not retry: goal=%v marker=%#v err=%v", goal["status"], receipt.GoalHold, err)
	}
}

func TestCloudHarnessGoalHoldRestoreFailureRetried(t *testing.T) {
	h, store, id, _, goal := cloudHarnessGoalFixture(t)
	if err := h.reconcile(id, "", ""); err != nil {
		t.Fatal(err)
	}
	base := h.b.local.input
	failed := false
	h.b.local.input = cloudTestWriter{write: func(raw []byte) (int, error) {
		request := cloudHarnessObject(raw)
		if request.method() == "thread/goal/set" && cloudHarnessString(cloudHarnessObject(request["params"]), "status") == "active" && !failed {
			failed = true
			h.calls[string(request["id"])] <- cloudMessage{"result": cloudHarnessRaw(map[string]any{"goal": goal})}
			return len(raw), nil
		}
		return base.Write(raw)
	}}
	h.threads[id].active, h.threads[id].activeTurnID = false, ""
	if err := h.reconcile(id, "", ""); err == nil {
		t.Fatal("unverified native restore was accepted")
	}
	receipt, err := store.Load(id)
	if err != nil || receipt.GoalHold == nil || goal["status"] != "paused" {
		t.Fatalf("failed restore lost recovery marker: goal=%v marker=%#v err=%v", goal["status"], receipt.GoalHold, err)
	}
	if err := h.reconcile(id, "", ""); err != nil {
		t.Fatal(err)
	}
	receipt, err = store.Load(id)
	if err != nil || receipt.GoalHold != nil || goal["status"] != "active" {
		t.Fatalf("failed restore not retried: goal=%v marker=%#v err=%v", goal["status"], receipt.GoalHold, err)
	}
}

func TestCloudHarnessGoalYieldDurableUntilNativeResult(t *testing.T) {
	h, store, id, _, goal := cloudHarnessGoalFixture(t)
	if err := h.reconcile(id, "", ""); err != nil {
		t.Fatal(err)
	}
	if err := h.beginGoalYield(id, true); err != nil {
		t.Fatal(err)
	}
	receipt, err := store.Load(id)
	if err != nil || receipt.GoalHold == nil || !receipt.GoalHold.Yield {
		t.Fatalf("pre-forward yield not durable: marker=%#v err=%v", receipt.GoalHold, err)
	}
	if err := h.completeGoalYield(id, false); err != nil {
		t.Fatal(err)
	}
	receipt, err = store.Load(id)
	if err != nil || receipt.GoalHold == nil || receipt.GoalHold.Yield {
		t.Fatalf("failed mutation discarded hold: marker=%#v err=%v", receipt.GoalHold, err)
	}
	if err := h.beginGoalYield(id, true); err != nil {
		t.Fatal(err)
	}
	goal["updatedAt"] = 4
	if err := h.completeGoalYield(id, true); err != nil {
		t.Fatal(err)
	}
	receipt, err = store.Load(id)
	if err != nil || receipt.GoalHold != nil {
		t.Fatalf("successful mutation retained CQ hold: marker=%#v err=%v", receipt.GoalHold, err)
	}
}
