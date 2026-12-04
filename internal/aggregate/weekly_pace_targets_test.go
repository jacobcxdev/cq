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

func TestWeeklyPaceTargetsNeedMeasuredDenominator(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	for _, source := range []ResetRateSource{ResetRateObserved, ResetRateCycleAverage} {
		w := resetTestWindow(24, now.Add(4*time.Hour), 7*24*time.Hour, 0)
		w.RateSource = source
		w.Samples = 0
		input := ResetScheduleInput{Now: now, AdaptivePace: true, Accounts: []ResetScheduleAccountInput{{Key: "a", Multiplier: 1, Windows: map[quota.WindowName]ResetScheduleWindowInput{quota.Window7Day: w}}}, DemandHint: &quota.DemandHint{Start: now, Until: w.ResetAt, Multiplier: 2, ReferenceRate: 4 / time.Hour.Seconds()}}
		p := RecommendResetSchedule(input).WeeklyPlan
		if p == nil || p.TargetPct != nil || p.ObservedRate != 0 || p.RateKnown != (source == ResetRateObserved) || len(p.PaceTargets) != 1 || p.PaceTargets[0].Percent != nil || math.Abs(p.PaceTargets[0].Rate*time.Hour.Seconds()-6) > 1e-8 {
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
