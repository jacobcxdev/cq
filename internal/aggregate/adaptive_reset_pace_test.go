package aggregate

import (
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/quota"
)

func TestAdaptiveResetStartsAtDepletionThenSlowsToPinnedRefill(t *testing.T) {
	now := time.Date(2026, 11, 28, 4, 0, 0, 0, time.UTC)
	first := now.Add(time.Hour)
	second := first.Add(4 * time.Hour)
	account := scheduleTestAccount(now, "account", 20, 50, 50/time.Hour.Seconds(),
		ResetScheduleCreditInput{ID: "first", Supported: true})
	account.Credits = append(account.Credits, ResetScheduleCreditInput{ID: "second", Supported: true})
	delete(account.Windows, quota.Window5Hour)
	account.Windows[quota.Window7Day] = resetTestWindow(50, now.Add(8*time.Hour), 7*24*time.Hour, 50/time.Hour.Seconds())
	plan := RecommendResetSchedule(ResetScheduleInput{
		Now: now, Accounts: []ResetScheduleAccountInput{account}, AdaptivePace: true,
		Constraints: &ResetScheduleConstraints{
			AllowedCredits: []ResetScheduleCreditRef{{AccountKey: "account", CreditID: "first"}, {AccountKey: "account", CreditID: "second"}},
			FixedUses:      []ResetScheduleFixedUse{{AccountKey: "account", CreditID: "second", At: second}},
		},
	})
	if !plan.Complete || len(plan.Items) != 2 || plan.Items[0].UseAt.Round(time.Second) != first || !plan.Items[1].UseAt.Equal(second) {
		t.Fatalf("expected depletion and pin, got %+v", plan)
	}
	if plan.NextPace == nil || plan.NextPace.From.Round(time.Second) != first || !plan.NextPace.Until.Equal(second) ||
		plan.NextPace.Percent != 50 || plan.Objective.GapDurationSeconds != 0 {
		t.Fatalf("expected full first refill to stretch at half pace to the pin: %+v", plan)
	}
}

func TestAdaptiveResetWaitsOutSessionGateWithoutWastingWeeklyAllowance(t *testing.T) {
	now := time.Date(2026, 11, 28, 4, 0, 0, 0, time.UTC)
	account := scheduleTestAccount(now, "account", 20, 50, 50/time.Hour.Seconds(),
		ResetScheduleCreditInput{ID: "credit", Supported: true})
	account.Windows[quota.Window5Hour] = resetTestWindow(25, now.Add(2*time.Hour), 5*time.Hour, 50/time.Hour.Seconds())
	account.Windows[quota.Window7Day] = resetTestWindow(80, now.Add(48*time.Hour), 7*24*time.Hour, 20/time.Hour.Seconds())
	input := ResetScheduleInput{Now: now, Accounts: []ResetScheduleAccountInput{account}, AdaptivePace: true}
	state, _ := normaliseResetScheduleInput(input)
	end := advanceSimulationTo(state, now.Add(30*time.Minute)).accounts[account.Key]
	if end.windows[quota.Window5Hour].remaining != 0 || end.windows[quota.Window7Day].remaining != 70 {
		t.Fatalf("same half-hour of work must spend 25 session points and 10 weekly points: %+v", end.windows)
	}
	plan := RecommendResetSchedule(input)
	if !plan.Complete || plan.NextPace == nil || !plan.NextPace.From.Equal(now) ||
		!plan.NextPace.Until.Equal(now.Add(2*time.Hour)) || plan.NextPace.Percent != 25 {
		t.Fatalf("expected existing session quota to stretch to the natural refill: %+v", plan)
	}
	if item := plan.Items[0]; item.UseAt.Round(time.Second) != now.Add(8*time.Hour+30*time.Minute) || item.RestoredPct[quota.Window7Day] != 100 {
		t.Fatalf("redeemed while weekly quota could still be spent: %+v", item)
	}
}

func TestAdaptiveRefillLookaheadSkipsPinWithFullWeeklyQuota(t *testing.T) {
	now := time.Date(2026, 11, 29, 4, 0, 0, 0, time.UTC)
	pin, natural := now.Add(time.Hour), now.Add(2*time.Hour)
	state := simulationState{
		now: now,
		accounts: map[string]simulationAccount{
			"account": {key: "account", multiplier: 20, windows: map[quota.WindowName]simulationWindow{
				quota.Window7Day:  {remaining: 100, resetAt: now.Add(7 * 24 * time.Hour), period: 7 * 24 * time.Hour},
				quota.Window5Hour: {remaining: 0, resetAt: natural, period: 5 * time.Hour},
			}},
		},
		credits: map[ResetScheduleCreditRef]simulationCredit{{"account", "pinned"}: {id: "pinned", accountKey: "account", supported: true, fixedAt: &pin}},
	}
	if got := nextAdaptiveRefill(state); !got.Equal(natural) {
		t.Fatalf("next refill = %s, want natural five-hour refill at %s", got, natural)
	}
}

func TestAdaptiveResetCanUseCreditAfterExpiryReminderIfQuotaRunsOut(t *testing.T) {
	now := time.Date(2026, 11, 28, 4, 0, 0, 0, time.UTC)
	expiry := now.Add(time.Hour + 2*time.Minute)
	account := scheduleTestAccount(now, "account", 20, 10, 10/time.Hour.Seconds(),
		ResetScheduleCreditInput{ID: "credit", Supported: true, ExpiresAt: &expiry})
	delete(account.Windows, quota.Window5Hour)
	plan := RecommendResetSchedule(ResetScheduleInput{Now: now, Accounts: []ResetScheduleAccountInput{account}, AdaptivePace: true})
	if item := plan.Items[0]; !plan.Complete || item.UseAt.Round(time.Second) != now.Add(time.Hour) || !item.UseAt.Before(expiry) {
		t.Fatalf("should use the credit after spending the remaining quota and before expiry: %+v", plan)
	}
}

func TestAdaptiveResetBridgesSimultaneousDepletion(t *testing.T) {
	now := time.Date(2026, 11, 28, 4, 0, 0, 0, time.UTC)
	refill := now.Add(2 * time.Hour)
	var accounts []ResetScheduleAccountInput
	for _, key := range []string{"a", "b"} {
		accounts = append(accounts, ResetScheduleAccountInput{
			Key: key, Multiplier: 20, Windows: map[quota.WindowName]ResetScheduleWindowInput{
				quota.Window5Hour: resetTestWindow(100, refill, 5*time.Hour, 700/time.Hour.Seconds()),
			},
		})
	}
	plan := RecommendResetSchedule(ResetScheduleInput{Now: now, Accounts: accounts, AdaptivePace: true})
	if pace := plan.NextPace; !plan.Complete || plan.Objective.GapDurationSeconds != 0 ||
		pace == nil || pace.Percent != 7 || !pace.From.Equal(now) || !pace.Until.Equal(refill) {
		t.Fatalf("should bridge both accounts running out together: %+v", plan)
	}
}

func TestAdaptiveResetDoesNotRedeemAtExpiryDuringAnotherAccountsRefill(t *testing.T) {
	now := time.Date(2026, 11, 28, 4, 0, 0, 0, time.UTC)
	expiry := now.Add(time.Second)
	refill := now.Add(3 * time.Second)
	account := scheduleTestAccount(now, "a", 20, 50, 50,
		ResetScheduleCreditInput{ID: "credit", Supported: true, ExpiresAt: &expiry})
	delete(account.Windows, quota.Window5Hour)
	account.Windows[quota.Window7Day] = resetTestWindow(50, refill, 7*24*time.Hour, 50)
	gated := ResetScheduleAccountInput{
		Key: "b", Multiplier: 20, Windows: map[quota.WindowName]ResetScheduleWindowInput{
			quota.Window7Day:  resetTestWindow(0, refill.Add(time.Hour), 7*24*time.Hour, 0),
			quota.Window5Hour: resetTestWindow(0, expiry, 5*time.Hour, 0),
		},
	}
	plan := RecommendResetSchedule(ResetScheduleInput{Now: now, Accounts: []ResetScheduleAccountInput{account, gated}, AdaptivePace: true})
	if pace := plan.NextPace; !plan.Complete || !plan.Items[0].UseAt.IsZero() || plan.Objective.GapDurationSeconds != 0 ||
		pace == nil || pace.Percent != 33 || !pace.From.Equal(now) || !pace.Until.Equal(refill) {
		t.Fatalf("should stretch the remaining quota across expiry and the gated refill: %+v", plan)
	}
}

func TestAdaptiveSlowdownEndsAtActualPostCreditRefill(t *testing.T) {
	now := time.Date(2026, 11, 28, 4, 0, 0, 0, time.UTC)
	account := scheduleTestAccount(now, "account", 20, 40, 40/time.Hour.Seconds(),
		ResetScheduleCreditInput{ID: "first", Supported: true})
	account.Credits = append(account.Credits, ResetScheduleCreditInput{ID: "second", Supported: true})
	delete(account.Windows, quota.Window5Hour)
	account.Windows[quota.Window7Day] = resetTestWindow(40, now.Add(7*time.Hour), 7*24*time.Hour, 40/time.Hour.Seconds())
	plan := RecommendResetSchedule(ResetScheduleInput{Now: now, Accounts: []ResetScheduleAccountInput{account}, AdaptivePace: true})
	// With two flexible credits, a later use of the second displaces the
	// free refill that would have followed its earlier use. A slower pace
	// may only promise a refill on the clock of the selected schedule.
	if !plan.Complete || len(plan.Items) != 2 || plan.Objective.GapDurationSeconds != 0 {
		t.Fatalf("expected two credits and uninterrupted coverage: %+v", plan)
	}
	first, second := plan.Items[0].UseAt, plan.Items[1].UseAt
	if !first.Equal(now.Add(time.Hour)) || !second.After(first) {
		t.Fatalf("unexpected credit sequence: %+v", plan.Items)
	}
	if p := plan.NextPace; p == nil || !p.Until.Equal(second.Add(7*24*time.Hour)) {
		t.Fatalf("pace %+v must reach the free refill following second credit %v", p, second)
	}
}

func TestAdaptiveResetRoutesSpendToSecondCreditBeforeExpiry(t *testing.T) {
	t.Run("without reserve", func(t *testing.T) { checkSecondCreditBeforeExpiry(t, 0, 6*time.Hour, true) })
	t.Run("with reserve", func(t *testing.T) { checkSecondCreditBeforeExpiry(t, 5, 6*time.Hour, true) })
	t.Run("reserve cannot be spent in time", func(t *testing.T) { checkSecondCreditBeforeExpiry(t, 5, 4*time.Hour+54*time.Minute, false) })
}

func checkSecondCreditBeforeExpiry(t *testing.T, reserve float64, expiresIn time.Duration, redeemSecond bool) {
	t.Helper()
	now := time.Date(2026, 11, 28, 7, 0, 0, 0, time.UTC)
	first := now.Add(time.Hour)
	expiry := now.Add(expiresIn)
	natural := now.Add(5 * 24 * time.Hour)
	account := scheduleTestAccount(now, "first-account", 20, 0, 25/time.Hour.Seconds(),
		ResetScheduleCreditInput{ID: "first", Supported: true})
	delete(account.Windows, quota.Window5Hour)
	window := resetTestWindow(0, natural, 7*24*time.Hour, 25/time.Hour.Seconds())
	window.ReservePct = reserve
	account.Windows[quota.Window7Day] = window
	account.Credits = append(account.Credits, ResetScheduleCreditInput{ID: "second", Supported: true, ExpiresAt: &expiry})
	other := ResetScheduleAccountInput{
		Key: "other-account", Multiplier: 20, Windows: map[quota.WindowName]ResetScheduleWindowInput{
			quota.Window7Day: resetTestWindow(100, natural, 7*24*time.Hour, 0),
		},
	}
	plan := RecommendResetSchedule(ResetScheduleInput{
		Now: now, Accounts: []ResetScheduleAccountInput{account, other}, AdaptivePace: true,
		Constraints: &ResetScheduleConstraints{
			AllowedCredits: []ResetScheduleCreditRef{{AccountKey: account.Key, CreditID: "first"}, {AccountKey: account.Key, CreditID: "second"}},
			FixedUses:      []ResetScheduleFixedUse{{AccountKey: account.Key, CreditID: "first", At: first}},
		},
	})
	if !plan.Complete || plan.Objective.GapDurationSeconds != 0 || len(plan.Items) != 2 || !plan.Items[0].UseAt.Equal(first) {
		t.Fatalf("expected the first reset and continuous quota: %+v", plan)
	}
	second := plan.Items[1]
	if !redeemSecond {
		if !second.UseAt.IsZero() {
			t.Fatalf("credit with insufficient time was scheduled: %+v", plan)
		}
		return
	}
	if second.CreditID != "second" || second.UseAt.IsZero() || !second.UseAt.Before(expiry) || second.RestoredPct[quota.Window7Day] != 100 {
		t.Fatalf("expected the second credit to follow full use of the first: %+v", plan)
	}
}

func TestAdaptiveResetCreditDeadlineTiePreservesSystemAccount(t *testing.T) {
	now := time.Date(2026, 11, 28, 7, 0, 0, 0, time.UTC)
	expiry := now.Add(2 * 24 * time.Hour)
	system := scheduleTestAccount(now, "a-system", 20, 90, 25/time.Hour.Seconds(),
		ResetScheduleCreditInput{ID: "system-credit", Supported: true, ExpiresAt: &expiry})
	system.SystemAccount = true
	other := scheduleTestAccount(now, "b-other", 20, 90, 25/time.Hour.Seconds(),
		ResetScheduleCreditInput{ID: "other-credit", Supported: true, ExpiresAt: &expiry})
	for _, account := range []ResetScheduleAccountInput{system, other} {
		window := account.Windows[quota.Window7Day]
		window.ResetAt = now.Add(5 * 24 * time.Hour)
		account.Windows[quota.Window7Day] = window
	}
	state, blockers := normaliseResetScheduleInput(ResetScheduleInput{Now: now, Accounts: []ResetScheduleAccountInput{system, other}, AdaptivePace: true})
	if key := allocateResetDemand(state).preferred; len(blockers) != 0 || key != other.Key {
		t.Fatalf("forecast targeted %q, wanted %q, blockers %+v", key, other.Key, blockers)
	}
}
