package app

import (
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/aggregate"
	"github.com/jacobcxdev/cq/internal/history"
	"github.com/jacobcxdev/cq/internal/provider"
	"github.com/jacobcxdev/cq/internal/provider/codex"
	"github.com/jacobcxdev/cq/internal/quota"
)

func TestResetRecommendationAndReportCarrySameWorkloadForecast(t *testing.T) {
	now := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	app, _, usage, _ := completeResetApp(now)
	base := .01
	forecast := &quota.WorkloadForecast{Rate: .03, Until: now.Add(5 * time.Minute)}
	estimates := history.RateEstimates{{AccountKey: "acct-a", ProviderID: "codex", Window: "7d"}: {Samples: 4, RecentRatePctPerS: &base, WorkloadForecast: forecast}}
	app.History = &recordingResetHistory{estimates: estimates}
	inputs, err := app.readResetRecommendation(t.Context(), true, now, &codex.ResetAutomationState{})
	if err != nil {
		t.Fatal(err)
	}
	week := inputs.portfolio.Accounts[0].Windows[quota.Window7Day]
	if week.WorkloadForecast != forecast || week.RateSource != aggregate.ResetRateObserved || week.BurnPctPerS != base {
		t.Fatalf("scheduler weekly estimate %+v", week)
	}
	rows := map[provider.ID][]quota.Result{provider.Codex: usage.results}
	attachRecentBurnRates(rows, estimates)
	w := rows[provider.Codex][0].Windows[quota.Window7Day]
	if w.WorkloadForecast != forecast || w.RecentBurnRate == nil || *w.RecentBurnRate != base || usage.results[0].Windows[quota.Window7Day].WorkloadForecast != nil {
		t.Fatalf("report weekly estimate %+v", w)
	}
}

func TestResetPlannerKeepsCycleEstimateSeparateFromMeasuredIdle(t *testing.T) {
	now := time.Unix(1800000000, 0).UTC()
	a, b, u, _ := completeResetApp(now)
	b.snapshot.Accounts = b.snapshot.Accounts[:2]
	u.results = u.results[:2]
	idle := 0.0
	a.History = &recordingResetHistory{estimates: history.RateEstimates{{ProviderID: "codex", AccountKey: "acct-b", Window: "7d"}: {Samples: 3, RecentRatePctPerS: &idle}}}
	for i := range u.results {
		u.results[i].Windows = map[quota.WindowName]quota.Window{quota.Window7Day: {RemainingPct: 40, ResetAtUnix: now.Add(5 * 24 * time.Hour).Unix()}}
	}
	input, err := a.readResetRecommendation(t.Context(), true, now, &codex.ResetAutomationState{Entries: []codex.ResetAutomationEntry{{AccountKey: "account-a", State: codex.ResetAutomationCompleted, Outcome: codex.ConsumeReset, UpdatedAt: now.Add(-24 * time.Hour)}}})
	if err != nil {
		t.Fatal(err)
	}
	cycle := input.portfolio.Accounts[0].Windows[quota.Window7Day]
	zero := input.portfolio.Accounts[1].Windows[quota.Window7Day]
	if cycle.RateSource != aggregate.ResetRateCycleAverage || cycle.BurnPctPerS != 60/(24*time.Hour).Seconds() || zero.RateSource != aggregate.ResetRateObserved || zero.BurnPctPerS != 0 {
		t.Fatalf("recent credit cycle average=%+v, measured idle=%+v", cycle, zero)
	}
}

func TestReadOnlyResetRecommendationReusesWorkloadEvidence(t *testing.T) {
	now := time.Unix(1800000000, 0).UTC()
	a, _, _, _ := completeResetApp(now)
	recent := .002
	short := &quota.WorkloadForecast{Rate: .003, Until: now.Add(5 * time.Minute)}
	h := &hintHistory{}
	h.estimates = history.RateEstimates{{ProviderID: "codex", AccountKey: "acct-a", Window: "7d"}: {RecentRatePctPerS: &recent, WorkloadForecast: short}}
	a.History = h
	in, err := a.readResetRecommendation(t.Context(), false, now, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := in.portfolio.Accounts[0].Windows[quota.Window7Day]; got.WorkloadForecast != short || h.calls != 0 {
		t.Fatalf("read-only preview lost forecast or advanced history: %+v, writes=%d", got, h.calls)
	}
}

func TestReportSubsetIncludesExternalWorkThatCanReachIt(t *testing.T) {
	now := time.Unix(1800000000, 0).UTC()
	ar, br := .02, .03
	rows := map[provider.ID][]quota.Result{provider.Codex: {
		{AccountKey: "a", AccountID: "id-a", Plan: "plus", Status: quota.StatusOK, Windows: map[quota.WindowName]quota.Window{quota.Window7Day: {RemainingPct: 2, ResetAtUnix: now.Add(time.Hour).Unix()}}},
		{AccountKey: "b", AccountID: "id-b", Plan: "plus", Status: quota.StatusOK, Windows: map[quota.WindowName]quota.Window{quota.Window7Day: {RemainingPct: 85, ResetAtUnix: now.Add(time.Hour).Unix()}}},
	}}
	obs := history.RateEstimates{{ProviderID: "codex", AccountKey: "id-a", Window: "7d"}: {RecentRatePctPerS: &ar, EligibleAccounts: []string{"a"}}, {ProviderID: "codex", AccountKey: "id-b", Window: "7d"}: {RecentRatePctPerS: &br, EligibleAccounts: []string{"a", "b"}}}
	attachRecentBurnRates(rows, obs)
	a, _ := aggregate.Compute(rows[provider.Codex][:1], now.Unix(), "codex", nil)
	if w := a[quota.Window7Day].WeeklyPlan; w == nil || !w.LimitedScope {
		t.Fatalf("incoming workload was ignored by single-account view: %+v", w)
	}
}
