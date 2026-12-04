package proxy

import (
	"context"
	"testing"
	"time"

	codex "github.com/jacobcxdev/cq/internal/provider/codex"
	"github.com/jacobcxdev/cq/internal/quota"
)

func TestWeeklyPlanPreferredEligibleRoute(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	reset, expiry, next := now.Add(5*24*time.Hour), now.Add(48*time.Hour), now.Add(time.Minute)
	const smaller codex.AccountKey = "z-smaller"
	const larger codex.AccountKey = "a-larger"
	scheduler := NewCodexResetScheduler(func(context.Context) error { return nil }, func() time.Time { return now })
	scheduler.LoadSchedule = func() (codex.ResetAutomationState, error) {
		return codex.ResetAutomationState{
			Revision: 3, Enabled: true, Mode: codex.ResetAutomationAdaptive,
			PlanValid: true, LastReplanAt: &now, NextReplanAt: &next,
			Entries: []codex.ResetAutomationEntry{
				{AccountKey: smaller, State: codex.ResetAutomationPending, ExpiresAt: &expiry},
				{AccountKey: larger, State: codex.ResetAutomationPending, ExpiresAt: &expiry},
			},
			WeeklyPlan: &quota.WeeklyPlan{
				Revision: 3, AsOf: now, Until: expiry, Accounts: []string{string(larger), string(smaller)},
				PriorityAccount: string(smaller), PriorityResetAt: reset, PriorityUntil: expiry,
			},
		}, nil
	}
	gate := NewRuntimeUpgradeAdmission()
	if err := scheduler.Activate(t.Context(), gate); err != nil {
		t.Fatal(err)
	}
	defer scheduler.Stop()
	timeout := time.Now().Add(time.Second)
	for {
		if _, ok := scheduler.WeeklyRoutePriority(now); ok {
			break
		}
		if time.Now().After(timeout) {
			t.Fatal("fresh weekly decision never published")
		}
		time.Sleep(time.Millisecond)
	}
	ledger := NewCodexCapacityLedger(func() time.Time { return now }, time.Hour)
	ledger.ResetCreditExpiry = scheduler.CreditExpiry
	ledger.WeeklyRoutePriority = scheduler.WeeklyRoutePriority
	inventory := codex.Inventory{}
	for _, key := range []codex.AccountKey{larger, smaller} {
		inventory.Accounts = append(inventory.Accounts,
			projectionLogicalAccount(key, "pro", true, projectionReadyCandidate(key, "ready")))
	}
	observe := func(key codex.AccountKey, remaining int, resetAt, at time.Time) {
		ledger.ObserveQuotaSnapshot(key, QuotaSnapshot{FetchedAt: at, Result: quota.Result{
			Status: quota.StatusOK, Windows: map[quota.WindowName]quota.Window{
				quota.Window7Day: {RemainingPct: remaining, ResetAtUnix: resetAt.Unix()},
			},
		}})
	}
	observe(larger, 70, reset, now)
	observe(smaller, 20, reset, now)
	check := func(label string, inventory codex.Inventory, bound, want codex.AccountKey, at time.Time) {
		t.Helper()
		candidates, err := ProjectCodexRoutePolicyCandidates(inventory, ledger, CodexRouteRequirements{RequestedModel: codexFallbackModel}, nil, at)
		if err != nil {
			t.Fatal(err)
		}
		ordered, err := BuildCodexRoutePlan(t.Context(), candidates, CodexRoutePolicyHints{BoundAccountKey: bound})
		if err != nil {
			t.Fatal(err)
		}
		if choices := ordered.Choices(); len(choices) == 0 || choices[0].AccountKey != want {
			t.Fatalf("%s: want %s, got %+v", label, want, choices)
		}
	}
	check("published winner", inventory, "", smaller, now)
	check("bound continuation", inventory, larger, larger, now)
	selector := NewCodexInventorySelector(staticCredentialInventory{inventory: inventory}, nil).(*codexSelector)
	selector.capacity = ledger
	choice, err := selector.Choose(t.Context(), CodexRouteRequirements{RequestedModel: codexFallbackModel})
	if err != nil || choice.AccountKey != smaller {
		t.Fatalf("inventory selector disagreed with native route: %+v, %v", choice, err)
	}
	restricted := codex.Inventory{Accounts: inventory.Accounts[:1]}
	check("only larger eligible", restricted, "", larger, now)
	check("expired publication", inventory, "", larger, next)
	// Before the next planning tick, a fresh snapshot proves that the allowance
	// targeted by this revision has already been replaced.
	later := now.Add(time.Second)
	refilled := later.Add(7 * 24 * time.Hour)
	observe(smaller, 100, refilled, later)
	check("old epoch replaced", inventory, "", larger, later)
	if err := gate.Pause(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, ok := scheduler.WeeklyRoutePriority(now); ok {
		t.Fatal("paused worker published a route priority")
	}
}

func TestWeeklyRoutePriorityRequiresFreshGrantAndEpoch(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	next, expiry, reset := now.Add(time.Minute), now.Add(4*24*time.Hour), now.Add(3*24*time.Hour)
	state := codex.ResetAutomationState{
		Revision: 3, Enabled: true, Mode: codex.ResetAutomationAdaptive, PlanValid: true,
		LastReplanAt: &now, NextReplanAt: &next,
		WeeklyPlan: &quota.WeeklyPlan{Revision: 3, AsOf: now, Until: reset, Accounts: []string{"target"},
			PriorityAccount: "target", PriorityResetAt: reset, PriorityUntil: expiry},
		Entries: []codex.ResetAutomationEntry{{AccountKey: "target", State: codex.ResetAutomationPending, ExpiresAt: &expiry}},
	}
	test := func(label string, state codex.ResetAutomationState, want codex.AccountKey) {
		t.Helper()
		result := scheduledWeeklyRoutePriority(state, state.AdaptiveCreditExpiries(now), now)
		_, got := result.targets["target"]
		if got != (want != "") {
			t.Fatalf("%s: want %q, got %+v", label, want, result)
		}
	}
	test("post-natural credit", state, "target")
	state.Revision++
	test("mismatched revision", state, "")
	state.Revision--
	state.Entries[0].Pinned = true
	test("pinned", state, "")
	state.Entries[0].Pinned = false
	state.Entries[0].State = codex.ResetAutomationRunning
	test("claimed", state, "")
	state.Entries = nil
	test("removed", state, "")
}

func TestWeeklyRoutePriorityRequiresCurrentWeeklyBalance(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	reset := now.Add(7 * 24 * time.Hour)
	const account = "target"
	target := &CodexWeeklyRoutePriority{targets: map[codex.AccountKey]weeklyRouteRank{
		account: {target: quota.WeeklyRouteTarget{Account: account, Until: now.Add(4 * 24 * time.Hour), ResetAt: reset}, weight: 1},
	}}
	for _, tc := range []struct {
		name      string
		window    quota.WindowName
		remaining int
		observed  time.Time
		cacheAge  int64
		bucket    CapacityBucket
		want      bool
	}{
		{"fresh shared allowance", quota.Window7Day, 30, now, 0, CapacityBucketBase, true},
		{"expired observation", quota.Window7Day, 30, now.Add(-time.Hour), 0, CapacityBucketBase, false},
		{"future observation", quota.Window7Day, 30, now.Add(time.Second), 0, CapacityBucketBase, false},
		{"backfilled", quota.Window7Day, 30, now, 1, CapacityBucketBase, false},
		{"depleted", quota.Window7Day, 0, now, 0, CapacityBucketBase, false},
		{"short window only", quota.Window5Hour, 30, now, 0, CapacityBucketBase, false},
		{"scoped allowance", quota.Window7Day, 30, now, 0, CapacityBucketForModel(codexSparkModel), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ledger := NewCodexCapacityLedger(func() time.Time { return now }, time.Hour)
			ledger.ObserveQuotaSnapshot(account, QuotaSnapshot{FetchedAt: tc.observed, Result: quota.Result{
				Status: quota.StatusOK, CacheAge: tc.cacheAge, Windows: map[quota.WindowName]quota.Window{
					tc.window: {RemainingPct: tc.remaining, ResetAtUnix: reset.Unix()},
				},
			}})
			_, _, weight := ledger.routeSpendPriority(account, tc.bucket, now, target)
			if preferred := weight > 0; preferred != tc.want {
				t.Fatalf("preferred=%t, want %t", preferred, tc.want)
			}
		})
	}
}

func TestWeeklyPlanRestrictedPoolRetainsSecondPriority(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	expiry, reset, next := now.Add(48*time.Hour), now.Add(5*24*time.Hour), now.Add(time.Minute)
	const first, second, last codex.AccountKey = "y-first", "z-second", "a-last"
	state := codex.ResetAutomationState{
		Revision: 4, Enabled: true, Mode: codex.ResetAutomationAdaptive, PlanValid: true, LastReplanAt: &now, NextReplanAt: &next,
		WeeklyPlan: &quota.WeeklyPlan{Revision: 4, AsOf: now, Until: expiry, Accounts: []string{string(first), string(second), string(last)}, PriorityAccount: string(first), PriorityResetAt: reset, PriorityUntil: expiry},
	}

	inventory := codex.Inventory{}
	ledger := NewCodexCapacityLedger(func() time.Time { return now }, time.Hour)
	for _, key := range []codex.AccountKey{first, second, last} {
		state.Entries = append(state.Entries, codex.ResetAutomationEntry{AccountKey: key, State: codex.ResetAutomationPending, ExpiresAt: &expiry})
		state.WeeklyPlan.RoutePriorities = append(state.WeeklyPlan.RoutePriorities, quota.WeeklyRouteTarget{Account: string(key), Until: expiry, ResetAt: reset})
		if key == first {
			continue
		}
		inventory.Accounts = append(inventory.Accounts, projectionLogicalAccount(key, "pro", true, projectionReadyCandidate(key, "ready")))
		remaining := 70
		if key == second {
			remaining = 20
		}
		ledger.ObserveQuotaSnapshot(key, QuotaSnapshot{FetchedAt: now, Result: quota.Result{Status: quota.StatusOK, Windows: map[quota.WindowName]quota.Window{quota.Window7Day: {RemainingPct: remaining, ResetAtUnix: reset.Unix()}}}})
	}
	published := scheduledWeeklyRoutePriority(state, state.AdaptiveCreditExpiries(now), now)
	ledger.WeeklyRoutePriority = func(time.Time) (CodexWeeklyRoutePriority, bool) { return *published, true }
	candidates, err := ProjectCodexRoutePolicyCandidates(inventory, ledger, CodexRouteRequirements{RequestedModel: codexFallbackModel}, nil, now)
	if err != nil {
		t.Fatal(err)
	}
	ordered, err := BuildCodexRoutePlan(t.Context(), candidates, CodexRoutePolicyHints{})
	if err != nil {
		t.Fatal(err)
	}
	if choices := ordered.Choices(); len(choices) != 2 || choices[0].AccountKey != second {
		t.Fatalf("restricted native route lost second published priority: %+v", choices)
	}
	selector := NewCodexInventorySelector(staticCredentialInventory{inventory: inventory}, nil).(*codexSelector)
	selector.capacity = ledger
	choice, err := selector.Choose(t.Context(), CodexRouteRequirements{RequestedModel: codexFallbackModel})
	if err != nil || choice.AccountKey != second {
		t.Fatalf("restricted inventory route lost second priority: %+v, %v", choice, err)
	}
	// A later ranked target remains eligible when the earlier contender's
	// grant is withdrawn between planning and publication.
	state.Entries[1].Pinned = true
	published = scheduledWeeklyRoutePriority(state, state.AdaptiveCreditExpiries(now), now)
	choice, err = selector.Choose(t.Context(), CodexRouteRequirements{RequestedModel: codexFallbackModel})
	if err != nil || choice.AccountKey != last {
		t.Fatalf("restricted pool retained pinned priority: %+v, %v", choice, err)
	}
}
