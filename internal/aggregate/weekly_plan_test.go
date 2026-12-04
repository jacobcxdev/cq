package aggregate

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/quota"
)

func TestWeeklyPlanFreeAlternative(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	expiry := now.Add(21 * 24 * time.Hour)
	account := scheduleTestAccount(now, "a", 1, 30, 20/(24*time.Hour).Seconds(),
		ResetScheduleCreditInput{ID: "long-lived", Supported: true, ExpiresAt: &expiry})
	delete(account.Windows, quota.Window5Hour)
	account.Windows[quota.Window7Day] = resetTestWindow(30, now.Add(48*time.Hour), 7*24*time.Hour, 20/(24*time.Hour).Seconds())
	result := RecommendResetSchedule(ResetScheduleInput{Now: now, Accounts: []ResetScheduleAccountInput{account}, AdaptivePace: true})
	b, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	var report struct {
		Weekly *struct {
			Target   int       `json:"target_pct"`
			Until    time.Time `json:"until"`
			CreditAt time.Time `json:"credit_at"`
		} `json:"weekly_plan"`
	}
	if err := json.Unmarshal(b, &report); err != nil {
		t.Fatal(err)
	}
	if report.Weekly == nil || report.Weekly.Target != 75 || !report.Weekly.Until.Equal(now.Add(48*time.Hour)) || !report.Weekly.CreditAt.Equal(now.Add(36*time.Hour)) {
		t.Fatalf("want 75%% until free refill at +48h, credit at +36h at current burn; plan=%s", b)
	}
}

func TestWeeklyPublishedRouteAgreesWithSimulationAtNearRefill(t *testing.T) {
	now := time.Unix(100000, 0).UTC()
	expiry, free := now.Add(48*time.Hour), now.Add(3*time.Hour)
	a := workloadTestAccount("a", 80, now.Add(5*24*time.Hour))
	a.Credits = []ResetScheduleCreditInput{{ID: "a-credit", ExpiresAt: &expiry, Supported: true}}
	b := workloadTestAccount("b", 20, free)
	input := ResetScheduleInput{Now: now, AdaptivePace: true, Accounts: []ResetScheduleAccountInput{a, b},
		Workloads: []ResetWorkload{{EligibleAccounts: []string{"a", "b"}, BurnUnitsPerS: 1 / time.Hour.Seconds()}},
	}
	check := func(input ResetScheduleInput, want string, deadline time.Time) {
		t.Helper()
		s, blocks := normaliseResetScheduleInput(input)
		if len(blocks) != 0 {
			t.Fatal(blocks)
		}
		sim := allocateResetDemand(s).preferred
		p := decideWeekly(input, s, ResetSchedule{})
		if sim != want || p.PriorityAccount != sim || !p.PriorityUntil.Equal(deadline) {
			t.Fatalf("simulated %s, published %s by %s; want %s by %s", sim, p.PriorityAccount, p.PriorityUntil, want, deadline)
		}
	}
	check(input, "b", free)
	input.Accounts[0].Credits = nil
	check(input, "b", free)
	input.Accounts[0].Credits = a.Credits
	// A protected system reserve is still a hard route constraint.
	input.Accounts[1].SystemAccount = true
	w := input.Accounts[1].Windows[quota.Window7Day]
	w.RemainingPct, w.ReservePct = 5, 5
	input.Accounts[1].Windows[quota.Window7Day] = w
	check(input, "a", expiry)
}

func TestWeeklyPlanShortfallUsesItsOwnDeadline(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	day := 24 * time.Hour
	input := ResetScheduleInput{Now: now, AdaptivePace: true}
	for i, key := range []string{"first", "second"} {
		expires := now.Add(time.Duration(i+1) * day)
		rate := 20 / day.Seconds()
		a := scheduleTestAccount(now, key, 1, []float64{10, 90}[i], rate, ResetScheduleCreditInput{ID: key, Supported: true, ExpiresAt: &expires})
		delete(a.Windows, quota.Window5Hour)
		a.Windows[quota.Window7Day] = resetTestWindow([]float64{10, 90}[i], now.Add(5*day), 7*day, rate)
		input.Accounts = append(input.Accounts, a)
	}
	plan := RecommendResetSchedule(input).WeeklyPlan
	wire, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		ShortfallBy time.Time `json:"shortfall_by"`
	}
	if err := json.Unmarshal(wire, &decoded); err != nil {
		t.Fatal(err)
	}
	if plan == nil || plan.Shortfall != 20 || !decoded.ShortfallBy.Equal(now.Add(2*day)) || !plan.Until.Equal(now.Add(2*day)) || !plan.PriorityUntil.Equal(now.Add(day)) {
		t.Fatalf("first claim can clear in 6h; 20-point shortfall is due at the second deadline: %s", wire)
	}
}

func TestWeeklyPlanExactBurnThroughRefill(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	rate := 3.0 / time.Hour.Seconds()
	account := ResetScheduleAccountInput{Key: "a", Multiplier: 1, Windows: map[quota.WindowName]ResetScheduleWindowInput{}}
	account.Windows[quota.Window7Day] = resetTestWindow(3, now.Add(time.Hour), 7*24*time.Hour, rate)
	input := ResetScheduleInput{Now: now, Accounts: []ResetScheduleAccountInput{account}, AdaptivePace: true}
	result := RecommendResetSchedule(input)
	if p := result.WeeklyPlan; p == nil || p.Advice != quota.PaceKeep || (!p.FreeGapAt.IsZero() && p.FreeGapAt.Before(now.Add(time.Hour))) {
		t.Fatalf("three points at three points/hour should reach the free refill exactly: %+v", p)
	}
}

func TestExpiryRedemptionIsOptionalWithHealthyFailover(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	expiry := now.Add(time.Hour)
	free := now.Add(7 * 24 * time.Hour)
	a := workloadTestAccount("a", 0, free)
	a.Credits = []ResetScheduleCreditInput{{ID: "expiring", Supported: true, ExpiresAt: &expiry}}
	b := workloadTestAccount("b", 100, free)
	input := ResetScheduleInput{Now: now, AdaptivePace: true, Accounts: []ResetScheduleAccountInput{a, b},
		Workloads: []ResetWorkload{{EligibleAccounts: []string{"a", "b"}, BurnUnitsPerS: 1 / time.Hour.Seconds()}},
	}
	plan := RecommendResetSchedule(input)
	if !plan.Complete || len(plan.Items) != 1 || plan.Items[0].CreditID != "expiring" || plan.Items[0].UseAt.IsZero() || !plan.Items[0].UseAt.Before(expiry) {
		t.Fatalf("depleted account should spend its expiring credit: %+v", plan)
	}
	if p := plan.WeeklyPlan; p == nil || !p.CreditAt.IsZero() || !p.PinnedCreditAt.IsZero() {
		t.Fatalf("credit to protect expiry was described as necessary despite healthy fallback: %+v", p)
	}
}
