package aggregate

import (
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/quota"
)

func TestWeeklyReportMatchesPublishedScopeAndEpochs(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	next := now.Add(48 * time.Hour)
	p := &quota.WeeklyPlan{Revision: 4, AsOf: now, Until: next, Event: "natural_weekly", Advice: quota.PaceKeep,
		Accounts: []string{"a", "b"}, ResetAt: map[string]time.Time{"a": next, "b": next}, CreditID: "portfolio-only", CreditAt: now.Add(24 * time.Hour)}
	a, b := codexForecastAccount("a", 30, next.Unix()), codexForecastAccount("b", 50, next.Unix())
	a.BankedResets = &quota.BankedResetForecast{WeeklyPlan: p}
	b.BankedResets = &quota.BankedResetForecast{WeeklyPlan: p}
	check := func(results []quota.Result, wantPublished bool) {
		t.Helper()
		w, _ := Compute(results, now.Unix(), "codex", nil)
		actual := w[quota.Window7Day].WeeklyPlan
		if actual == nil || (actual.CreditID == "portfolio-only") != wantPublished {
			t.Fatalf("wanted published=%t, got %+v", wantPublished, actual)
		}
	}
	check([]quota.Result{b, a}, true)
	check([]quota.Result{b}, false)
	b.Windows[quota.Window7Day] = quota.Window{RemainingPct: 100, ResetAtUnix: next.Add(24 * time.Hour).Unix()}
	check([]quota.Result{a, b}, false)
}

func TestWeeklyReportScopesPublishedGrantsAndDemand(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	reset, expiry := now.Add(72*time.Hour), now.Add(12*time.Hour)
	rate := 2 / time.Hour.Seconds()
	for _, tc := range []struct {
		owner  string
		shared bool
	}{
		{"a", false}, {"c", false}, {"a", true}, {"c", true},
	} {
		input := ResetScheduleInput{Now: now, AdaptivePace: true}
		for _, key := range []string{"a", "b", "c"} {
			a := workloadTestAccount(key, 50, reset)
			delete(a.Windows, quota.Window5Hour)
			a.Windows[quota.Window7Day] = resetTestWindow(50, reset, 7*24*time.Hour, rate)
			if tc.owner == key {
				a.Credits = []ResetScheduleCreditInput{{ID: "grant", Supported: true, ExpiresAt: &expiry}}
			}
			input.Accounts = append(input.Accounts, a)
		}
		eligible := []string{"a", "b"}
		if tc.shared {
			eligible = append(eligible, "c")
		}
		input.Workloads = []ResetWorkload{{AccountKey: "a", EligibleAccounts: eligible, BurnUnitsPerS: rate}, {AccountKey: "c", EligibleAccounts: []string{"c"}, BurnUnitsPerS: rate}}
		p := RecommendResetSchedule(input).WeeklyPlan
		if p == nil {
			t.Fatal("missing portfolio decision")
		}
		p.Revision = 12
		a, b := codexForecastAccount("a", 50, reset.Unix()), codexForecastAccount("b", 50, reset.Unix())
		a.BankedResets, b.BankedResets = &quota.BankedResetForecast{WeeklyPlan: p}, &quota.BankedResetForecast{WeeklyPlan: p}
		windows, _ := Compute([]quota.Result{a, b}, now.Unix(), "codex", nil)
		view := windows[quota.Window7Day]
		plan := view.WeeklyPlan
		if plan == nil || plan.Revision != p.Revision || plan.LimitedScope != tc.shared || view.RemainingPct != 50 {
			t.Fatalf("owner %s shared %t: pool decision lost its membership, limitation or revision: %+v", tc.owner, tc.shared, plan)
		}
		if tc.shared {
			if plan.TargetPct != nil || plan.Advice != "" {
				t.Fatalf("ambiguous demand produced a pool rate: %+v", plan)
			}
		} else if tc.owner == "a" {
			if plan.Event != "credit_expiry" || plan.Advice != quota.PaceBurnHarder || plan.PriorityAccount != "a" || plan.TargetPct == nil || *plan.TargetPct != 209 {
				t.Fatalf("eligible grant must drain 50 points at 2/hr in under 12h: %+v", plan)
			}
		} else if plan.Event == "credit_expiry" || plan.Shortfall > 0 || plan.CreditID != "" || plan.PriorityAccount == "c" {
			t.Fatalf("ineligible grant altered the pool's free refill projection: %+v", plan)
		}
	}
}

func TestWeeklyReportSubsetRetainsOnlyAuthorisedCreditCost(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	reset, expiry := now.Add(48*time.Hour), now.Add(21*24*time.Hour)
	rate := 20 / (24 * time.Hour).Seconds()
	a := workloadTestAccount("a", 30, reset)
	b := workloadTestAccount("b", 0, reset)
	c := workloadTestAccount("c", 80, reset)
	a.Credits = []ResetScheduleCreditInput{{ID: "grant", Supported: true, ExpiresAt: &expiry}}
	c.Credits = []ResetScheduleCreditInput{{ID: "grant", Supported: true, ExpiresAt: &expiry}}
	input := ResetScheduleInput{Now: now, AdaptivePace: true, Accounts: []ResetScheduleAccountInput{a, b, c}, Workloads: []ResetWorkload{
		{AccountKey: "a", EligibleAccounts: []string{"a", "b"}, BurnUnitsPerS: rate},
		{AccountKey: "c", EligibleAccounts: []string{"c"}, BurnUnitsPerS: rate},
	}}
	for _, authorised := range []string{"a", "c"} {
		input.Constraints = &ResetScheduleConstraints{AllowedCredits: []ResetScheduleCreditRef{{authorised, "grant"}}}
		p := RecommendResetSchedule(input).WeeklyPlan
		if p == nil {
			t.Fatal("could not compute portfolio decision")
		}
		plan := scopedWeeklyPlan(p, []string{"a", "b"})
		if plan == nil || plan.TargetPct == nil || *plan.TargetPct != 75 || plan.LimitedScope {
			t.Fatalf("cannot bridge 30 points to the free refill at +48h: %+v", plan)
		}
		if authorised == "a" {
			if plan.CreditAccount != "a" || plan.CreditID != "grant" || !plan.CreditAt.Equal(now.Add(36*time.Hour)) {
				t.Fatalf("pool lost the committed conditional credit cost: %+v", plan)
			}
		} else if plan.CreditID != "" || !plan.CreditAt.IsZero() {
			t.Fatalf("unaccepted or ineligible grant reached Cyber: %+v", plan)
		}
	}
}

func TestLimitedPoolDoesNotClaimOptionalRedemptionIsRequired(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	reset, expiry := now.Add(7*24*time.Hour), now.Add(time.Hour)
	a := workloadTestAccount("a", 0, reset)
	a.Credits = []ResetScheduleCreditInput{{ID: "expiring", Supported: true, ExpiresAt: &expiry}}
	input := ResetScheduleInput{Now: now, AdaptivePace: true, Accounts: []ResetScheduleAccountInput{a, workloadTestAccount("b", 100, reset), workloadTestAccount("c", 100, reset)}, Workloads: []ResetWorkload{
		{AccountKey: "a", EligibleAccounts: []string{"a", "b", "c"}, BurnUnitsPerS: 1 / time.Hour.Seconds()},
	}}
	result := RecommendResetSchedule(input)
	if !result.Complete || result.Items[0].UseAt.IsZero() {
		t.Fatal("missing expiring redemption")
	}
	p := scopedWeeklyPlan(result.WeeklyPlan, []string{"a", "b"})
	if !p.LimitedScope || !p.CreditAt.IsZero() {
		t.Fatalf("optional redemption appeared as a required scoped purchase: %+v", p)
	}
}

func TestWeeklyReportSubsetDistinguishesObservedIdleFromMissingCoverage(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	free := now.Add(48 * time.Hour)
	for _, observed := range []bool{true, false} {
		a, b := workloadTestAccount("a", 50, free), workloadTestAccount("b", 50, free)
		if !observed {
			w := a.Windows[quota.Window7Day]
			w.RateSource = ResetRateCycleAverage
			a.Windows[quota.Window7Day] = w
		}
		p := RecommendResetSchedule(ResetScheduleInput{Now: now, AdaptivePace: true, Accounts: []ResetScheduleAccountInput{a, b}}).WeeklyPlan
		scoped := scopedWeeklyPlan(p, []string{"a"})
		if scoped.LimitedScope == observed || scoped.RateKnown != observed {
			t.Fatalf("observed idle %t, got %+v", observed, scoped)
		}
	}
}
