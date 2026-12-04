package aggregate

import (
	"math"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/quota"
)

// Run the production event loop to immediately before an event at 'until'.
func demandPhaseStateAt(t *testing.T, state simulationState, until time.Time) simulationState {
	t.Helper()
	for state.now.Before(until) {
		event, ok := nextSimulationEvent(state)
		if !ok || !event.at.Before(until) {
			return advanceSimulationTo(state, until)
		}
		state = advanceSimulationTo(state, event.at)
		state = processSimulationEvent(state, event)
	}
	return state
}

func TestWeeklyDemandHintEndsBeforeFreeRefill(t *testing.T) {
	now := time.Unix(1_000_000, 0).UTC()
	hour := time.Hour.Seconds()
	refill := now.Add(8 * time.Hour)
	hint := &quota.DemandHint{Start: now, Until: now.Add(2 * time.Hour), Multiplier: 2, ReferenceRate: 3 / hour, OrdinaryKnown: true, OrdinaryRate: 2 / hour}
	input := ResetScheduleInput{Now: now, AdaptivePace: true, Accounts: []ResetScheduleAccountInput{{
		Key: "account", Multiplier: 1, Windows: map[quota.WindowName]ResetScheduleWindowInput{
			quota.Window7Day: resetTestWindow(30, refill, 7*24*time.Hour, 6/hour),
		},
	}}, DemandHint: hint}
	initial, blockers := normaliseResetScheduleInput(input)
	if len(blockers) != 0 {
		t.Fatal(blockers)
	}
	for _, tc := range []struct{ factor, wantMid, wantEnd float64 }{{1, 18, 6}, {0.5, 24, 18}} {
		branch := cloneSimulationState(initial)
		branch.paceUntil, branch.pacePercent = refill, int(100*tc.factor)
		mid := demandPhaseStateAt(t, branch, hint.Until)
		final := demandPhaseStateAt(t, mid, refill)
		if got := mid.accounts["account"].windows[quota.Window7Day].remaining; math.Abs(got-tc.wantMid) > 1e-9 {
			t.Errorf("after burst = %g, want %g", got, tc.wantMid)
		}
		if got := final.accounts["account"].windows[quota.Window7Day].remaining; math.Abs(got-tc.wantEnd) > 1e-9 {
			t.Errorf("at free refill = %g, want %g", got, tc.wantEnd)
		}
		if final.objective.GapDurationSeconds != 0 {
			t.Errorf("unexpected gap: %+v", final.objective)
		}
	}
	plan := RecommendResetSchedule(input).WeeklyPlan
	if plan == nil || plan.Advice != quota.PaceKeep || !plan.HintUntil.Equal(hint.Until) || !plan.SustainedGapAt.Equal(now.Add(5*time.Hour)) || math.Abs(plan.RemainingAtRefill-6) > 1e-9 {
		t.Fatalf("hinted weekly advice = %+v", plan)
	}
	if initial.totalDemand[quota.Window7Day] != 6/hour {
		t.Fatal("scaled branch changed original hint rate")
	}
	// Updating the expectation changes the forecast but cannot rewrite measured burn.
	lighter := *hint
	lighter.Multiplier = 0.5 // 1.5/h requested vs 6/h observed
	input.DemandHint = &lighter
	light := RecommendResetSchedule(input).WeeklyPlan
	if light == nil || light.ObservedRate != 6/hour || math.Abs(light.RemainingAtRefill-15) > 1e-9 {
		t.Fatalf("hint replaced actual burn: %+v", light)
	}
	// Actual expiry resumes the freshly observed rate; a busy batch may overrun.
	input.Now = hint.Until
	fresh, _ := normaliseResetScheduleInput(input)
	if fresh.totalDemand[quota.Window7Day] != 6/hour {
		t.Fatal("expired hint masked observed demand")
	}
}

func TestWeeklyDemandChangesAfterNaturalRefill(t *testing.T) {
	now := time.Unix(1_000_000, 0).UTC()
	day := 24 * time.Hour
	refill := now.Add(3 * day)
	input := ResetScheduleInput{Now: now, AdaptivePace: true, Accounts: []ResetScheduleAccountInput{{Key: "account", Multiplier: 1, Windows: map[quota.WindowName]ResetScheduleWindowInput{
		quota.Window7Day: resetTestWindow(30, refill, 7*day, 10/day.Seconds()),
	}}}, DemandPhases: []ResetDemandPhase{{From: refill, Rate: 120 / day.Seconds()}}}
	state, blockers := normaliseResetScheduleInput(input)
	if len(blockers) != 0 {
		t.Fatal(blockers)
	}
	state = demandPhaseStateAt(t, state, refill)
	if got := state.accounts["account"].windows[quota.Window7Day].remaining; math.Abs(got) > 1e-8 {
		t.Fatalf("before natural refill: %g remaining", got)
	}
	state = processSimulationEvent(state, simulationEvent{at: refill, kind: simulationEventNaturalReset, window: quota.Window7Day, accountKey: "account"})
	event, ok := nextSimulationEvent(state)
	if !ok || event.kind != simulationEventExhaustion || !event.at.Equal(refill.Add(20*time.Hour)) {
		t.Fatalf("next exhaustion = %+v, want 20h after free refill", event)
	}
}

func TestWeeklyPlanComparesBothSidesOfRefill(t *testing.T) {
	now := time.Unix(1_000_000, 0).UTC()
	day := 24 * time.Hour
	for _, tt := range []struct {
		name                  string
		points, before, after float64
		changeAt, wantUseAt   time.Duration
	}{
		{"wait and drain after free refill", 30, 10, 120, 3 * day, 3*day + 20*time.Hour},
		{"redeem before useful workload ends", 20, 20, 0, 2 * day, day},
	} {
		t.Run(tt.name, func(t *testing.T) {
			expiry := now.Add(4 * day)
			account := scheduleTestAccount(now, "a", 1, tt.points, tt.before/day.Seconds(), ResetScheduleCreditInput{ID: "credit", Supported: true, ExpiresAt: &expiry})
			delete(account.Windows, quota.Window5Hour)
			account.Windows[quota.Window7Day] = resetTestWindow(tt.points, now.Add(3*day), 7*day, tt.before/day.Seconds())
			got := RecommendResetSchedule(ResetScheduleInput{Now: now, Accounts: []ResetScheduleAccountInput{account}, AdaptivePace: true, DemandPhases: []ResetDemandPhase{{From: now.Add(tt.changeAt), Rate: tt.after / day.Seconds()}}})
			if !got.Complete || len(got.Items) != 1 || !got.Items[0].UseAt.Equal(now.Add(tt.wantUseAt)) {
				t.Fatalf("redemption = %+v blockers=%+v, want %v", got.Items, got.Blockers, tt.wantUseAt)
			}
		})
	}
}

func TestWeeklyDemandBetweenRespectsHintAndIdlePeriods(t *testing.T) {
	now := time.Unix(1_000_000, 0).UTC()
	h := time.Hour
	state := simulationState{now: now, totalDemand: map[quota.WindowName]float64{quota.Window7Day: 1 / h.Seconds()}}
	hint := &quota.DemandHint{Start: now, Until: now.Add(2 * h), ReferenceRate: 6 / h.Seconds(), Multiplier: 1, OrdinaryKnown: true, OrdinaryRate: 2 / h.Seconds()}
	if !setResetDemandPhases(&state, []ResetDemandPhase{{From: now.Add(6 * h), Rate: 0}}, hint) {
		t.Fatal("valid hint refused")
	}
	for _, tc := range []struct {
		from, until time.Duration
		want        float64
	}{{0, 8 * h, 20}, {h, 5 * h, 12}, {2 * h, 6 * h, 8}, {6 * h, 12 * h, 0}, {5 * h, 5 * h, 0}} {
		got := weeklyDemandBetween(state, now.Add(tc.from), now.Add(tc.until))
		if math.Abs(got-tc.want) > 1e-9 {
			t.Errorf("work between %v and %v = %g, want %g", tc.from, tc.until, got, tc.want)
		}
	}
}

func TestResetDemandPhasesRejectInvalidInput(t *testing.T) {
	now := time.Unix(1_000_000, 0).UTC()
	for _, input := range [][]ResetDemandPhase{{{From: now, Rate: -1}}, {{From: now, Rate: math.Inf(1)}}, {{From: now, Rate: math.NaN()}}, {{Rate: 1}}, {{From: now}, {From: now, Rate: 1}}} {
		state := simulationState{now: now, totalDemand: map[quota.WindowName]float64{quota.Window7Day: 1}}
		if setResetDemandPhases(&state, input, nil) {
			t.Errorf("accepted invalid demand %+v", input)
		}
	}
}

func TestAdaptiveBridgeUsesWorkThroughChangingDemand(t *testing.T) {
	now := time.Unix(1_000_000, 0).UTC()
	h := time.Hour
	input := ResetScheduleInput{Now: now, AdaptivePace: true, DemandPhases: []ResetDemandPhase{{From: now.Add(4 * h), Rate: 12 / h.Seconds()}}, Accounts: []ResetScheduleAccountInput{{Key: "account", Multiplier: 1, Windows: map[quota.WindowName]ResetScheduleWindowInput{
		quota.Window7Day: resetTestWindow(12, now.Add(8*h), 7*24*h, 6/h.Seconds()),
	}}}}
	got := RecommendResetSchedule(input)
	// 4h * 6/h + 4h * 12/h = 72 points; with 12 available, 16% is the
	// fastest safe whole percentage. A duration-only bridge promises 25%.
	if !got.Complete || got.NextPace == nil || got.NextPace.Percent != 16 || got.WeeklyPlan == nil || got.WeeklyPlan.TargetPct == nil || *got.WeeklyPlan.TargetPct != 16 {
		t.Fatalf("phase=%+v weekly=%+v blockers=%+v", got.NextPace, got.WeeklyPlan, got.Blockers)
	}
}

func TestWeeklyDeadlineUsesWorkAcrossEveryPhase(t *testing.T) {
	day := 24 * time.Hour
	for _, explicitClass := range []bool{false, true} {
		state := competingDeadlineFixture(t, 0)
		if explicitClass {
			if !setResetWorkloads(&state, []ResetWorkload{{BurnUnitsPerS: 1, EligibleAccounts: sortedSimulationAccountKeys(state)}}) {
				t.Fatal("invalid fixture")
			}
			state.totalDemand[quota.Window7Day] = 0
		}
		if !setResetDemandPhases(&state, []ResetDemandPhase{{From: state.now.Add(day), Rate: 75 / day.Seconds()}}, nil) {
			t.Fatal("invalid fixture")
		}
		_, _, pct, shortfall := weeklyDeadlineAdvice(state)
		if pct != 121 || math.Abs(shortfall-15) > 1e-9 {
			t.Fatalf("90 required, 75 work available in day two: classified=%t pct=%d shortfall=%g", explicitClass, pct, shortfall)
		}
	}
}

func TestWeeklyDeadlineWaitsForKnownPostRefillBurst(t *testing.T) {
	day := 24 * time.Hour
	state := competingDeadlineFixture(t, 10)
	acct := state.accounts["z-smaller"]
	reset := acct.windows[quota.Window7Day].resetAt
	expiry := reset.Add(day)
	c := simulationCredit{supported: true, accountKey: acct.key, expiresAt: &expiry}
	if !setResetDemandPhases(&state, []ResetDemandPhase{{From: reset, Rate: 120 / day.Seconds()}}, nil) {
		t.Fatal("invalid fixture")
	}
	if by := weeklyCreditDeadline(state, acct, c); !by.IsZero() {
		t.Fatalf("forecast 120 eligible units after refill, got early deadline %v", by)
	}
}
