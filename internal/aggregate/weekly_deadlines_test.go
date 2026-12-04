package aggregate

import (
	"math"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/quota"
)

func competingDeadlineFixture(t *testing.T, ratePerDay float64, extra ...ResetScheduleCreditInput) simulationState {
	t.Helper()
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	deadline := now.Add(48 * time.Hour)
	var accounts []ResetScheduleAccountInput
	for i, key := range []string{"z-smaller", "a-larger"} {
		remaining := []float64{20, 70}[i]
		account := scheduleTestAccount(now, key, 1, remaining, ratePerDay/2/(24*time.Hour).Seconds(), ResetScheduleCreditInput{ID: key + "-credit", Supported: true, ExpiresAt: &deadline})
		delete(account.Windows, quota.Window5Hour)
		account.Windows[quota.Window7Day] = resetTestWindow(remaining, now.Add(5*24*time.Hour), 7*24*time.Hour, ratePerDay/2/(24*time.Hour).Seconds())
		accounts = append(accounts, account)
	}
	accounts[0].Credits = append(accounts[0].Credits, extra...)
	state, blockers := normaliseResetScheduleInput(ResetScheduleInput{Now: now, Accounts: accounts, AdaptivePace: true})
	if len(blockers) > 0 {
		t.Fatal(blockers)
	}
	return state
}
func TestWeeklyPlanCompetingDeadlines(t *testing.T) {
	state := competingDeadlineFixture(t, 48)
	if first := allocateResetDemand(state).preferred; first != "z-smaller" {
		t.Fatalf("first route %q, want smaller weighted drain z-smaller", first)
	}
}

func TestWeeklyDeadlinePaceAndShortfall(t *testing.T) {
	state := competingDeadlineFixture(t, 40)
	assert := func(state simulationState, wantTarget int, wantShortfall float64) {
		t.Helper()
		key, by, target, shortfall := weeklyDeadlineAdvice(state)
		if key != "z-smaller" || !by.Equal(state.now.Add(48*time.Hour)) || target != wantTarget || math.Abs(shortfall-wantShortfall) > 1e-6 {
			t.Fatalf("at %v priority %q by %s pace %d shortfall %v, want smaller account at +48h, %d%%, deficit %.1f", state.now, key, by, target, shortfall, wantTarget, wantShortfall)
		}
	}
	assert(state, 113, 10)
	assert(competingDeadlineFixture(t, 45), 101, 0)
	assert(competingDeadlineFixture(t, 48), 100, 0)
}

func TestWeeklyPlanCountsInterveningAllowance(t *testing.T) {
	expiry := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	state := competingDeadlineFixture(t, 40, ResetScheduleCreditInput{ID: "second-credit", Supported: true, ExpiresAt: &expiry})
	_, _, target, shortfall := weeklyDeadlineAdvice(state)
	if target != 238 || math.Abs(shortfall-110) > 1e-6 {
		t.Fatalf("required drain 20+100+70=190 versus 80 units, pace=%d deficit=%g", target, shortfall)
	}
}

func TestWeeklyPlanComparesRefillDrainWindows(t *testing.T) {
	state := competingDeadlineFixture(t, 40)
	expiry := state.now.Add(6 * 24 * time.Hour)
	acct := state.accounts["z-smaller"]
	window := acct.windows[quota.Window7Day]
	window.resetAt = state.now.Add(5 * 24 * time.Hour)
	acct.windows[quota.Window7Day] = window
	state.accounts[acct.key] = acct
	for k, c := range state.credits {
		if c.accountKey != acct.key {
			delete(state.credits, k)
			continue
		}
		c.expiresAt = &expiry
		state.credits[k] = c
	}
	key, by, _, _ := weeklyDeadlineAdvice(state)
	if key != acct.key || !by.Equal(window.resetAt) {
		t.Fatalf("40 points after refill cannot drain 100: priority=%q by %v", key, by)
	}
	state.totalDemand[quota.Window7Day] = 120 / (24 * time.Hour).Seconds()
	key, _, _, _ = weeklyDeadlineAdvice(state)
	if key != "" {
		t.Fatalf("120 points after refill can drain 100, should defer credit, got priority %q", key)
	}
}

func TestWeeklyPlanPreservesCreditWithAnotherFullFreeWindow(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	reset := now.Add(5 * 24 * time.Hour)
	expiry := reset.Add(9 * 24 * time.Hour)
	a := workloadTestAccount("a", 10, reset)
	w := a.Windows[quota.Window7Day]
	w.BurnPctPerS = 1.0 / (24 * time.Hour).Seconds()
	a.Windows[quota.Window7Day] = w
	a.Credits = []ResetScheduleCreditInput{{ID: "long-lived", Supported: true, ExpiresAt: &expiry}}
	state, blocks := normaliseResetScheduleInput(ResetScheduleInput{Now: now, AdaptivePace: true, Accounts: []ResetScheduleAccountInput{a}})
	if len(blocks) > 0 {
		t.Fatal(blocks)
	}
	key, by, pace, missing := weeklyDeadlineAdvice(state)
	if key != "" || !by.IsZero() || pace != 0 || missing != 0 {
		t.Fatalf("gave early spend priority with a full later free window: %s by %s, pace %d, deficit %g", key, by, pace, missing)
	}
}

func TestWeeklyPlanPrefersLaterOpportunityWhenOnlyLaterWorkCanReachAccount(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	day := 24 * time.Hour
	reset, expiry := now.Add(5*day), now.Add(6*day)
	a := workloadTestAccount("a", 15, reset)
	a.Credits = []ResetScheduleCreditInput{{ID: "after-free", Supported: true, ExpiresAt: &expiry}}
	b := workloadTestAccount("b", 90, reset)
	rate := 60 / day.Seconds()
	input := ResetScheduleInput{Now: now, AdaptivePace: true, Accounts: []ResetScheduleAccountInput{a, b},
		Workloads: []ResetWorkload{{EligibleAccounts: []string{"a", "b"}, BurnUnitsPerS: rate}},
		DemandHint: &quota.DemandHint{Start: now, Until: reset, Multiplier: 1, ReferenceRate: rate, OrdinaryKnown: true, OrdinaryRate: rate,
			AccountRates: map[string]float64{"a": 0, "b": rate},
			Workloads:    []quota.DemandHintWorkload{{EligibleAccounts: []string{"b"}, BurnUnitsPerS: rate}},
		},
	}
	state, blocks := normaliseResetScheduleInput(input)
	if len(blocks) != 0 {
		t.Fatal(blocks)
	}
	if key, _, _, _ := weeklyDeadlineAdvice(state); key != "" {
		t.Fatalf("issued a pre-refill priority for %q when only the later interval can serve it", key)
	}
}

func TestWeeklyDeadlinesRespectAvailableWindowTime(t *testing.T) {
	now := time.Unix(100000, 0).UTC()
	expiry := now.Add(2 * time.Hour)
	refill := now.Add(7 * 24 * time.Hour)
	for _, tc := range []struct {
		name                    string
		shortRemaining, reserve float64
		shortRefill             time.Duration
		wantPace                int
		wantMissing             float64
	}{
		{"closed until after expiry", 0, 0, 3 * time.Hour, 0, 10},
		{"reopens for final half hour", 0, 0, 90 * time.Minute, 201, 5},
		{"open until a short-window depletion", 3, 0, 3 * time.Hour, 0, 7},
		{"at a protected short reserve", 5, 5, 5 * time.Hour, 0, 10},
		{"reserve releases before expiry", 5, 5, 2 * time.Hour, 0, 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := workloadTestAccount("gated", 10, refill)
			short := resetTestWindow(tc.shortRemaining, now.Add(tc.shortRefill), 5*time.Hour, 10/time.Hour.Seconds())
			short.ReservePct = tc.reserve
			a.Windows[quota.Window5Hour] = short
			a.Credits = []ResetScheduleCreditInput{{ID: "gated-credit", Supported: true, ExpiresAt: &expiry}}
			b := workloadTestAccount("open", 3, refill)
			b.Windows[quota.Window5Hour] = resetTestWindow(100, now.Add(5*time.Hour), 5*time.Hour, 5/time.Hour.Seconds())
			b.Credits = []ResetScheduleCreditInput{{ID: "open-credit", Supported: true, ExpiresAt: &expiry}}
			state, blocks := normaliseResetScheduleInput(ResetScheduleInput{Now: now, Accounts: []ResetScheduleAccountInput{a, b}, AdaptivePace: true,
				Workloads: []ResetWorkload{{EligibleAccounts: []string{"gated"}, BurnUnitsPerS: 10 / time.Hour.Seconds()}, {EligibleAccounts: []string{"open"}, BurnUnitsPerS: 5 / time.Hour.Seconds()}},
			})
			if len(blocks) > 0 {
				t.Fatal(blocks)
			}
			_, by, pace, missing := weeklyDeadlineAdvice(state)
			if !by.Equal(expiry) || pace != tc.wantPace || math.Abs(missing-tc.wantMissing) > 1e-6 {
				t.Fatalf("pace %d%%, missing %g by %v; want %d%%, %g", pace, missing, by, tc.wantPace, tc.wantMissing)
			}
		})
	}
}

func TestCreditDeadlineCountsWorkDivertedToEarlierNaturalRefill(t *testing.T) {
	now := time.Unix(100000, 0).UTC()
	expiry := now.Add(2 * time.Hour)
	a := workloadTestAccount("credit", 10, now.Add(7*24*time.Hour))
	a.Credits = []ResetScheduleCreditInput{{ID: "credit", Supported: true, ExpiresAt: &expiry}}
	b := workloadTestAccount("natural", 20, now.Add(time.Hour))
	state, blocks := normaliseResetScheduleInput(ResetScheduleInput{Now: now, AdaptivePace: true, Accounts: []ResetScheduleAccountInput{a, b},
		Workloads: []ResetWorkload{{EligibleAccounts: []string{a.Key, b.Key}, BurnUnitsPerS: 5 / time.Hour.Seconds()}},
	})
	if len(blocks) != 0 {
		t.Fatal(blocks)
	}
	// Both at 100% and 200%, the natural account receives the first hour of
	// work. At 200%, the ten points left on the credit account run out at expiry.
	_, _, target, missing := weeklyDeadlineAdvice(state)
	if target != 201 || math.Abs(missing-5) > 1e-9 {
		t.Fatalf("earlier natural refill diverts half the available work: target=%d missing=%g", target, missing)
	}
}

func TestWeeklyPlanReportsUnreachableCreditWhileShortWindowIsClosed(t *testing.T) {
	now := time.Unix(100000, 0).UTC()
	expires := now.Add(2 * time.Hour)
	account := scheduleTestAccount(now, "gated", 1, 10, 10/time.Hour.Seconds(), ResetScheduleCreditInput{ID: "credit", ExpiresAt: &expires, Supported: true})
	account.Windows[quota.Window5Hour] = resetTestWindow(0, now.Add(3*time.Hour), 5*time.Hour, 10/time.Hour.Seconds())
	plan := RecommendResetSchedule(ResetScheduleInput{Now: now, Accounts: []ResetScheduleAccountInput{account}, AdaptivePace: true})
	p := plan.WeeklyPlan
	if !plan.Complete || p == nil || p.Advice != quota.PaceNeedsRefill || p.TargetPct != nil || p.Shortfall != 10 || !p.Until.Equal(expires) || !p.CreditAt.IsZero() {
		t.Fatalf("cannot reach the remaining ten weekly points before expiry: %+v", p)
	}
}

func TestUnknownShortRateCannotOpenClosedWindow(t *testing.T) {
	now := time.Unix(100000, 0).UTC()
	expires := now.Add(2 * time.Hour)
	a := scheduleTestAccount(now, "a", 1, 10, 10/time.Hour.Seconds(), ResetScheduleCreditInput{ID: "credit", ExpiresAt: &expires, Supported: true})
	a.Windows[quota.Window5Hour] = resetTestWindow(0, now.Add(3*time.Hour), 5*time.Hour, 0)
	s, blocks := normaliseResetScheduleInput(ResetScheduleInput{Now: now, Accounts: []ResetScheduleAccountInput{a}, AdaptivePace: true})
	if len(blocks) > 0 {
		t.Fatal(blocks)
	}
	s.totalDemand[quota.Window5Hour] = 0 // no measured short-window rate
	if shortWindowsCanCoverDrains(s, weeklyDrains(s)) {
		t.Fatal("the short window cannot reopen before the credit expires")
	}
}
