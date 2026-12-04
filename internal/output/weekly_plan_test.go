package output

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/aggregate"
	"github.com/jacobcxdev/cq/internal/app"
	"github.com/jacobcxdev/cq/internal/provider"
	"github.com/jacobcxdev/cq/internal/quota"
)

func TestWeeklyCreditPaceFeasibility(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	expiry := now.Add(10 * time.Hour)
	for _, tc := range []struct {
		name     string
		observed float64
		source   aggregate.ResetRateSource
		factor   float64
		credit   bool
		closed   bool
		status   string
	}{
		{"higher than measured", 2, aggregate.ResetRateObserved, 0, true, false, "unverified"},
		{"already measured", 4, aggregate.ResetRateObserved, 0, true, false, ""},
		{"faster than a quiet hint but below measured", 4, aggregate.ResetRateObserved, 0.5, true, false, ""},
		{"a busy hint does not establish achievable throughput", 2, aggregate.ResetRateObserved, 2, true, false, "unverified"},
		{"a busy hint where measured throughput suffices", 4, aggregate.ResetRateObserved, 2, true, false, ""},
		{"cycle average gives no measured denominator", 2, aggregate.ResetRateCycleAverage, 0, true, false, "unverified"},
		{"no credit deadline", 2, aggregate.ResetRateObserved, 0, false, false, ""},
		{"short window closed beyond expiry", 2, aggregate.ResetRateObserved, 0, true, true, "window_limited"},
		{"closed window with unknown demand", 0, "", 0, true, true, "window_limited"},
		{"unknown demand without a closed window", 0, "", 0, true, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rate := tc.observed / time.Hour.Seconds()
			a := aggregate.ResetScheduleAccountInput{Key: "a", Multiplier: 1, Windows: map[quota.WindowName]aggregate.ResetScheduleWindowInput{
				quota.Window7Day: {RemainingPct: 30, ResetAt: now.Add(3 * 24 * time.Hour), Period: 7 * 24 * time.Hour, BurnPctPerS: rate, RateSource: tc.source},
			}}
			if tc.source == "" {
				w := a.Windows[quota.Window7Day]
				w.RemainingPct = 100 // no historical consumption to derive a fallback rate
				a.Windows[quota.Window7Day] = w
			}
			deadline := expiry
			if tc.closed {
				deadline = now.Add(2 * time.Hour)
				a.Windows[quota.Window5Hour] = aggregate.ResetScheduleWindowInput{RemainingPct: 0, ResetAt: now.Add(3 * time.Hour), Period: 5 * time.Hour, BurnPctPerS: rate, RateSource: tc.source}
			}
			if tc.credit {
				a.Credits = []aggregate.ResetScheduleCreditInput{{ID: "grant", Supported: true, ExpiresAt: &deadline}}
			}
			input := aggregate.ResetScheduleInput{Now: now, AdaptivePace: true, Accounts: []aggregate.ResetScheduleAccountInput{a}}
			if tc.factor != 0 {
				input.DemandHint = &quota.DemandHint{Start: now, Until: expiry, ReferenceRate: rate, Multiplier: tc.factor}
			}
			p := aggregate.RecommendResetSchedule(input).WeeklyPlan
			if p == nil {
				t.Fatal("missing plan")
			}
			report := app.Report{Providers: []app.ProviderReport{{ID: provider.Codex, Aggregate: &app.AggregateReport{ProviderID: provider.Codex, Windows: map[quota.WindowName]quota.AggregateResult{quota.Window7Day: {WeeklyPlan: p}}}}}}
			var terminal, machine bytes.Buffer
			if err := (&TTYRenderer{W: &terminal, Now: now}).Render(t.Context(), report); err != nil {
				t.Fatal(err)
			}
			if err := (&JSONRenderer{W: &machine}).Render(t.Context(), report); err != nil {
				t.Fatal(err)
			}
			if tc.status == "" {
				if strings.Contains(machine.String(), `"credit_pace_feasibility"`) {
					t.Errorf("unexpected feasibility signal: %s", machine.String())
				}
			} else if !strings.Contains(machine.String(), `"credit_pace_feasibility":"`+tc.status+`"`) {
				t.Errorf("JSON missing %q feasibility: %s", tc.status, machine.String())
			}
			note := stripANSI(terminal.String())
			if present := strings.Contains(note, "Pace required to meet credit deadline · feasibility unverified"); present != (tc.status == "unverified") {
				t.Errorf("TTY uncertainty = %t, want %s; %s", present, tc.status, note)
			}
			if present := strings.Contains(note, "No feasible pace for this credit deadline · short quota window"); present != (tc.status == "window_limited") {
				t.Errorf("TTY short-window limit = %t, want %s; %s", present, tc.status, note)
			}
			if tc.status == "window_limited" && (p.TargetPct != nil || len(p.PaceTargets) > 0) {
				t.Errorf("impossible credit target: %+v", p)
			}
			if tc.source == aggregate.ResetRateCycleAverage && (strings.Contains(note, "% of current burn") || !strings.Contains(note, "weighted points/hour")) {
				t.Errorf("expected absolute rate with unknown denominator; %s", note)
			}
		})
	}
}

func TestSingleCodexWeeklyAdviceUsesFreeRefill(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	rate := 20.0 / (24 * time.Hour).Seconds()
	r := quota.Result{AccountKey: "a", Status: quota.StatusOK, Plan: "pro", RateLimitTier: "codex_pro_20x",
		Windows: map[quota.WindowName]quota.Window{quota.Window7Day: {RemainingPct: 30, ResetAtUnix: now.Add(48 * time.Hour).Unix(), RecentBurnRate: &rate}}}
	windows, summary := aggregate.Compute([]quota.Result{r}, now.Unix(), string(provider.Codex), nil)
	if summary == nil || windows[quota.Window7Day].PaceTargetPct == nil || *windows[quota.Window7Day].PaceTargetPct != 75 {
		t.Fatalf("single account should have 75%% free-refill target: %+v", windows)
	}
	pr := app.ProviderReport{ID: provider.Codex, Results: []quota.Result{r}, Aggregate: &app.AggregateReport{ProviderID: provider.Codex, Summary: *summary, Windows: windows}}
	model := BuildTTYModel(app.Report{Providers: []app.ProviderReport{pr}}, now)
	if len(model.Sections) != 1 || model.Sections[0].AggHeader != "" || !strings.Contains(stripANSI(model.Sections[0].WindowRows[0].Note), "75%") {
		t.Fatalf("one account should show advice on its own row: %+v", model.Sections)
	}
}

func TestMainRenderersDistinguishCreditFromFreeRefill(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	var w quota.AggregateResult
	err := json.Unmarshal([]byte(`{"remaining_pct":30,"weekly_plan":{"accounts":["a"],"as_of":"2026-12-04T12:00:00Z","advice":"slow_down","target_pct":75,"event":"natural_weekly","until":"2026-12-06T12:00:00Z","credit_account":"a","credit_id":"long-lived","credit_at":"2026-12-06T00:00:00Z"}}`), &w)
	if err != nil {
		t.Fatal(err)
	}
	report := app.Report{Providers: []app.ProviderReport{{ID: provider.Codex, Aggregate: &app.AggregateReport{ProviderID: provider.Codex, Windows: map[quota.WindowName]quota.AggregateResult{quota.Window7Day: w}}}}}
	var terminal, machine bytes.Buffer
	if err := (&TTYRenderer{W: &terminal, Now: now}).Render(context.Background(), report); err != nil {
		t.Fatal(err)
	}
	tty := stripANSI(terminal.String())
	for _, text := range []string{"75% of current burn", "weekly refill in 2d", "At current burn", "credit", "1d 12h"} {
		if !strings.Contains(tty, text) {
			t.Errorf("missing %q in %s", text, tty)
		}
	}
	if err := (&JSONRenderer{W: &machine}).Render(context.Background(), report); err != nil {
		t.Fatal(err)
	}
	var roundtrip app.Report
	if err := json.Unmarshal(machine.Bytes(), &roundtrip); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(machine.String(), `"weekly_plan"`) || roundtrip.Providers[0].Aggregate.Windows[quota.Window7Day].RemainingPct != 30 {
		t.Errorf("missing plan or observed quota: %s", machine.String())
	}
}

func TestSingleWeeklyRowUsesPriorPlanDrift(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	drift := 3
	plan := &quota.WeeklyPlan{AsOf: now, Until: now.Add(48 * time.Hour), Event: "natural_weekly", DriftPct: &drift, Advice: quota.PaceKeep}
	r := quota.Result{AccountKey: "a", Status: quota.StatusOK, Plan: "pro", RateLimitTier: "codex_pro_20x", Windows: map[quota.WindowName]quota.Window{quota.Window7Day: {RemainingPct: 18, ResetAtUnix: plan.Until.Unix()}}}
	pr := app.ProviderReport{ID: provider.Codex, Results: []quota.Result{r}, Aggregate: &app.AggregateReport{ProviderID: provider.Codex, Windows: map[quota.WindowName]quota.AggregateResult{quota.Window7Day: {RemainingPct: 18, ExpectedPct: 15, PaceDiff: 3, WeeklyPlan: plan}}}}
	got := BuildTTYModel(app.Report{Providers: []app.ProviderReport{pr}}, now).Sections[0].WindowRows[0]
	if !strings.Contains(stripANSI(got.PaceDiff), "+3") {
		t.Fatalf("expected the previous plan's 15%% against 18%% observed; got %s", got.PaceDiff)
	}
}

func TestWeeklyHintShowsHowLongSustainedBurnWouldLast(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	plan := &quota.WeeklyPlan{Event: "natural_weekly", Until: now.Add(8 * time.Hour), Advice: quota.PaceKeep, HintUntil: now.Add(2 * time.Hour), RemainingAtRefill: 6, SustainedGapAt: now.Add(5 * time.Hour)}
	got := WeeklyPlanSummary(plan, now.Unix())
	for _, part := range []string{"Expected workload for 2h", "6% left at refill", "If current burn continues", "in 5h"} {
		if !strings.Contains(got, part) {
			t.Errorf("missing %q in %s", part, got)
		}
	}
	plan.CreditAt = now.Add(3 * time.Hour)
	got = WeeklyPlanSummary(plan, now.Unix())
	if !strings.Contains(got, "At forecast demand, a credit") {
		t.Errorf("credit cost must name its workload assumption: %s", got)
	}
}

func TestWeeklyPoolWithUnknownDemandNamesItsScope(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	var plan quota.WeeklyPlan
	if err := json.Unmarshal([]byte(`{"limited_scope":true,"event":"natural_weekly","until":"2026-12-04T20:00:00Z","credit_at":"2026-12-04T15:00:00Z"}`), &plan); err != nil {
		t.Fatal(err)
	}
	got := WeeklyPlanSummary(&plan, now.Unix())
	for _, want := range []string{"Pool demand unknown", "free weekly refill in 8h", "conditional credit", "in 3h"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in %s", want, got)
		}
	}
}

func TestAccountRowLabelsProjectedCreditUse(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	r := quota.Result{AccountKey: "a", Status: quota.StatusOK, Plan: "pro", Windows: map[quota.WindowName]quota.Window{quota.Window7Day: {RemainingPct: 18, ResetAtUnix: now.Add(48 * time.Hour).Unix()}},
		BankedResets: &quota.BankedResetForecast{ScheduledAtUnix: []int64{now.Add(24 * time.Hour).Unix()}, WeeklyPlan: &quota.WeeklyPlan{Accounts: []string{"a", "b"}}}}
	_, rows := buildResultBlock(r, provider.Codex, now.Unix(), nil)
	if note := stripANSI(rows[0].Note); note != "Projected credit use in 1d" {
		t.Errorf("unexpected note %q", note)
	}
}

func TestWeeklyHintShowsSeparateRateTargetsBeforeAndAfterBatch(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	first, later := 150, 75
	plan := &quota.WeeklyPlan{Until: now.Add(4 * time.Hour), Event: "natural_weekly", Advice: quota.PaceBurnHarder, TargetPct: &first,
		PaceTargets: []quota.WeeklyPaceTarget{{From: now, Until: now.Add(2 * time.Hour), Rate: 6 / time.Hour.Seconds(), Percent: &first}, {From: now.Add(2 * time.Hour), Until: now.Add(4 * time.Hour), Rate: 3 / time.Hour.Seconds(), Percent: &later}}}
	got := WeeklyPlanSummary(plan, now.Unix())
	for _, part := range []string{"150% of current burn for 2h", "75% of current burn", "free weekly refill in 4h"} {
		if !strings.Contains(got, part) {
			t.Errorf("missing %q in %s", part, got)
		}
	}
	plan.PinnedCreditAt = now.Add(time.Hour)
	got = WeeklyPlanSummary(plan, now.Unix())
	if !strings.Contains(got, "on free quota") || !strings.Contains(got, "Pinned credit in 1h") {
		t.Fatalf("pinned credit and conditional free path missing: %s", got)
	}
	plan.TargetPct = nil
	plan.Advice = ""
	plan.PaceTargets[0].Percent = nil
	plan.PaceTargets[1].Percent = nil
	got = WeeklyPlanSummary(plan, now.Unix())
	if !strings.Contains(got, "6 weighted points/hour") || !strings.Contains(got, "3 weighted points/hour") || strings.Contains(got, "% of current burn") {
		t.Fatalf("unknown denominator should show projected points/hour: %s", got)
	}
}

func TestWeeklyShortfallNamesLaterCreditDeadline(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	plan := &quota.WeeklyPlan{
		Event: "credit_expiry", Until: now.Add(24 * time.Hour), Advice: quota.PaceBurnHarder,
		Shortfall: 20, ShortfallBy: now.Add(48 * time.Hour),
	}
	text := WeeklyPlanSummary(plan, now.Unix())
	if !strings.Contains(text, "credit expiry in 1d") || !strings.Contains(text, "20.0 weighted quota points short across credit deadlines through 2d") {
		t.Fatalf("expected the first expiry and the cumulative shortage horizon: %s", text)
	}
}
