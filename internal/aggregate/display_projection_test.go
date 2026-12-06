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
	applyWeeklyDecision(&result, &quota.WeeklyPlan{LimitedScope: true}, now.Unix())
	if result.GaugeRatio != 0 || result.GaugePos != -1 {
		t.Fatalf("unattributed pool retained another forecast's gauge: %+v", result)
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
