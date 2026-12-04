package aggregate

import (
	"math"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/quota"
)

// weeklyEligibleDemand includes work that can be served after a depleted
// account refills. Temporary availability is checked separately at dispatch.
func weeklyEligibleDemand(state simulationState, key string) float64 {
	return state.totalDemand[quota.Window7Day] * state.accountShare(key, false)
}

func workloadTestAccount(key string, remaining float64, resetAt time.Time) ResetScheduleAccountInput {
	return ResetScheduleAccountInput{
		Key: key, Multiplier: 1,
		Windows: map[quota.WindowName]ResetScheduleWindowInput{
			quota.Window7Day: {RemainingPct: remaining, ResetAt: resetAt, Period: 7 * 24 * time.Hour, RateSource: ResetRateObserved},
		},
	}
}

func TestWeeklyRestrictedWorkReachesEligibleAccount(t *testing.T) {
	now := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)
	expiry := now.Add(48 * time.Hour)
	refill := now.Add(5 * 24 * time.Hour)
	a := workloadTestAccount("a", 20, refill)
	a.Credits = []ResetScheduleCreditInput{{ID: "a-credit", Supported: true, ExpiresAt: &expiry}}
	input := ResetScheduleInput{Now: now, AdaptivePace: true, Accounts: []ResetScheduleAccountInput{
		a, workloadTestAccount("b", 6, refill),
	}}
	input.Workloads = []ResetWorkload{
		{EligibleAccounts: []string{"a", "b"}, BurnUnitsPerS: 1.0 / 3600},
		{EligibleAccounts: []string{"b"}, BurnUnitsPerS: 3.0 / 3600},
	}
	state, blockers := normaliseResetScheduleInput(input)
	if len(blockers) != 0 {
		t.Fatal(blockers)
	}
	event, ok := nextSimulationEvent(state)
	if !ok || event.kind != simulationEventExhaustion || event.accountKey != "b" || !event.at.Equal(now.Add(2*time.Hour)) {
		t.Fatalf("B-only demand must exhaust B in 2h, got %+v", event)
	}
	state = advanceSimulationTo(state, event.at)
	state = processSimulationEvent(state, event)
	if got := state.accounts["a"].windows[quota.Window7Day].remaining; math.Abs(got-18) > 1e-9 {
		t.Fatalf("portable work drained A to %v, want 18", got)
	}
	state = advanceSimulationTo(state, now.Add(3*time.Hour))
	if got := state.accounts["a"].windows[quota.Window7Day].remaining; math.Abs(got-17) > 1e-9 {
		t.Fatalf("blocked B-only work drained A to %v, want 17", got)
	}
	if got := state.objective.UnmetDemandPctSeconds; math.Abs(got-3) > 1e-9 {
		t.Fatalf("unserved restricted work = %v, want 3", got)
	}
}

func TestWeeklyBlockedClassCanUseItsCreditDespiteOtherSupply(t *testing.T) {
	now := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)
	refill := now.Add(4 * 24 * time.Hour)
	a := workloadTestAccount("a", 100, refill)
	b := workloadTestAccount("b", 0, refill)
	c := workloadTestAccount("c", 0, refill)
	b.Credits = []ResetScheduleCreditInput{{ID: "b", Supported: true}}
	c.Credits = []ResetScheduleCreditInput{{ID: "c", Supported: true}}
	input := ResetScheduleInput{
		Now: now, AdaptivePace: true,
		Accounts:  []ResetScheduleAccountInput{a, b, c},
		Workloads: []ResetWorkload{{EligibleAccounts: []string{"b"}, BurnUnitsPerS: 1.0 / 3600}},
	}
	state, blockers := normaliseResetScheduleInput(input)
	if len(blockers) != 0 {
		t.Fatal(blockers)
	}
	state.horizon = now.Add(time.Hour)
	free := projectFreeWeekly(state, state.horizon, 100, false)
	if !free.gapAt.Equal(now) || free.gapDuration != time.Hour {
		t.Fatalf("free-only projection must show blocked B workload, got %+v", free)
	}
	plan, exact, ok := searchResetSchedule(state)
	if !ok || !exact || len(plan.consumptions) != 1 || plan.consumptions[0].accountKey != "b" || !plan.consumptions[0].useBy.Equal(now) || plan.state.objective.UnmetDemandPctSeconds != 0 {
		t.Fatalf("only B can serve blocked work; redemptions = %+v, objective = %+v", plan.consumptions, plan.state.objective)
	}
}

func TestWeeklyWorkloadValidation(t *testing.T) {
	now := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)
	input := ResetScheduleInput{Now: now, Accounts: []ResetScheduleAccountInput{
		workloadTestAccount("a", 10, now.Add(time.Hour)),
	}}
	for _, work := range []ResetWorkload{
		{EligibleAccounts: []string{"unknown"}, BurnUnitsPerS: 1},
		{EligibleAccounts: []string{"a"}, BurnUnitsPerS: -1},
		{BurnUnitsPerS: math.NaN()},
	} {
		input.Workloads = []ResetWorkload{work}
		_, blocks := normaliseResetScheduleInput(input)
		if len(blocks) != 1 || blocks[0].Code != "invalid_workload" {
			t.Fatalf("invalid %+v => %+v", work, blocks)
		}
	}
	input.Workloads = []ResetWorkload{{EligibleAccounts: []string{"a", "a"}, BurnUnitsPerS: 0.5}, {BurnUnitsPerS: 1}}
	s, blocks := normaliseResetScheduleInput(input)
	if len(blocks) != 0 || s.totalDemand[quota.Window7Day] != 1.5 || weeklyEligibleDemand(s, "a") != 0.5 {
		t.Fatalf("demand %v; account %v; blockers %v", s.totalDemand, weeklyEligibleDemand(s, "a"), blocks)
	}
	s = advanceSimulationTo(s, now.Add(time.Second))
	if s.accounts["a"].windows[quota.Window7Day].remaining != 9.5 || math.Abs(s.objective.UnmetDemandPctSeconds-1) > 1e-9 {
		t.Fatalf("supply/waste = %v/%v", s.accounts["a"], s.objective)
	}
}

func TestWeeklyRestrictedDemandCannotAdvanceReserveRelease(t *testing.T) {
	now := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)
	system := workloadTestAccount("system", 5, now.Add(time.Hour))
	system.SystemAccount = true
	weekly := system.Windows[quota.Window7Day]
	weekly.ReservePct = 5
	system.Windows[quota.Window7Day] = weekly
	input := ResetScheduleInput{
		Now:       now,
		Workloads: []ResetWorkload{{EligibleAccounts: []string{"other"}, BurnUnitsPerS: 2.0 / 3600}},
		Accounts:  []ResetScheduleAccountInput{system, workloadTestAccount("other", 100, now.Add(7*24*time.Hour))},
	}
	state, blocks := normaliseResetScheduleInput(input)
	event, ok := nextSimulationEvent(state)
	if len(blocks) > 0 || !ok || event.kind != simulationEventReserveRelease || !event.at.Equal(now.Add(55*time.Minute)) {
		t.Fatalf("system reserve with no eligible work should wait until 5m margin, event %+v blockers %+v", event, blocks)
	}
}

func TestWeeklyFutureDemandWithoutObservedMixRemainsUnattributed(t *testing.T) {
	now := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)
	input := ResetScheduleInput{
		Now: now, Workloads: []ResetWorkload{{EligibleAccounts: []string{"a"}}},
		Accounts: []ResetScheduleAccountInput{workloadTestAccount("a", 10, now.Add(24*time.Hour))},
	}
	state, blocks := normaliseResetScheduleInput(input)
	if len(blocks) != 0 {
		t.Fatal(blocks)
	}
	state.totalDemand[quota.Window7Day] = 0.5
	state = advanceSimulationTo(state, now.Add(time.Second))
	if state.objective.UnmetDemandPctSeconds != 0.5 || state.accounts["a"].windows[quota.Window7Day].remaining != 10 {
		t.Fatalf("positive forecast with no observed class mix incorrectly counted as served: %+v", state.objective)
	}
}

func TestWeeklyRestrictedPoolCannotCoverOtherDeadline(t *testing.T) {
	now := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)
	expiry := now.Add(48 * time.Hour)
	refill := now.Add(5 * 24 * time.Hour)
	a := workloadTestAccount("a", 20, refill)
	b := workloadTestAccount("b", 70, refill)
	a.Credits = []ResetScheduleCreditInput{{ID: "a-credit", Supported: true, ExpiresAt: &expiry}}
	b.Credits = []ResetScheduleCreditInput{{ID: "b-credit", Supported: true, ExpiresAt: &expiry}}
	day := (24 * time.Hour).Seconds()
	state, blocks := normaliseResetScheduleInput(ResetScheduleInput{
		Now: now, AdaptivePace: true, Accounts: []ResetScheduleAccountInput{a, b},
		Workloads: []ResetWorkload{
			{EligibleAccounts: []string{"a", "b"}, BurnUnitsPerS: 5 / day},
			{EligibleAccounts: []string{"b"}, BurnUnitsPerS: 43 / day},
		},
	})
	if len(blocks) > 0 {
		t.Fatal(blocks)
	}
	// Total demand can drain 96 of the 90 weighted units due, but only 10
	// can reach A. A 200% pace would drain A at the instant its credit expires.
	key, by, pace, missing := weeklyDeadlineAdvice(state)
	if key != "a" || !by.Equal(expiry) || pace != 201 || math.Abs(missing-10) > 1e-9 {
		t.Fatalf("deadline advice = %s, %v, %d%%, %v weighted units", key, by, pace, missing)
	}
	allocation := allocateResetDemand(state)
	if allocation.preferred != key ||
		math.Abs(day*allocation.burnRate(state, state.accounts["a"], quota.Window7Day)-5) > 1e-9 ||
		math.Abs(day*allocation.burnRate(state, state.accounts["b"], quota.Window7Day)-43) > 1e-9 {
		t.Fatalf("allocation disagrees with constrained deadline priority: %+v", allocation)
	}
}

func TestWeeklyHintMixExpiresBeforeCreditDeadline(t *testing.T) {
	now := time.Unix(100000, 0).UTC()
	refill := now.Add(7 * 24 * time.Hour)
	expires := now.Add(3 * time.Hour)
	a := workloadTestAccount("a", 5, refill)
	a.Credits = []ResetScheduleCreditInput{{ID: "credit", ExpiresAt: &expires, Supported: true}}
	perHour := 1 / time.Hour.Seconds()
	input := ResetScheduleInput{
		Now: now, AdaptivePace: true, Accounts: []ResetScheduleAccountInput{a, workloadTestAccount("b", 50, refill)},
		Workloads: []ResetWorkload{{EligibleAccounts: []string{"a", "b"}, BurnUnitsPerS: 2 * perHour}},
		DemandHint: &quota.DemandHint{Start: now, Until: now.Add(time.Hour), Multiplier: 2, ReferenceRate: 4 * perHour, OrdinaryKnown: true, OrdinaryRate: 2 * perHour,
			AccountRates: map[string]float64{"a": 0, "b": 4 * perHour},
			Workloads:    []quota.DemandHintWorkload{{EligibleAccounts: []string{"b"}, BurnUnitsPerS: 4 * perHour}},
		},
	}
	state, blocks := normaliseResetScheduleInput(input)
	if len(blocks) != 0 {
		t.Fatal(blocks)
	}
	_, _, pace, missing := weeklyDeadlineAdvice(state)
	if pace != 126 || math.Abs(missing-1) > 1e-9 {
		t.Fatalf("A needs 5 by +3h, only 4 can reach it after hint expiry: %d%%, shortfall %g", pace, missing)
	}
	last := demandPhaseStateAt(t, state, expires)
	ra := last.accounts["a"].windows[quota.Window7Day].remaining
	rb := last.accounts["b"].windows[quota.Window7Day].remaining
	if math.Abs(ra-1) > 1e-9 || math.Abs(rb-42) > 1e-9 {
		t.Fatalf("expected one hour of B-only then two hours of portable traffic aimed at A; remaining A=%g B=%g", ra, rb)
	}
}

func TestWeeklyRestrictedWorkUsesNextEligibleUrgentAccount(t *testing.T) {
	now := time.Unix(100000, 0).UTC()
	refill := now.Add(4 * 24 * time.Hour)
	expiry := now.Add(48 * time.Hour)
	a, b, c := workloadTestAccount("a", 10, refill), workloadTestAccount("z-b", 20, refill), workloadTestAccount("a-c", 60, refill)
	for _, account := range []*ResetScheduleAccountInput{&a, &b, &c} {
		account.Credits = []ResetScheduleCreditInput{{ID: "grant", Supported: true, ExpiresAt: &expiry}}
	}
	input := ResetScheduleInput{Now: now, AdaptivePace: true, Accounts: []ResetScheduleAccountInput{c, a, b},
		Workloads: []ResetWorkload{
			{EligibleAccounts: []string{"a", "z-b", "a-c"}, BurnUnitsPerS: 2 / time.Hour.Seconds()},
			{EligibleAccounts: []string{"z-b", "a-c"}, BurnUnitsPerS: 1 / time.Hour.Seconds()},
		},
	}
	state, blocks := normaliseResetScheduleInput(input)
	if len(blocks) != 0 {
		t.Fatal(blocks)
	}
	advanced := advanceSimulationTo(state, now.Add(time.Hour))
	for key, want := range map[string]float64{"a": 8, "z-b": 19, "a-c": 60} {
		if got := advanced.accounts[key].windows[quota.Window7Day].remaining; math.Abs(got-want) > 1e-9 {
			t.Fatalf("eligible B/C work must drain B before C: %s left %g, want %g", key, got, want)
		}
	}
	targets := decideWeekly(input, state, ResetSchedule{}).RoutePriorities
	if len(targets) != 3 || targets[0].Account != "a" || targets[1].Account != "z-b" || targets[2].Account != "a-c" {
		t.Fatalf("publication disagrees with the allocated ordering A,B,C: %+v", targets)
	}
}
