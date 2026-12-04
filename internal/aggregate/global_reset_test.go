package aggregate

import (
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/quota"
)

func TestGlobalResetKeepsEarlierNaturalResetsAndReanchorsWeeklyQuota(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	announced := now.Add(2 * time.Hour)
	period := quota.PeriodFor(quota.Window7Day)
	input := ResetScheduleInput{Now: now, GlobalResetAt: announced, Accounts: []ResetScheduleAccountInput{
		{Key: "early", Multiplier: 1, Windows: map[quota.WindowName]ResetScheduleWindowInput{
			quota.Window7Day: resetTestWindow(0, now.Add(time.Hour), period, 0),
		}},
		{Key: "late", Multiplier: 2, Windows: map[quota.WindowName]ResetScheduleWindowInput{
			quota.Window7Day:  resetTestWindow(12, announced, period, 0),
			quota.Window5Hour: resetTestWindow(35, now.Add(4*time.Hour), 5*time.Hour, 0),
		}},
	}}
	state, blockers := normaliseResetScheduleInput(input)
	if len(blockers) != 0 {
		t.Fatal(blockers)
	}
	natural, ok := nextSimulationEvent(state)
	if !ok || natural.kind != simulationEventNaturalReset || natural.accountKey != "early" {
		t.Fatalf("earlier natural reset missing: %+v", natural)
	}
	state = processSimulationEvent(advanceSimulationTo(state, natural.at), natural)
	if got := state.accounts["early"].windows[quota.Window7Day].remaining; got != 100 {
		t.Fatalf("earlier account did not refill: %v", got)
	}
	global, ok := nextSimulationEvent(state)
	if !ok || global.kind != simulationEventGlobalReset || !global.at.Equal(announced) {
		t.Fatalf("announced reset missing: %+v", global)
	}
	state = processSimulationEvent(advanceSimulationTo(state, global.at), global)
	for _, key := range []string{"early", "late"} {
		w := state.accounts[key].windows[quota.Window7Day]
		if w.remaining != 100 || !w.resetAt.Equal(announced.Add(period)) {
			t.Errorf("%s did not reset onto announced cadence: %+v", key, w)
		}
	}
	w := state.accounts["late"].windows[quota.Window5Hour]
	if w.remaining != 35 || !w.resetAt.Equal(now.Add(4*time.Hour)) {
		t.Errorf("weekly announcement changed the short window: %+v", w)
	}
	next, ok := nextSimulationEvent(state)
	if !ok || next.kind != simulationEventNaturalReset || next.window != quota.Window5Hour {
		t.Errorf("announced reset was applied more than once: %+v", next)
	}
}

func TestResetPlannerSavesCreditsThatOutlastAnnouncedRefill(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	announced := now.Add(2 * time.Hour)
	lateExpiry := announced.Add(5 * time.Hour)
	a := scheduleTestAccount(now, "account", 20, 0, 20/time.Hour.Seconds(),
		ResetScheduleCreditInput{ID: "expiring", Supported: true, ExpiresAt: &announced})
	delete(a.Windows, quota.Window5Hour)
	a.Credits = append(a.Credits,
		ResetScheduleCreditInput{ID: "later", Supported: true, ExpiresAt: &lateExpiry},
		ResetScheduleCreditInput{ID: "no-expiry", Supported: true},
		ResetScheduleCreditInput{ID: "pin", Supported: true, ExpiresAt: &lateExpiry},
	)
	pinAt := now.Add(30 * time.Minute)
	plan := RecommendResetSchedule(ResetScheduleInput{
		Now: now, GlobalResetAt: announced, Accounts: []ResetScheduleAccountInput{a}, AdaptivePace: true,
		Constraints: &ResetScheduleConstraints{
			AllowedCredits: []ResetScheduleCreditRef{{"account", "expiring"}, {"account", "later"}, {"account", "no-expiry"}, {"account", "pin"}},
			FixedUses:      []ResetScheduleFixedUse{{AccountKey: "account", CreditID: "pin", At: pinAt}},
		},
	})
	if !plan.Complete || !plan.GlobalResetAt.Equal(announced) {
		t.Fatalf("announced plan unavailable: %+v", plan)
	}
	for _, item := range plan.Items {
		if item.CreditID == "expiring" {
			if !item.UseAt.Equal(now) {
				t.Errorf("expiring credit should cover the immediate gap: %+v", item)
			}
			continue
		}
		if !item.UseAt.IsZero() && item.UseAt.Before(announced) {
			t.Errorf("credit was spent before the announced refill: %+v", item)
		}
	}
}

func TestAdaptivePaceStretchesQuotaToAnnouncedReset(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	announced := now.Add(2 * time.Hour)
	a := scheduleTestAccount(now, "account", 20, 20, 20/time.Hour.Seconds(),
		ResetScheduleCreditInput{ID: "no-expiry", Supported: true})
	delete(a.Windows, quota.Window5Hour)
	plan := RecommendResetSchedule(ResetScheduleInput{
		Now: now, GlobalResetAt: announced, Accounts: []ResetScheduleAccountInput{a}, AdaptivePace: true,
	})
	if p := plan.NextPace; !plan.Complete || p == nil || p.Percent != 50 || !p.From.Equal(now) || !p.Until.Equal(announced) {
		t.Fatalf("adaptive pace did not bridge the announced refill: %+v", plan)
	}
	if item := plan.Items[0]; !item.UseAt.IsZero() && item.UseAt.Before(announced) {
		t.Errorf("adaptive plan redeemed a protected credit before the announced reset: %+v", item)
	}
}

func TestPastGlobalResetDoesNotChangePlanner(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	a := scheduleTestAccount(now, "account", 20, 0, 20/time.Hour.Seconds(),
		ResetScheduleCreditInput{ID: "credit", Supported: true})
	got := RecommendResetSchedule(ResetScheduleInput{Now: now, GlobalResetAt: now.Add(-time.Second), Accounts: []ResetScheduleAccountInput{a}})
	if !got.GlobalResetAt.IsZero() || !got.Complete || len(got.Items) != 1 || !got.Items[0].UseAt.Equal(now) {
		t.Fatalf("past reset affected the forecast: %+v", got)
	}
}

func TestCodexPoolForecastUsesAnnouncedResetWithoutBankedCredits(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC).Unix()
	hour := int64(time.Hour / time.Second)
	a := codexForecastAccount("a", 20, now+140*hour)
	b := codexForecastAccount("b", 0, now+140*hour)
	before, _ := Compute([]quota.Result{a, b}, now, "codex", nil)
	a.BankedResets = &quota.BankedResetForecast{GlobalResetAtUnix: now + 2*hour}
	forecast, _ := Compute([]quota.Result{a, b}, now, "codex", nil)
	baseline, w := before[quota.Window7Day], forecast[quota.Window7Day]
	// The 20 points left across both accounts last 28/9 hours at current
	// burn. They last two hours at 155%; rounding up to 156% creates a gap.
	// At current burn the two-hour global refill buys another 200 points.
	if p := w.WeeklyPlan; p == nil || p.TargetPct == nil || *p.TargetPct != 155 ||
		p.FreeGapAt.Unix() != now+2*hour+112000 || p.FreeGapAt.Unix()-now != w.GapStartS {
		t.Fatalf("weekly advice and later runway should describe the same free refill: plan=%+v gap=%d", p, w.GapStartS)
	}
	if w.RemainingPct != baseline.RemainingPct || w.ExpectedPct >= baseline.ExpectedPct ||
		w.AnnouncedResetAtUnix != now+2*hour || w.NextRefillAtUnix != now+2*hour ||
		w.NextScheduledResetAtUnix != 0 || w.ScheduledResetCount != 0 ||
		w.GapStartS < 2*hour || w.GapStartS <= baseline.GapStartS || w.Burndown != w.GapStartS ||
		w.PaceAdvice != quota.PaceBurnHarder {
		t.Fatalf("announced refill must improve coverage without inventing banked credits or quota: before %+v after %+v", baseline, w)
	}
	a.BankedResets.GlobalResetAtUnix = now + 5*hour
	forecast, _ = Compute([]quota.Result{a, b}, now, "codex", nil)
	w = forecast[quota.Window7Day]
	if w.GapStartS >= 5*hour || w.PaceAdvice != quota.PaceSlowDown ||
		w.PaceTargetPct == nil || *w.PaceTargetPct != 62 {
		t.Fatalf("pool should slow down to reach the announced refill: %+v", w)
	}
}

func TestCodexPoolForecastKeepsAnnouncedAndBankedRefillsSeparate(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC).Unix()
	hour := int64(time.Hour / time.Second)
	a := codexForecastAccount("a", 20, now+140*hour)
	b := codexForecastAccount("b", 0, now+140*hour)
	a.BankedResets = &quota.BankedResetForecast{GlobalResetAtUnix: now + 2*hour}
	b.BankedResets = &quota.BankedResetForecast{ScheduledAtUnix: []int64{now + hour}}
	windows, _ := Compute([]quota.Result{a, b}, now, "codex", nil)
	if got := windows[quota.Window7Day]; got.ScheduledResetCount != 1 || got.NextScheduledResetAtUnix != now+hour ||
		got.AnnouncedResetAtUnix != now+2*hour || got.NextRefillAtUnix != now+hour {
		t.Fatalf("earlier authorised credit should set the pace boundary: %+v", got)
	}

	b.BankedResets.ScheduledAtUnix[0] = now + 3*hour
	windows, _ = Compute([]quota.Result{a, b}, now, "codex", nil)
	if got := windows[quota.Window7Day]; got.ScheduledResetCount != 1 || got.NextScheduledResetAtUnix != now+3*hour ||
		got.AnnouncedResetAtUnix != now+2*hour || got.NextRefillAtUnix != now+2*hour {
		t.Fatalf("announced reset should set its own earlier pace boundary: %+v", got)
	}
}

func TestCodexAnnouncedWeeklyResetCanClearShortWindowGate(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC).Unix()
	hour := int64(time.Hour / time.Second)
	a := codexForecastAccount("a", 0, now+140*hour)
	b := codexForecastAccount("b", 0, now+140*hour)
	a.BankedResets = &quota.BankedResetForecast{GlobalResetAtUnix: now + hour}
	for _, account := range []quota.Result{a, b} {
		account.Windows[quota.Window5Hour] = quota.Window{RemainingPct: 50, ResetAtUnix: now + 4*hour}
	}
	windows, _ := Compute([]quota.Result{a, b}, now, "codex", nil)
	if got := windows[quota.Window5Hour]; got.GapStartS != 0 || got.GapDurationS != hour || got.ScheduledResetCount != 0 || got.AnnouncedResetAtUnix != 0 {
		t.Fatalf("weekly reset should unlock, but never replenish, the 5h window: %+v", got)
	}
}
