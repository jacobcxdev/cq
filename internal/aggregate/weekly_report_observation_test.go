package aggregate

import (
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/quota"
)

func TestWeeklyReportRefreshesContradictedRunway(t *testing.T) {
	start := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	reset := start.Add(48 * time.Hour)
	rate := 20.0 / (24 * time.Hour).Seconds()
	sample := func(key string, balance int) quota.Result {
		r := codexForecastAccount(key, balance, reset.Unix())
		w := r.Windows[quota.Window7Day]
		w.RecentBurnRate = &rate
		r.Windows[quota.Window7Day] = w
		return r
	}
	now := start.Add(time.Minute)
	for _, tc := range []struct {
		name              string
		initial, observed int
		want              quota.PaceAdvice
	}{
		{"newly exhausted", 30, 0, quota.PaceNeedsRefill},
		{"quota available again", 0, 30, quota.PaceSlowDown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			published := weeklyPlanForResults([]quota.Result{sample("a", tc.initial)}, start)
			published.Revision = 42
			published.CreditID, published.CreditAt = "old", start.Add(36*time.Hour)
			row := sample("a", tc.observed)
			row.BankedResets = &quota.BankedResetForecast{WeeklyPlan: published, ScheduledAtUnix: []int64{published.CreditAt.Unix()}}
			windows, _ := Compute([]quota.Result{row}, now.Unix(), "codex", nil)
			actual := windows[quota.Window7Day]
			p := actual.WeeklyPlan
			if p == nil || !p.AsOf.Equal(now) || p.Advice != tc.want || p.CreditID != "" || p.DriftPct == nil || *p.DriftPct != tc.observed-tc.initial {
				t.Fatalf("fresh %d%% did not replace %d%% runway while retaining drift: %+v", tc.observed, tc.initial, p)
			}
			if tc.observed == 0 && (!p.FreeGapAt.Equal(now) || actual.Burndown != 0) {
				t.Fatalf("exhausted account shows a future runway: %+v", actual)
			}
			if tc.observed > 0 && (!p.FreeGapAt.Equal(now.Add(36*time.Hour)) || actual.Burndown != 36*3600) {
				t.Fatalf("recovered account shows an immediate gap: %+v", actual)
			}
		})
	}
	t.Run("stale subset", func(t *testing.T) {
		p := weeklyPlanForResults([]quota.Result{sample("a", 30), sample("b", 30)}, start)
		p.Revision, p.CreditID, p.CreditAccount, p.CreditAt = 42, "old", "a", start.Add(36*time.Hour)
		row := sample("a", 0)
		row.BankedResets = &quota.BankedResetForecast{WeeklyPlan: p}
		w, _ := Compute([]quota.Result{row}, now.Unix(), "codex", nil)
		view := w[quota.Window7Day].WeeklyPlan
		if view == nil || !view.LimitedScope || view.Advice != "" || view.CreditID != "" || !view.Until.Equal(reset) {
			t.Fatalf("contradicted partial publication should only describe known supply: %+v", view)
		}
	})
}

func TestSharedWeeklyPlanReusesOnlyMatchingCachedBalance(t *testing.T) {
	start := time.Unix(50_000, 0).UTC()
	reset := start.Add(48 * time.Hour)
	row := codexForecastAccount("a", 30, reset.Unix())
	plan := weeklyPlanForResults([]quota.Result{row}, start)
	plan.Revision, plan.CreditID = 17, "credit"
	plan.CreditAt = start.Add(36 * time.Hour)
	row.CacheAge = 2
	row.BankedResets = &quota.BankedResetForecast{WeeklyPlan: plan, SharedWeeklyPlan: true}
	copy := ReconcileWeeklyObservations([]quota.Result{row}, start.Add(3*time.Second))
	if copy[0].BankedResets.WeeklyPlan == nil {
		t.Fatal("matching cached balance hid authenticated shared forecast")
	}
	w := row.Windows[quota.Window7Day]
	w.RemainingPct = 0
	row.Windows[quota.Window7Day] = w
	copy = ReconcileWeeklyObservations([]quota.Result{row}, start.Add(3*time.Second))
	if copy[0].BankedResets.WeeklyPlan != nil {
		t.Fatal("contradictory cached balance retained shared advice")
	}
}
