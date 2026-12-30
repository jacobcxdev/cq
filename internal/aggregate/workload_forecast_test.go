package aggregate

import (
	"math"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/quota"
)

func TestWeeklyWorkloadForecastIsTemporaryAndKeepsObservedBurn(t *testing.T) {
	now := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	base, busy := .01, .03
	ends := now.Add(5 * time.Minute)
	input := ResetScheduleInput{Now: now, Accounts: []ResetScheduleAccountInput{}}
	var reports []quota.Result
	for _, key := range []string{"a", "b"} {
		acc := scheduleTestAccount(now, key, 20, 90, base, ResetScheduleCreditInput{})
		acc.Credits = nil
		delete(acc.Windows, quota.Window5Hour)
		w := acc.Windows[quota.Window7Day]
		w.RateSource = ResetRateObserved
		var short *quota.WorkloadForecast
		if key == "a" {
			short = &quota.WorkloadForecast{Rate: busy, Until: ends}
		}
		w.WorkloadForecast = short
		acc.Windows[quota.Window7Day] = w
		input.Accounts = append(input.Accounts, acc)
		reports = append(reports, quota.Result{AccountKey: key, Status: quota.StatusOK, Plan: "Pro", Windows: map[quota.WindowName]quota.Window{quota.Window7Day: {RemainingPct: 90, ResetAtUnix: w.ResetAt.Unix(), RecentBurnRate: &base, WorkloadForecast: short}}})
	}
	state, blocks := normaliseResetScheduleInput(input)
	if len(blocks) != 0 {
		t.Fatal(blocks)
	}
	// First interval includes one busier account. The ordinary window follows.
	if got := weeklyDemandBetween(state, now, ends.Add(5*time.Minute)); math.Abs(got-360) > 1e-6 {
		t.Fatalf("expected 240+120 weighted points, got %g", got)
	}
	plan := decideWeekly(input, state, ResetSchedule{})
	report := weeklyPlanForResults(reports, now)
	if report == nil || plan.ObservedRate != .4 || report.ObservedRate != plan.ObservedRate || !report.FreeGapAt.Equal(plan.FreeGapAt) {
		t.Fatalf("planned=%+v reported=%+v", plan, report)
	}
	// A local workload correction cannot move a restricted class's burn into another pool.
	input.Workloads = []ResetWorkload{{EligibleAccounts: []string{"a"}, BurnUnitsPerS: .2}, {EligibleAccounts: []string{"b"}, BurnUnitsPerS: .2}}
	restricted, _ := normaliseResetScheduleInput(input)
	if got := weeklyDemandBetween(restricted, now, ends); math.Abs(got-120) > 1e-6 {
		t.Fatalf("independent classes inherited one account's forecast: %g", got)
	}
}

func TestWeeklyWorkloadExplainsOnlyChangesToContinuity(t *testing.T) {
	now := time.Unix(1800000000, 0).UTC()
	for _, tc := range []struct {
		remaining float64
		explains  bool
	}{{8, true}, {80, false}} {
		w := resetTestWindow(tc.remaining, now.Add(10*time.Minute), 7*24*time.Hour, .01)
		w.RateSource = ResetRateObserved
		w.WorkloadForecast = &quota.WorkloadForecast{Rate: .03, Until: now.Add(5 * time.Minute)}
		input := ResetScheduleInput{Now: now, Accounts: []ResetScheduleAccountInput{{Key: "a", Multiplier: 1, Windows: map[quota.WindowName]ResetScheduleWindowInput{quota.Window7Day: w}}}}
		state, err := normaliseResetScheduleInput(input)
		if len(err) > 0 {
			t.Fatal(err)
		}
		plan := decideWeekly(input, state, ResetSchedule{})
		if !plan.WorkloadUntil.IsZero() != tc.explains {
			t.Fatalf("balance %v: %+v", tc.remaining, plan)
		}
	}
}

func TestWorkloadForecastFollowsItsPhysicalClass(t *testing.T) {
	now := time.Unix(1800000000, 0).UTC()
	input := ResetScheduleInput{Now: now}
	for _, key := range []string{"a", "b"} {
		w := resetTestWindow(50, now.Add(24*time.Hour), 7*24*time.Hour, .01)
		w.RateSource = ResetRateObserved
		if key == "a" {
			w.WorkloadForecast = &quota.WorkloadForecast{Rate: .03, Until: now.Add(5 * time.Minute)}
		}
		input.Accounts = append(input.Accounts, ResetScheduleAccountInput{Key: key, Multiplier: 1, Windows: map[quota.WindowName]ResetScheduleWindowInput{quota.Window7Day: w}})
		input.Workloads = append(input.Workloads, ResetWorkload{AccountKey: key, EligibleAccounts: []string{key}, BurnUnitsPerS: .01})
	}
	s, blocks := normaliseResetScheduleInput(input)
	if len(blocks) > 0 {
		t.Fatal(blocks)
	}
	if a, b := weeklyEligibleDemand(s, "a"), weeklyEligibleDemand(s, "b"); math.Abs(a-.03) > 1e-9 || math.Abs(b-.01) > 1e-9 {
		t.Fatalf("calibrated class mix %g/%g", a, b)
	}
	after := demandPhaseStateAt(t, s, now.Add(5*time.Minute+time.Second))
	if a, b := weeklyEligibleDemand(after, "a"), weeklyEligibleDemand(after, "b"); math.Abs(a-.01) > 1e-9 || math.Abs(b-.01) > 1e-9 {
		t.Fatalf("ordinary class mix %g/%g", a, b)
	}
}

func TestWorkloadForecastChangesMixEvenWithSameTotal(t *testing.T) {
	now := time.Unix(1800000000, 0).UTC()
	input := ResetScheduleInput{Now: now}
	for i, key := range []string{"a", "b"} {
		w := resetTestWindow(90, now.Add(24*time.Hour), 7*24*time.Hour, .02)
		w.RateSource = ResetRateObserved
		w.WorkloadForecast = &quota.WorkloadForecast{Rate: []float64{.03, .01}[i], Until: now.Add(time.Duration(2+i) * time.Minute)}
		input.Accounts = append(input.Accounts, ResetScheduleAccountInput{Key: key, Multiplier: 1, Windows: map[quota.WindowName]ResetScheduleWindowInput{quota.Window7Day: w}})
		input.Workloads = append(input.Workloads, ResetWorkload{AccountKey: key, EligibleAccounts: []string{key}, BurnUnitsPerS: .02})
	}
	s, blocks := normaliseResetScheduleInput(input)
	if len(blocks) > 0 {
		t.Fatal(blocks)
	}
	for i, want := range []struct{ a, b float64 }{{.03, .01}, {.02, .01}, {.02, .02}} {
		if i > 0 {
			s = demandPhaseStateAt(t, s, now.Add(time.Duration(1+i)*time.Minute+time.Second))
		}
		if a, b := weeklyEligibleDemand(s, "a"), weeklyEligibleDemand(s, "b"); math.Abs(a-want.a) > 1e-9 || math.Abs(b-want.b) > 1e-9 {
			t.Fatalf("phase %d class rate %g/%g", i, a, b)
		}
	}
}

func TestUnpublishedReportAndSubsetPreserveWorkloadEligibility(t *testing.T) {
	now := time.Unix(1800000000, 0).UTC()
	rateA, rateB := .02, .001
	var rows []quota.Result
	for i, key := range []string{"a", "b"} {
		rate := []*float64{&rateA, &rateB}[i]
		w := quota.Window{RemainingPct: []int{6, 99}[i], ResetAtUnix: now.Add(20 * time.Minute).Unix(), RecentBurnRate: rate}
		rows = append(rows, quota.Result{AccountKey: key, WeeklyEligibleAccounts: [][]string{{"a"}, {"b"}}[i], Status: quota.StatusOK, Plan: "plus", Windows: map[quota.WindowName]quota.Window{quota.Window7Day: w}})
	}
	p := weeklyPlanForResults(rows, now)
	if p == nil || p.FreeGapAt.IsZero() || !p.FreeGapAt.Before(now.Add(6*time.Minute)) {
		t.Fatalf("an unavailable account cannot absorb restricted work: %+v", p)
	}
	cached := append([]quota.Result(nil), rows...)
	for i := range cached {
		cached[i].CacheAge = 20
		cached[i].CachedWeeklyBalance = true
	}
	if next := weeklyPlanForResults(cached, now.Add(20*time.Second)); next == nil || !next.FreeGapAt.Equal(p.FreeGapAt) {
		t.Fatalf("rereading cached pinned work moved its first gap: %+v", next)
	}
	cached[0].WeeklyEligibleAccounts = []string{"a", "b"}
	if next := weeklyPlanForResults(cached, now.Add(20*time.Second)); next == nil || (!next.FreeGapAt.IsZero() && next.FreeGapAt.Before(next.Until)) {
		t.Fatalf("portable cached work did not last through refill: %+v", next)
	}
	onlyA := weeklyPlanForResults(rows[:1], now)
	if onlyA == nil || !onlyA.FreeGapAt.Equal(now.Add(5*time.Minute)) {
		t.Fatalf("subset: %+v", onlyA)
	}
	rows[0].WeeklyEligibleAccounts = []string{"a", "outside"}
	uncertain := weeklyPlanForResults(rows, now)
	if uncertain == nil || !uncertain.LimitedScope || uncertain.Advice != "" || !uncertain.FreeGapAt.IsZero() || !uncertain.Until.Equal(now.Add(20*time.Minute)) {
		t.Fatalf("portable demand leaving this view produced a definite gap: %+v", uncertain)
	}
	idle := 0.0
	w := rows[0].Windows[quota.Window7Day]
	w.RecentBurnRate = &idle
	rows[0].Windows[quota.Window7Day] = w
	known := weeklyPlanForResults(rows, now)
	if known == nil || known.LimitedScope {
		t.Fatalf("observed idle class cannot mask available evidence: %+v", known)
	}

}

func TestCycleRateUsesLastConfirmedRedemption(t *testing.T) {
	now := time.Unix(1800000000, 0).UTC()
	const day = time.Hour * 24
	// The provider still advertises a refill five days from now, but the
	// last confirmed redemption was yesterday. Forty points remain.
	w := ResetScheduleWindowInput{RemainingPct: 40, Period: 7 * day, ResetAt: now.Add(5 * day), RateSource: ResetRateCycleAverage, BurnPctPerS: 60 / day.Seconds()}
	rate, ok := resetWindowRate(w, now)
	if !ok || rate != w.BurnPctPerS {
		t.Fatalf("want 60 points/day observed since credit; got %g", rate*day.Seconds())
	}
}
