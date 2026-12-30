package aggregate

import (
	"math"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/quota"
)

func TestWeeklyPaceTargetsCompareEachPhaseToMeasuredBurn(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	h := time.Hour
	// Observed 4/h. The forecast is 8/h for two hours then 4/h for two.
	// 18 points support 75% of those rates, i.e. 6/h then 3/h.
	for _, source := range []string{"hint", "calibrated"} {
		t.Run(source, func(t *testing.T) {
			w := resetTestWindow(18, now.Add(4*h), 7*24*h, 4/h.Seconds())
			w.RateSource = ResetRateObserved
			input := ResetScheduleInput{Now: now, AdaptivePace: true}
			if source == "hint" {
				input.DemandHint = &quota.DemandHint{Start: now, Until: now.Add(2 * h), Multiplier: 2, ReferenceRate: 4 / h.Seconds(), OrdinaryKnown: true, OrdinaryRate: 4 / h.Seconds()}
			} else {
				w.WorkloadForecast = &quota.WorkloadForecast{Until: now.Add(2 * h), Rate: 8 / h.Seconds()}
			}
			input.Accounts = []ResetScheduleAccountInput{{Key: "a", Multiplier: 1, Windows: map[quota.WindowName]ResetScheduleWindowInput{quota.Window7Day: w}}}
			p := RecommendResetSchedule(input).WeeklyPlan
			if p == nil || p.Advice != quota.PaceBurnHarder || p.TargetPct == nil || *p.TargetPct != 150 || len(p.PaceTargets) != 2 {
				t.Fatalf("wanted 150%% now, plan=%+v", p)
			}
			for i, want := range []int{150, 75} {
				phase := p.PaceTargets[i]
				if phase.Percent == nil || *phase.Percent != want || !phase.From.Equal(now.Add(time.Duration(i)*2*h)) || !phase.Until.Equal(now.Add(time.Duration(i+1)*2*h)) || math.Abs(phase.Rate*h.Seconds()-float64(want)*.04) > 1e-8 {
					t.Errorf("phase %d = %+v", i, phase)
				}
			}
			if math.Abs(p.RemainingAtRefill) > 1e-7 {
				t.Fatalf("converted percent altered simulation: %+v", p)
			}
		})
	}
}

func TestWeeklyPaceTargetsNeedPositiveBaseline(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	for _, source := range []ResetRateSource{ResetRateObserved, ResetRateCycleAverage} {
		w := resetTestWindow(24, now.Add(4*time.Hour), 7*24*time.Hour, 0)
		w.RateSource = source
		w.Samples = 0
		if source == ResetRateCycleAverage {
			w.RemainingPct = 100 // No consumption from which to estimate a rate.
		}
		input := ResetScheduleInput{Now: now, AdaptivePace: true, Accounts: []ResetScheduleAccountInput{{Key: "a", Multiplier: 1, Windows: map[quota.WindowName]ResetScheduleWindowInput{quota.Window7Day: w}}}, DemandHint: &quota.DemandHint{Start: now, Until: w.ResetAt, Multiplier: 2, ReferenceRate: 4 / time.Hour.Seconds()}}
		p := RecommendResetSchedule(input).WeeklyPlan
		want := 6.0
		if source == ResetRateCycleAverage {
			want = 8
		}
		if p == nil || p.TargetPct != nil || p.ObservedRate != 0 || p.RateKnown != (source == ResetRateObserved) || len(p.PaceTargets) != 1 || p.PaceTargets[0].Percent != nil || math.Abs(p.PaceTargets[0].Rate*time.Hour.Seconds()-want) > 1e-8 {
			t.Fatalf("source=%s want absolute rate only: %+v", source, p)
		}
	}
}

func TestWeeklyConditionalTargetsFollowCreditAcrossHintExpiry(t *testing.T) {
	now := time.Unix(1800000000, 0)
	h := time.Hour
	until := now.Add(8 * h)
	w := resetTestWindow(20, until, 7*24*h, 4/h.Seconds())
	account := ResetScheduleAccountInput{Key: "a", Multiplier: 1, Windows: map[quota.WindowName]ResetScheduleWindowInput{quota.Window7Day: w}, Credits: []ResetScheduleCreditInput{{ID: "grant", Supported: true}}}
	input := ResetScheduleInput{Now: now, AdaptivePace: true, Accounts: []ResetScheduleAccountInput{account}, DemandHint: &quota.DemandHint{Start: now, Until: now.Add(2 * h), Multiplier: 2, ReferenceRate: 4 / h.Seconds(), OrdinaryRate: 4 / h.Seconds(), OrdinaryKnown: true}}
	state, blockers := normaliseResetScheduleInput(input)
	if len(blockers) > 0 {
		t.Fatal(blockers)
	}
	at := now.Add(time.Hour)
	schedule := ResetSchedule{Items: []ResetScheduleItem{{AccountKey: "a", CreditID: "grant", UseAt: at}}, NextPace: &quota.ResetPacePhase{From: at, Until: until, Percent: 50}}
	p := decideWeekly(input, state, schedule)
	if p.NextPace != nil || len(p.CreditPaceTargets) != 2 || *p.CreditPaceTargets[0].Percent != 100 || *p.CreditPaceTargets[1].Percent != 50 {
		t.Fatalf("50%% of forecast becomes 100%% then 50%% of measured burn: %+v", p)
	}
}

func TestWeeklyPacePublishesThePaceBehindADeferredCredit(t *testing.T) {
	now := time.Date(2026, 12, 6, 10, 44, 58, 0, time.UTC)
	const observedRate = 0.07706952180906557
	freeRefill := now.Add(5 * 24 * time.Hour)
	account := ResetScheduleAccountInput{
		Key: "business", Multiplier: 5,
		Windows: map[quota.WindowName]ResetScheduleWindowInput{
			quota.Window7Day: {RemainingPct: 1, ResetAt: freeRefill, Period: 7 * 24 * time.Hour,
				BurnPctPerS: observedRate / 5, RateSource: ResetRateObserved},
		},
		Credits: []ResetScheduleCreditInput{{ID: "grant", Supported: true}},
	}
	input := ResetScheduleInput{Now: now, AdaptivePace: true, Accounts: []ResetScheduleAccountInput{account}}
	state, blockers := normaliseResetScheduleInput(input)
	if len(blockers) != 0 {
		t.Fatal(blockers)
	}
	rawGapAt := now.Add(64_876_489_209 * time.Nanosecond)
	creditAt := now.Add(926_806_988_702 * time.Nanosecond)
	schedule := ResetSchedule{
		Items:    []ResetScheduleItem{{AccountKey: account.Key, CreditID: "grant", UseAt: creditAt, AvoidedGapSec: 60}},
		NextPace: &quota.ResetPacePhase{From: now, Until: freeRefill, Percent: 7},
	}
	plan := decideWeekly(input, state, schedule)
	if !plan.FreeGapAt.Equal(rawGapAt) || !plan.CreditAt.Equal(creditAt) {
		t.Fatalf("expected distinct raw and paced clocks, got gap=%s credit=%s", plan.FreeGapAt, plan.CreditAt)
	}
	if targets := plan.CreditPaceTargets; len(targets) != 1 || targets[0].Percent == nil ||
		*targets[0].Percent != 7 || !targets[0].From.Equal(now) || !targets[0].Until.Equal(freeRefill) {
		t.Fatalf("missing the pace that accounts for the delayed credit: %+v", plan.CreditPaceTargets)
	}
	points := plan.Expected[account.Key]
	last := points[len(points)-1]
	if !last.At.Equal(creditAt) || math.Abs(last.Remaining) > 1e-9 {
		t.Fatalf("drift should follow depletion at the paced credit: %+v", points)
	}
}

func TestWeeklyPaceMixedRates(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	h := time.Hour
	// The 2x account contributes 4 points/h and the 1x account another 2.
	// Forecast 12/h then 6/h for two hours each. 27 points sustain 75%.
	measured := resetTestWindow(9, now.Add(4*h), 7*24*h, 2/h.Seconds())
	measured.RateSource = ResetRateObserved
	measured.WorkloadForecast = &quota.WorkloadForecast{Until: now.Add(2 * h), Rate: 5 / h.Seconds()}
	estimated := resetTestWindow(9, now.Add(4*h), 7*24*h, 2/h.Seconds())
	estimated.RateSource = ResetRateCycleAverage
	input := ResetScheduleInput{Now: now, AdaptivePace: true, Accounts: []ResetScheduleAccountInput{
		{Key: "active", Multiplier: 2, Windows: map[quota.WindowName]ResetScheduleWindowInput{quota.Window7Day: measured}},
		{Key: "other", Multiplier: 1, Windows: map[quota.WindowName]ResetScheduleWindowInput{quota.Window7Day: estimated}},
	}}
	p := RecommendResetSchedule(input).WeeklyPlan
	if p == nil || p.Advice != quota.PaceBurnHarder || p.TargetPct == nil || *p.TargetPct != 150 || len(p.PaceTargets) != 2 {
		t.Fatalf("want 150%% now with mixed rates, got %+v", p)
	}
	if p.RateKnown || p.ObservedRate != 0 {
		t.Fatal("published a partly estimated baseline as measured burn")
	}
	if later := p.PaceTargets[1].Percent; later == nil || *later != 75 {
		t.Fatalf("want 75%% after forecast expires, got %+v", p.PaceTargets)
	}
}

func TestWeeklyPaceDerivesCycleAverage(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	w := resetTestWindow(24, now.Add(4*time.Hour), 7*24*time.Hour, 0)
	w.RateSource = ResetRateCycleAverage
	input := ResetScheduleInput{Now: now, AdaptivePace: true,
		Accounts:   []ResetScheduleAccountInput{{Key: "a", Multiplier: 1, Windows: map[quota.WindowName]ResetScheduleWindowInput{quota.Window7Day: w}}},
		DemandHint: &quota.DemandHint{Start: now, Until: w.ResetAt, Multiplier: 2, ReferenceRate: 4 / time.Hour.Seconds()},
	}
	// 76 points used in 164 hours. 6 points/h is 1294% of that average.
	p := RecommendResetSchedule(input).WeeklyPlan
	if p == nil || p.TargetPct == nil || *p.TargetPct != 1294 || p.Advice != quota.PaceBurnHarder {
		t.Fatalf("missing cycle estimate: %+v", p)
	}
}
