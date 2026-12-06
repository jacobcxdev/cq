package aggregate

import (
	"math"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/quota"
)

func TestWeeklyDisplayProjectionPreservesObservedClockAndGaugeRatio(t *testing.T) {
	now := time.Unix(50_000, 0)
	weekly := quota.PeriodFor(quota.Window7Day)
	a := codexForecastAccount("a", 9, now.Add(weekly/4).Unix())
	b := codexForecastAccount("b", 10, 0)
	// The second account has no observed reset. Its synthetic aggregate
	// period must not supersede a genuine reset time.
	accounts := []acctInfo{{result: a, multiplier: 20}, {result: b, multiplier: 20}}
	result, ok := computeWindow(quota.Window7Day, int64(weekly.Seconds()), accounts, now.Unix(), "codex", nil, 0)
	if !ok || result.NextNaturalRefillAtUnix != a.Windows[quota.Window7Day].ResetAtUnix {
		t.Fatalf("expected observed reset, got %+v", result)
	}
	if want := 91.0 / .75 / 200; math.Abs(result.GaugeRatio-want) > 1e-12 {
		t.Fatalf("ratio = %.12g, want %.12g", result.GaugeRatio, want)
	}
	unknown, _ := computeWindow(quota.Window7Day, int64(weekly.Seconds()), accounts[1:], now.Unix(), "codex", nil, 0)
	if unknown.NextNaturalRefillAtUnix != 0 || unknown.GaugeRatio != 0 || unknown.GaugePos != -1 {
		t.Fatalf("an inferred reset must not produce an observed clock or measurable ratio: %+v", unknown)
	}

	target := 137
	applyWeeklyDecision(&result, &quota.WeeklyPlan{Event: "credit_expiry", Until: now.Add(time.Hour), TargetPct: &target}, now.Unix())
	if result.NextRefillAtUnix != 0 || result.NextNaturalRefillAtUnix != a.Windows[quota.Window7Day].ResetAtUnix ||
		result.GaugeRatio != 100.0/137 || result.GaugePos != posFromRho(100.0/137) {
		t.Fatalf("expiry replaced a real clock or lost its exact gauge input: %+v", result)
	}
	applyWeeklyDecision(&result, &quota.WeeklyPlan{
		Until: now.Add(time.Hour), RateKnown: true, ObservedRate: 2,
		TargetPct: &target, PaceTargets: []quota.WeeklyPaceTarget{{Rate: 2.737}},
	}, now.Unix())
	if want := 2.0 / 2.737; math.Abs(result.GaugeRatio-want) > 1e-12 || result.GaugePos != posFromRho(100.0/137) {
		t.Fatalf("phased target should use unrounded rate while retaining the old gauge bucket: ratio=%g pos=%d", result.GaugeRatio, result.GaugePos)
	}

}

func TestLimitedWeeklyPoolKeepsItsOwnBurnMetrics(t *testing.T) {
	now := time.Unix(1_800_000_000, 0).UTC()
	refill := now.Add(48 * time.Hour)
	conditional := now.Add(time.Hour)
	for _, tc := range []struct {
		name    string
		balance int
		pin     bool
	}{
		{name: "gap", balance: 20},
		{name: "waste", balance: 80},
		{name: "no burn yet", balance: 100},
		{name: "fixed refill", balance: 20, pin: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := codexForecastAccount("a", tc.balance, refill.Unix())
			b := codexForecastAccount("outside", 20, refill.Unix())
			plan := weeklyPlanForResults([]quota.Result{a, b}, now)
			plan.CreditAt, plan.CreditAccount, plan.CreditID = conditional, "a", "conditional"
			a.BankedResets = &quota.BankedResetForecast{WeeklyPlan: plan, ScheduledAtUnix: []int64{conditional.Unix()}}
			var fixed *quota.BankedResetForecast
			next := refill
			if tc.pin {
				next = now.Add(8 * time.Hour)
				plan.PinnedCreditAt, plan.PinnedCreditAccount, plan.PinnedCreditID = next, "a", "fixed"
				a.BankedResets.ScheduledAtUnix = append(a.BankedResets.ScheduledAtUnix, next.Unix())
				fixed = &quota.BankedResetForecast{ScheduledAtUnix: []int64{next.Unix()}}
			}
			pool, _ := Compute([]quota.Result{a}, now.Unix(), "codex", nil)
			got := pool[quota.Window7Day]
			a.BankedResets = fixed
			period := quota.PeriodFor(quota.Window7Day)
			want, _ := computeWindow(quota.Window7Day, int64(period.Seconds()), []acctInfo{{result: a, multiplier: 20}}, now.Unix(), "codex", nil, 0)
			if got.WeeklyPlan == nil || !got.WeeklyPlan.LimitedScope || got.PaceAdvice != "" || got.NextRefillAtUnix != next.Unix() || got.ScheduledResetCount != want.ScheduledResetCount {
				t.Fatalf("scoped estimate leaked a pace recommendation or conditional refill: %+v", got)
			}
			if got.GaugePos != want.GaugePos || got.GaugeRatio != want.GaugeRatio || got.Burndown != want.Burndown ||
				got.GapStartS != want.GapStartS || got.GapDurationS != want.GapDurationS ||
				got.WastedPct != want.WastedPct || got.WasteDeadlineS != want.WasteDeadlineS {
				t.Fatalf("pool lost its own measured burn metrics: got %+v, want %+v", got, want)
			}
		})
	}
}

func TestAnnouncedDisplayProjectionCarriesItsOwnGaugeRatio(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	started := now.Add(-24 * time.Hour)
	weekly := quota.PeriodFor(quota.Window7Day)
	window := quota.Window{RemainingPct: 60, ResetAtUnix: started.Add(weekly).Unix()}
	announced := now.Add(11 * time.Hour)
	a := codexForecastAccount("a", window.RemainingPct, window.ResetAtUnix)
	a.BankedResets = &quota.BankedResetForecast{GlobalResetAtUnix: announced.Unix()}
	result, ok := computeWindow(quota.Window7Day, int64(weekly.Seconds()), []acctInfo{{result: a, multiplier: 20}}, now.Unix(), "codex", nil, announced.Unix())
	if !ok || result.AnnouncedResetForecast == nil {
		t.Fatalf("fixture must have an announced projection: %+v", result)
	}
	want := 40.0 / 24 * 11 / 60
	if ratio := result.AnnouncedResetForecast.GaugeRatio; math.Abs(ratio-want) > 1e-12 || ratio == result.GaugeRatio {
		t.Fatalf("global gauge ratio = %.12g, want %.12g, full window = %.12g", ratio, want, result.GaugeRatio)
	}
}

func TestDisplayProjectionShowsWasteAtFirstRefillDespiteLaterGap(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	firstRefill := now.Add(6 * time.Hour)
	window := func(remaining float64, reset time.Time, perHour float64) map[quota.WindowName]ResetScheduleWindowInput {
		w := resetTestWindow(remaining, reset, quota.PeriodFor(quota.Window7Day), perHour/time.Hour.Seconds())
		w.RateSource = ResetRateObserved
		return map[quota.WindowName]ResetScheduleWindowInput{quota.Window7Day: w}
	}
	input := ResetScheduleInput{
		Now: now, AdaptivePace: true,
		Accounts: []ResetScheduleAccountInput{
			{Key: "first", Multiplier: 1, Windows: window(4, firstRefill, .5)},
			{Key: "later", Multiplier: 1, Windows: window(20, now.Add(48*time.Hour), 1)},
		},
		Workloads: []ResetWorkload{
			{AccountKey: "first", EligibleAccounts: []string{"first"}, BurnUnitsPerS: .5 / time.Hour.Seconds()},
			{AccountKey: "later", EligibleAccounts: []string{"later"}, BurnUnitsPerS: 1 / time.Hour.Seconds()},
		},
	}
	state, blockers := normaliseResetScheduleInput(input)
	if len(blockers) != 0 {
		t.Fatal(blockers)
	}
	plan := decideWeekly(input, state, ResetSchedule{})
	if plan == nil || !plan.FreeGapAt.After(firstRefill) || plan.RemainingAtRefill <= 1 {
		t.Fatalf("fixture needs surviving quota and a later gap: %+v", plan)
	}
	var result quota.AggregateResult
	applyWeeklyDecision(&result, plan, now.Unix())
	if result.NextRefillWastePct == nil || *result.NextRefillWastePct != 1 ||
		result.NextRefillWasteAtUnix != firstRefill.Unix() || result.GapStartS <= 6*3600 {
		t.Fatalf("first-refill waste must be independent of surviving quota and later gap: %+v", result)
	}
}
