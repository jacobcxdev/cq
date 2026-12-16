package output

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/lipgloss"
	"github.com/jacobcxdev/cq/internal/aggregate"
	"github.com/jacobcxdev/cq/internal/app"
	"github.com/jacobcxdev/cq/internal/provider"
	codexprov "github.com/jacobcxdev/cq/internal/provider/codex"
	"github.com/jacobcxdev/cq/internal/quota"
	"github.com/muesli/termenv"
)

func TestBuildTTYModelShowsScheduledRefillsWithObservedBalanceAndPace(t *testing.T) {
	now := time.Date(2026, 11, 28, 4, 0, 0, 0, time.UTC)
	at := now.Add(20 * time.Hour).Unix()
	report := app.Report{
		Providers: []app.ProviderReport{{
			ID: provider.Codex,
			Results: []quota.Result{{
				Status: quota.StatusOK,
				Windows: map[quota.WindowName]quota.Window{quota.Window7Day: {
					RemainingPct: 60, ResetAtUnix: now.Add(5 * 24 * time.Hour).Unix(),
				}},
				BankedResets: &quota.BankedResetForecast{
					LastRedeemedAtUnix: now.Add(-6 * time.Hour).Unix(),
					ScheduledAtUnix:    []int64{at, now.Add(46 * time.Hour).Unix()},
				},
			}},
			Aggregate: &app.AggregateReport{ProviderID: provider.Codex, Windows: map[quota.WindowName]quota.AggregateResult{
				quota.Window7Day: {RemainingPct: 80, GaugePos: 4, ScheduledResetCount: 2, NextScheduledResetAtUnix: at},
			}},
		}},
	}
	model := BuildTTYModel(report, now)
	row := model.Sections[0].WindowRows[0]
	if !strings.Contains(stripANSI(row.Pct), "60%") || !strings.Contains(stripANSI(row.Reset), "5d") ||
		!strings.Contains(stripANSI(row.PaceDiff), "-17") || !strings.Contains(stripANSI(row.Burndown), "9h") {
		t.Fatalf("wrong observed or forecast fields: %+v", row)
	}
	if !strings.Contains(stripANSI(row.Note), "󱢏     20h  󰅕  +1d 2h") ||
		stripANSI(model.Sections[0].AggRows[0].Reset) != "󰦖     20h" {
		t.Fatalf("missing forecast explanation: %+v", model.Sections[0])
	}
}

func TestTTYShowsBankedCreditsInlineWithWeeklyPace(t *testing.T) {
	now := time.Unix(50_000, 0).UTC()
	next := now.Add(84 * time.Minute)
	target, count := 97, 4
	plan := &quota.WeeklyPlan{
		AsOf: now, Until: next, PinnedCreditAt: next,
		Advice: quota.PaceSlowDown, TargetPct: &target,
		FreeGapAt: now.Add(82 * time.Minute), FreeGapDuration: 2 * time.Minute,
	}
	windows := map[quota.WindowName]quota.AggregateResult{quota.Window7Day: {
		RemainingPct: 10, GaugePos: 2, GapStartS: 82 * 60, GapDurationS: 120,
		WeeklyPlan: plan, ScheduledResetCount: 1, NextScheduledResetAtUnix: next.Unix(),
	}}
	report := app.Report{Providers: []app.ProviderReport{{
		ID:        provider.Codex,
		Results:   []quota.Result{{Status: quota.StatusOK}, {Status: quota.StatusOK}},
		Aggregate: &app.AggregateReport{ProviderID: provider.Codex, Windows: windows},
		ProxyPools: []app.ProxyPoolReport{{
			Name: "Cyber", Aggregate: &app.AggregateReport{Windows: windows},
		}},
		SharedResetPlan: &quota.SharedResetPlanStatus{
			Shadow: true, Revision: 948, Owner: "mac", AsOf: now,
			ExpiresAt: now.Add(time.Minute), BankedCredits: &count, NextCreditExpiry: now.Add(48 * time.Hour),
		},
	}}}
	var out bytes.Buffer
	if err := writeTTY(&out, BuildTTYModel(report, now)); err != nil {
		t.Fatal(err)
	}
	display := stripANSI(out.String())
	const want = "󰾆     97%  󰖅       4"
	if !strings.Contains(display, want) || strings.Count(display, "󰖅       4") != 1 || strings.Contains(display, "1 scheduled") ||
		strings.Contains(display, "At current burn") || strings.Contains(display, "Shared resets observing") {
		t.Fatalf("expected one aligned credit and pace line for Codex:\n%s", display)
	}

	// A held credit still counts before there is an executable date.
	report.Providers[0].Results = []quota.Result{{
		Status:  quota.StatusOK,
		Windows: map[quota.WindowName]quota.Window{quota.Window7Day: {ResetAtUnix: next.Unix()}},
	}}
	report.Providers[0].ProxyPools = nil
	report.Providers[0].SharedResetPlan.Revision = 0
	count = 1
	plan.PinnedCreditAt = time.Time{}
	windows[quota.Window7Day] = quota.AggregateResult{WeeklyPlan: plan}
	note := stripANSI(BuildTTYModel(report, now).Sections[0].WindowRows[0].Note)
	if !strings.Contains(note, "󰖅       1") || strings.Contains(note, "󱢏") {
		t.Fatalf("expected the held credit inline without a countdown, got %q", note)
	}

	report.Providers[0].SharedResetPlan.Shadow = false
	oldProfile := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.ANSI)
	t.Cleanup(func() { lipgloss.SetColorProfile(oldProfile) })
	pendingNote := BuildTTYModel(report, now).Sections[0].WindowRows[0].Note
	if !strings.Contains(pendingNote, yellowStyle.Render("⚠ Shared plan pending")) {
		t.Fatalf("expected a yellow pending-plan warning, got %q", pendingNote)
	}

	report.Providers[0].SharedResetPlan.Revision = 949
	report.Providers[0].SharedResetPlan.ExpiresAt = now
	note = stripANSI(BuildTTYModel(report, now).Sections[0].WindowRows[0].Note)
	if !strings.HasSuffix(note, "⚠ Shared plan stale") || strings.Contains(note, "󰖅       1") {
		t.Fatalf("expected a stale-plan warning without a stale credit count, got %q", note)
	}

	report.Providers[0].SharedResetPlan.Shadow = true
	report.Providers[0].SharedResetPlan.State = "roster_mismatch"
	report.Providers[0].CodexResetCreditInventory = &quota.ResetCreditInventorySummary{Count: &count}
	note = stripANSI(BuildTTYModel(report, now).Sections[0].WindowRows[0].Note)
	if !strings.Contains(note, "⚠ Shared account mismatch") || !strings.Contains(note, "󰖅       1") {
		t.Fatalf("expected a roster warning alongside local credit inventory, got %q", note)
	}
}

func TestTTYShowsEarlierCreditAsAnEstimateWithoutActivity(t *testing.T) {
	now := time.Unix(50_000, 0).UTC()
	reset := now.Add(48 * time.Hour)
	advisory := now.Add(2 * time.Hour)
	count := 1
	row := quota.Result{
		AccountKey: "a", Status: quota.StatusOK, Plan: "pro", RateLimitTier: "codex_pro_20x",
		Windows: map[quota.WindowName]quota.Window{quota.Window7Day: {RemainingPct: 10, ResetAtUnix: reset.Unix()}},
		BankedResets: &quota.BankedResetForecast{
			WeeklyPlan: &quota.WeeklyPlan{
				AsOf: now.Add(-time.Minute), Until: reset, Accounts: []string{"a"}, ResetAt: map[string]time.Time{"a": reset},
				Expected: map[string][]quota.WeeklyBalancePoint{"a": {{At: now.Add(-time.Minute), Remaining: 20}}},
			},
			ScheduledAtUnix: []int64{advisory.Unix()},
			CreditInventory: &quota.ResetCreditInventorySummary{Count: &count, NextExpiry: now.Add(19 * 24 * time.Hour)},
		},
	}
	report := app.Report{Providers: []app.ProviderReport{{ID: provider.Codex}}}
	report.Providers[0].Results = aggregate.ReconcileWeeklyObservations([]quota.Result{row}, now)
	forecast := report.Providers[0].Results[0].BankedResets
	if forecast.WeeklyPlan != nil || len(forecast.ScheduledAtUnix) != 0 {
		t.Fatal("stale credit leaked into the current runway")
	}
	windows, _ := aggregate.Compute(report.Providers[0].Results, now.Unix(), "codex", nil)
	if windows[quota.Window7Day].WeeklyPlan == nil {
		t.Fatal("fixture must have single-account pace advice")
	}
	report.Providers[0].Aggregate = &app.AggregateReport{ProviderID: provider.Codex, Windows: windows}
	model := BuildTTYModel(report, now)
	notes := strings.Split(stripANSI(model.Sections[0].WindowRows[0].Note), "\n")
	for _, field := range []string{"󰖅       1", "󱢏     ~2h", "󰻢     19d"} {
		if !strings.Contains(notes[0], field) {
			t.Errorf("first account note must include %q, got %q", field, notes[0])
		}
	}
	if strings.Contains(strings.Join(notes, "\n"), "󰚰") {
		t.Errorf("earlier estimate should have no activity marker: %q", notes)
	}

	// A distinct pin goes below the estimate and its credit inventory.
	pinned := now.Add(time.Hour)
	plan := row.BankedResets.WeeklyPlan
	plan.PinnedCreditAccount, plan.PinnedCreditID, plan.PinnedCreditAt = "a", "credit", pinned
	row.BankedResets.ScheduledAtUnix = []int64{pinned.Unix(), advisory.Unix()}
	report.Providers[0].Results = aggregate.ReconcileWeeklyObservations([]quota.Result{row}, now)
	model = BuildTTYModel(report, now)
	notes = strings.Split(stripANSI(model.Sections[0].WindowRows[0].Note), "\n")
	if len(notes) < 2 || !strings.Contains(notes[0], "󰖅       1  󱢏     ~2h") ||
		!strings.Contains(notes[1], "      1h") || strings.Contains(notes[1], "󱢏") {
		t.Fatalf("pin should follow the earlier estimate on its own row: %q", notes)
	}

	sameTime := codexAccountNotes(&quota.BankedResetForecast{
		ScheduledAtUnix: []int64{pinned.Unix()}, NextResetPinned: true,
		EarlierScheduledAtUnix: []int64{pinned.Unix()},
	}, row.AccountKey, row.BankedResets.CreditInventory, now.Unix())
	if len(sameTime) != 1 || !strings.Contains(stripANSI(sameTime[0]), "󰖅       1        1h") {
		t.Fatalf("pin and estimate at the same time should show one countdown: %q", sameTime)
	}

	changed := row.Windows[quota.Window7Day]
	changed.ResetAtUnix = reset.Add(time.Hour).Unix()
	row.Windows[quota.Window7Day] = changed
	report.Providers[0].Results = aggregate.ReconcileWeeklyObservations([]quota.Result{row}, now)
	model = BuildTTYModel(report, now)
	if note := stripANSI(model.Sections[0].WindowRows[0].Note); strings.Contains(note, "󱢏") {
		t.Fatalf("previous weekly window still has a reset countdown: %q", note)
	}
}

func TestBuildAggRowsShowsAdviceThroughNextRefill(t *testing.T) {
	target, leftover := 105, 9
	rows := buildAggRows(map[quota.WindowName]quota.AggregateResult{
		quota.Window7Day: {
			RemainingPct: 15, GaugePos: 0, GapStartS: 24 * 3600, GapDurationS: 3600,
			ScheduledResetCount: 2, NextScheduledResetAtUnix: 4 * 3600,
			PaceAdvice: quota.PaceBurnHarder, PaceTargetPct: &target, RemainingAtNextResetPct: &leftover,
		},
	}, 0, &dashboardContext{})
	if note := stripANSI(rows[0].Note); !strings.Contains(note, "󰓅    105%") || !strings.Contains(note, "      9%") ||
		stripANSI(rows[0].Reset) != "󰦖      4h" || strings.Contains(note, "󰖅") ||
		!strings.Contains(stripANSI(rows[0].Burndown), "1d") {
		t.Fatalf("missing pre-refill advice or separate later gap: %+v", rows[0])
	}
}

func TestTTYAnnouncedResetUsesInlineClockAndPaceWithoutCredits(t *testing.T) {
	oldProfile := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.ANSI)
	t.Cleanup(func() { lipgloss.SetColorProfile(oldProfile) })

	now := time.Date(2026, 12, 1, 19, 0, 0, 0, time.UTC)
	at := now.Add(5 * time.Hour)
	target := 180
	windows := map[quota.WindowName]quota.AggregateResult{
		quota.Window7Day: {RemainingPct: 20, AnnouncedResetAtUnix: at.Unix(), NextRefillAtUnix: at.Unix(), PaceAdvice: quota.PaceBurnHarder, PaceTargetPct: &target},
	}
	report := app.Report{Providers: []app.ProviderReport{{
		ID:             provider.Codex,
		AnnouncedReset: &app.CodexResetAnnouncement{At: at, Source: "https://codex-resets.com"},
		Results: []quota.Result{
			{Status: quota.StatusOK, Windows: map[quota.WindowName]quota.Window{
				quota.Window7Day:  {RemainingPct: 20, ResetAtUnix: at.Add(-time.Hour).Unix()},
				quota.Window5Hour: {RemainingPct: 40, ResetAtUnix: now.Add(time.Hour).Unix()},
			}},
			{Status: quota.StatusOK, Windows: map[quota.WindowName]quota.Window{
				quota.Window7Day: {RemainingPct: 20, ResetAtUnix: at.Add(24 * time.Hour).Unix()},
			}},
		},
		Aggregate: &app.AggregateReport{ProviderID: provider.Codex, Windows: windows},
		ProxyPools: []app.ProxyPoolReport{{Name: "Cyber", Aggregate: &app.AggregateReport{
			ProviderID: provider.Codex, Windows: windows,
		}}},
	}}}
	var out bytes.Buffer
	if err := writeTTY(&out, BuildTTYModel(report, now)); err != nil {
		t.Fatal(err)
	}
	display := stripANSI(out.String())
	if strings.Count(display, "     ~5h") != 4 || !strings.Contains(display, "󰓅    180%") ||
		!strings.Contains(display, "󰦖      1h") ||
		strings.Contains(display, "codex-resets.com") || strings.Contains(display, "󰖅") {
		t.Fatalf("unexpected forecast:\n%s", display)
	}
	if strings.Count(out.String(), redStyle.Render("     ~5h")) != 4 ||
		!strings.Contains(out.String(), yellowStyle.Render("󰓅    180%")) {
		t.Fatalf("missing announced reset or burn-harder colour:\n%q", out.String())
	}
}

func TestTTYWeeklyForecastUsesAnnouncedHorizonWithEarlierCredit(t *testing.T) {
	now := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	for _, tt := range []struct {
		name   string
		hours  int
		advice string
		gap    bool
	}{
		{"later gap", 22, "󰓅", false},
		{"gap before reset", 60, "󰾆", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			at := now.Add(time.Duration(tt.hours) * time.Hour)
			credit := now.Add(6 * time.Hour).Unix()
			results := []quota.Result{
				{Status: quota.StatusOK, Plan: "pro", RateLimitTier: "codex_pro_20x",
					Windows:      map[quota.WindowName]quota.Window{quota.Window7Day: {RemainingPct: 90, ResetAtUnix: now.Add(166 * time.Hour).Unix()}},
					BankedResets: &quota.BankedResetForecast{GlobalResetAtUnix: at.Unix(), ScheduledAtUnix: []int64{credit}}},
				{Status: quota.StatusOK, Plan: "pro", RateLimitTier: "codex_pro_20x",
					Windows: map[quota.WindowName]quota.Window{quota.Window7Day: {RemainingPct: 100, ResetAtUnix: now.Add(166 * time.Hour).Unix()}}},
			}
			windows, _ := aggregate.Compute(results, now.Unix(), string(provider.Codex), nil)
			weekly := windows[quota.Window7Day]
			if weekly.NextRefillAtUnix != credit || weekly.GapStartS <= 0 || (weekly.GapStartS < at.Unix()-now.Unix()) != tt.gap {
				t.Fatalf("fixture needs an earlier credit and a long-range gap: %+v", weekly)
			}
			row := buildAggRows(windows, now.Unix(), &dashboardContext{})[0]
			note := stripANSI(row.Note)
			if !strings.Contains(note, tt.advice) || stripANSI(row.Reset) != codexTTYField("", "~"+fmtDuration(at.Unix()-now.Unix())) {
				t.Fatalf("pace doesn't explain the announced reset: %q", note)
			}
			if tt.gap {
				const gapStart = "1d 19h"
				if !strings.Contains(stripANSI(row.Burndown), gapStart) || !strings.Contains(stripANSI(row.PaceDiff), "17h") || strings.Contains(note, "") {
					t.Fatalf("pre-reset gap was hidden: %+v", row)
				}
			} else if !strings.Contains(stripANSI(row.Burndown), "22h") || !strings.Contains(stripANSI(row.PaceDiff), "53%") || strings.Contains(note, "53%") {
				t.Fatalf("future gap was shown in place of unused quota at the reset: %+v", row)
			}
		})
	}
}

func TestBuildTTYModelCodexBusinessPremium(t *testing.T) {
	result := codexprov.ParseUsageObservation([]byte(`{
		"plan_type":"self_serve_business_prolite",
		"rate_limit":{"primary_window":{"used_percent":10,"limit_window_seconds":604800}}
	}`), "member@example.com", "account").Result
	model := BuildTTYModel(app.Report{Providers: []app.ProviderReport{{
		ID: provider.Codex, Results: []quota.Result{result},
	}}}, time.Unix(1000, 0))
	if len(model.Sections) != 1 {
		t.Fatalf("sections = %d, want 1", len(model.Sections))
	}
	header := model.Sections[0].Header
	if !strings.Contains(header, "Business Premium") || !strings.Contains(header, "member@example.com") {
		t.Fatalf("missing business account label: %s", header)
	}
	if strings.Contains(header, "self_serve_business") || !strings.Contains(header, "5x") || strings.Contains(header, "10x") {
		t.Fatalf("raw slug or incorrect multiplier in header: %s", header)
	}
}

func TestBuildTTYModelCodexPlanMultipliers(t *testing.T) {
	for _, tt := range []struct {
		plan string
		tier string
		want string
	}{
		{plan: "plus", want: "Plus"},
		{plan: "plus", tier: "provider_10x", want: "Plus"},
		{plan: "prolite", want: "Pro 10x"},
		{plan: "pro", want: "Pro 20x"},
		{plan: "promax", want: "Pro 50x"},
		{plan: "self_serve_business_prolite", want: "Business Premium 5x"},
	} {
		t.Run(tt.want, func(t *testing.T) {
			model := BuildTTYModel(app.Report{Providers: []app.ProviderReport{{
				ID: provider.Codex,
				Results: []quota.Result{{
					Status: quota.StatusOK, Plan: tt.plan, RateLimitTier: tt.tier,
				}},
			}}}, time.Unix(1000, 0))
			if got, want := stripANSI(model.Sections[0].Header), "          Codex "+tt.want; got != want {
				t.Fatalf("header = %q, want %q", got, want)
			}
		})
	}
}

func TestBuildTTYModel_SingleProvider(t *testing.T) {
	now := time.Unix(1000, 0)
	report := app.Report{
		GeneratedAt: now,
		Providers: []app.ProviderReport{
			{
				ID:   provider.Claude,
				Name: "claude",
				Results: []quota.Result{
					{
						Status: quota.StatusOK,
						Email:  "test@example.com",
						Plan:   "max",
						Windows: map[quota.WindowName]quota.Window{
							quota.Window5Hour: {RemainingPct: 75, ResetAtUnix: 10000},
						},
					},
				},
			},
		},
	}

	model := BuildTTYModel(report, now)

	if len(model.Sections) != 1 {
		t.Fatalf("expected 1 section, got %d", len(model.Sections))
	}

	sec := model.Sections[0]
	if !strings.Contains(stripANSI(sec.Header), "Claude Max · test@example.com") {
		t.Fatalf("unexpected Claude account label: %s", sec.Header)
	}
	if sec.Separator == "" {
		t.Error("first section should have a separator")
	}
	if sec.Header == "" {
		t.Error("expected non-empty header")
	}
	if len(sec.WindowRows) != 1 {
		t.Fatalf("expected 1 window row, got %d", len(sec.WindowRows))
	}
	row := sec.WindowRows[0]
	if row.Bar == "" {
		t.Error("expected non-empty bar")
	}
	if row.Pct == "" {
		t.Error("expected non-empty pct")
	}
	if row.Reset == "" {
		t.Error("expected non-empty reset")
	}
	if row.PaceDiff == "" {
		t.Error("expected non-empty pace diff")
	}
	if row.Burndown == "" {
		t.Error("expected non-empty burndown")
	}
}

func TestBuildTTYModel_GenericDurationWindowUsesExactPeriod(t *testing.T) {
	now := time.Unix(1_000, 0)
	report := app.Report{
		GeneratedAt: now,
		Providers: []app.ProviderReport{{
			ID:   provider.Codex,
			Name: "codex",
			Results: []quota.Result{{
				Status: quota.StatusOK,
				Windows: map[quota.WindowName]quota.Window{
					"1d": {RemainingPct: 75, ResetAtUnix: now.Unix() + 43_200},
				},
			}},
		}},
	}

	model := BuildTTYModel(report, now)
	if len(model.Sections) != 1 || len(model.Sections[0].WindowRows) != 1 {
		t.Fatalf("model = %#v, want one 1d row", model)
	}
	row := model.Sections[0].WindowRows[0]
	if got := strings.TrimSpace(stripANSI(row.Label)); got != "1d" {
		t.Errorf("label = %q, want 1d", got)
	}
	if !strings.Contains(stripANSI(row.PaceDiff), "+25") {
		t.Errorf("pace diff = %q, want +25", stripANSI(row.PaceDiff))
	}
}

func TestBuildTTYModel_ErrorResult(t *testing.T) {
	now := time.Unix(1000, 0)
	report := app.Report{
		GeneratedAt: now,
		Providers: []app.ProviderReport{
			{
				ID:   provider.Codex,
				Name: "codex",
				Results: []quota.Result{
					{
						Status: quota.StatusError,
						Error:  &quota.ErrorInfo{Message: "token expired"},
					},
				},
			},
		},
	}

	model := BuildTTYModel(report, now)

	if len(model.Sections) != 1 {
		t.Fatalf("expected 1 section, got %d", len(model.Sections))
	}

	sec := model.Sections[0]
	if len(sec.WindowRows) != 0 {
		t.Errorf("expected 0 window rows for error result, got %d", len(sec.WindowRows))
	}
}

func TestBuildTTYModelUsageErrorsShowStateAndRecovery(t *testing.T) {
	for _, test := range []struct {
		name          string
		provider      provider.ID
		code          string
		status        int
		signInCommand string
		cached        bool
		want          string
	}{
		{name: "CQ-managed Codex login", provider: provider.Codex, code: "auth_expired", status: 401, signInCommand: "cq codex login", want: "sign in again with cq codex login"},
		{name: "unknown usage", provider: provider.Codex, code: "usage_unverified", want: "usage unknown — run cq check codex --refresh"},
		{name: "external Codex login", provider: provider.Codex, code: "auth_expired", status: 401, want: "sign-in required — sign in again where you added this account"},
		{name: "Gemini login", provider: provider.Gemini, code: "auth_expired", status: 401, want: "sign-in required — sign in again to Antigravity"},
		{name: "Claude usage 401", provider: provider.Claude, code: "api_error", status: 401, want: "sign-in required — run cq claude login"},
		{name: "missing Grok login", provider: provider.Grok, code: "not_configured", want: "account not configured — run cq grok login"},
		{name: "Z.ai rejected key", provider: provider.ZAI, code: "auth_expired", status: 403, want: "API key rejected — replace the configured key"},
		{name: "rate limit with cached usage", provider: provider.Claude, code: "api_error", status: 429, cached: true, want: "usage check rate limited — retry later — using cache from 1m ago"},
		{name: "unexpected error", provider: provider.Codex, code: "fetch_error", want: "usage unavailable — run cq check codex --refresh"},
	} {
		t.Run(test.name, func(t *testing.T) {
			result := quota.ErrorResult(test.code, "raw diagnostic", test.status)
			result.Error.SignInCommand = test.signInCommand
			if test.cached {
				result.Status = quota.StatusOK
				result.CacheAge = 60
				result.Windows = map[quota.WindowName]quota.Window{quota.Window7Day: {RemainingPct: 50, ResetAtUnix: 4600}}
			}
			model := BuildTTYModel(app.Report{Providers: []app.ProviderReport{{
				ID: test.provider, Results: []quota.Result{result},
			}}}, time.Unix(1000, 0))
			if header := stripANSI(model.Sections[0].Header); !strings.HasSuffix(header, "· "+test.want) {
				t.Fatalf("header = %q, want suffix %q", header, test.want)
			}
		})
	}
}

func TestBuildTTYModel_WithAggregate(t *testing.T) {
	now := time.Unix(1000, 0)
	report := app.Report{
		GeneratedAt: now,
		Providers: []app.ProviderReport{
			{
				ID:   provider.Claude,
				Name: "claude",
				Results: []quota.Result{
					{
						Status: quota.StatusOK,
						Plan:   "max",
						Windows: map[quota.WindowName]quota.Window{
							quota.Window5Hour: {RemainingPct: 80, ResetAtUnix: 10000},
						},
					},
				},
				Aggregate: &app.AggregateReport{
					Kind: "weighted_pace",
					Summary: aggregate.AccountSummary{
						Count: 2, TotalMulti: 2, Label: "2 x max",
					},
					Windows: map[quota.WindowName]quota.AggregateResult{
						quota.Window5Hour: {
							RemainingPct: 75,
							ExpectedPct:  50,
							PaceDiff:     25,
							Burndown:     3600,
						},
					},
				},
			},
		},
	}

	model := BuildTTYModel(report, now)

	if len(model.Sections) != 1 {
		t.Fatalf("expected 1 section, got %d", len(model.Sections))
	}

	sec := model.Sections[0]
	if sec.ThinSep == "" {
		t.Error("expected non-empty thin separator before aggregate")
	}
	if sec.AggHeader == "" {
		t.Error("expected non-empty aggregate header")
	}
	if len(sec.AggRows) != 1 {
		t.Fatalf("expected 1 aggregate row, got %d", len(sec.AggRows))
	}
}

func TestBuildTTYModelShowsProxyEligibilityAndAggregate(t *testing.T) {
	oldProfile := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.ANSI)
	t.Cleanup(func() { lipgloss.SetColorProfile(oldProfile) })

	now := time.Unix(1_000, 0)
	report := app.Report{Providers: []app.ProviderReport{{
		ID: provider.Codex,
		Results: []quota.Result{{
			Status: quota.StatusOK,
			Plan:   "pro",
			Windows: map[quota.WindowName]quota.Window{
				quota.Window7Day: {RemainingPct: 97, ResetAtUnix: 303_400},
			},
		}},
		ProxyEligibility: &app.ProxyEligibilityReport{
			DiscoveredCount: 3,
			EligibleCount:   2,
			ExcludedCount:   1,
			Aggregate: &app.AggregateReport{
				ProviderID: provider.Codex,
				Summary:    aggregate.AccountSummary{Count: 2, TotalMulti: 40, Label: "2 × pro 20x = 40x"},
				Windows: map[quota.WindowName]quota.AggregateResult{
					quota.Window7Day: {RemainingPct: 49},
				},
			},
		},
	}}}

	model := BuildTTYModel(report, now)
	section := model.Sections[0]
	if got, want := stripANSI(section.ProxyHeader), "          Proxy 2 × pro 20x = 40x"; got != want {
		t.Fatalf("proxy header = %q, want %q", got, want)
	}
	if want := yellowStyle.Render(providerIcon(provider.Codex)); !strings.HasPrefix(section.ProxyHeader, "  "+want) {
		t.Fatalf("proxy icon does not use aggregate percentage colour: %q", section.ProxyHeader)
	}
	if len(section.ProxyRows) != 1 || !strings.Contains(section.ProxyRows[0].Pct, "49%") {
		t.Fatalf("proxy rows = %#v", section.ProxyRows)
	}
}

func TestBuildTTYModelHidesProxyAggregateWhenAllAccountsEligible(t *testing.T) {
	now := time.Unix(1_000, 0)
	report := app.Report{Providers: []app.ProviderReport{{
		ID: provider.Codex,
		Results: []quota.Result{{
			Status: quota.StatusOK,
			Plan:   "pro",
		}},
		Aggregate: &app.AggregateReport{
			ProviderID: provider.Codex,
			Summary:    aggregate.AccountSummary{Count: 3, TotalMulti: 60, Label: "3 × pro 20x = 60x"},
		},
		ProxyEligibility: &app.ProxyEligibilityReport{
			DiscoveredCount: 3,
			EligibleCount:   3,
			Aggregate: &app.AggregateReport{
				ProviderID: provider.Codex,
				Summary:    aggregate.AccountSummary{Count: 3, TotalMulti: 60, Label: "3 × pro 20x = 60x"},
			},
		},
	}}}

	section := BuildTTYModel(report, now).Sections[0]
	if section.AggHeader == "" {
		t.Fatal("provider aggregate missing")
	}
	if section.ProxyHeader != "" || len(section.ProxyRows) != 0 {
		t.Fatalf("redundant proxy aggregate rendered: header = %q, rows = %#v", section.ProxyHeader, section.ProxyRows)
	}
}

func TestBuildTTYModelShowsNamedProxyPoolAggregate(t *testing.T) {
	now := time.Unix(1_000, 0)
	report := app.Report{Providers: []app.ProviderReport{{
		ID: provider.Codex,
		Results: []quota.Result{{
			Status: quota.StatusOK,
			Plan:   "pro",
		}},
		ProxyPools: []app.ProxyPoolReport{{
			Name: "Cyber",
			ProxyEligibilityReport: app.ProxyEligibilityReport{
				DiscoveredCount: 3,
				EligibleCount:   2,
				ExcludedCount:   1,
				Aggregate: &app.AggregateReport{
					ProviderID: provider.Codex,
					Summary:    aggregate.AccountSummary{Count: 2, TotalMulti: 40, Label: "2 × pro 20x = 40x"},
					Windows: map[quota.WindowName]quota.AggregateResult{
						quota.Window7Day: {RemainingPct: 49},
					},
				},
			},
		}},
	}}}

	var output bytes.Buffer
	if err := writeTTY(&output, BuildTTYModel(report, now)); err != nil {
		t.Fatalf("write TTY: %v", err)
	}
	got := stripANSI(output.String())
	if !strings.Contains(got, "          Cyber 40x\n") {
		t.Fatalf("named proxy pool missing from output:\n%s", got)
	}
	if strings.Contains(got, "Proxy Cyber") {
		t.Fatalf("named pool retained redundant proxy label:\n%s", got)
	}
	if !strings.Contains(got, "49%") {
		t.Fatalf("named proxy pool rows missing from output:\n%s", got)
	}
}

func TestBuildTTYModelAlignsProviderAndSummaryTitles(t *testing.T) {
	now := time.Unix(1_000, 0)
	report := app.Report{Providers: []app.ProviderReport{{
		ID:         provider.Codex,
		Results:    []quota.Result{{Status: quota.StatusOK, Plan: "pro"}},
		Aggregate:  &app.AggregateReport{ProviderID: provider.Codex, Summary: aggregate.AccountSummary{TotalMulti: 60, Label: "3 × pro 20x = 60x"}},
		ProxyPools: []app.ProxyPoolReport{{Name: "Security Research"}, {Name: "安全研究"}},
	}}}
	for _, id := range []provider.ID{provider.Claude, provider.Gemini, provider.Grok, provider.ZAI} {
		report.Providers = append(report.Providers, app.ProviderReport{ID: id, Results: []quota.Result{{}}})
	}
	model := BuildTTYModel(report, now)
	section := model.Sections[0]
	for _, pair := range []struct{ header, title string }{
		{section.Header, "Codex Pro"},
		{section.AggHeader, "Codex 60x"},
		{section.ProxyPools[0].Header, "Security Research"},
		{section.ProxyPools[1].Header, "安全研究"},
		{model.Sections[1].Header, "Claude"},
		{model.Sections[2].Header, "Gemini"},
		{model.Sections[3].Header, "Grok"},
		{model.Sections[4].Header, "Z.ai"},
	} {
		header := stripANSI(pair.header)
		prefix, _, found := strings.Cut(header, pair.title)
		if !found || lipgloss.Width(prefix) != 11 || !strings.HasSuffix(prefix, "        ") {
			t.Errorf("header %q does not put %q at column 12 with a blank status slot", header, pair.title)
		}
	}
}

// TestBuildAggRows_UnderburnWithImminentOverrideKeepsUnderburn verifies that
// when GaugePos is in the underburn range (>= 4) and GaugeOverride is
// "imminent_block", buildAggRows must render the underburn columns (waste pct
// + deadline) rather than the overburn columns (dry-gap duration + start).
//
// This is the renderer half of the GaugeOverride contract: override is an
// orthogonal warning flag (shown via the warning glyph on the gauge icon) and
// must not change the layout branch selected by GaugePos. Before the fix,
// sustain.go rewrites Pos to 0, so the overburn branch fires in the renderer
// even though the natural rate is underburn.
func TestBuildAggRows_UnderburnWithImminentOverrideKeepsUnderburn(t *testing.T) {
	rows := buildAggRows(map[quota.WindowName]quota.AggregateResult{
		quota.Window7Day: {
			RemainingPct:   90,
			ExpectedPct:    50,
			GaugePos:       6, // severe underburn (natural position)
			GaugeOverride:  "imminent_block",
			WastedPct:      42,
			WasteDeadlineS: 7200, // 2h
		},
	}, 0, &dashboardContext{})

	if len(rows) != 1 {
		t.Fatalf("expected 1 aggregate row, got %d", len(rows))
	}

	// PaceDiff column must show waste pct (underburn: waste magnitude), not a dry-gap duration.
	pace := stripANSI(rows[0].PaceDiff)
	if strings.Contains(pace, "—") {
		t.Errorf("underburn override: PaceDiff should show waste pct, got em-dash %q", pace)
	}
	if !strings.Contains(pace, "42%") {
		t.Errorf("underburn override: PaceDiff should contain waste pct 42%%, got %q", pace)
	}

	// Burndown column must show waste deadline (2h), not a dry-gap start.
	dry := stripANSI(rows[0].Burndown)
	if strings.Contains(dry, "—") {
		t.Errorf("underburn override: Burndown should show deadline, got em-dash %q", dry)
	}
	if !strings.Contains(dry, "2h") {
		t.Errorf("underburn override: Burndown should contain deadline 2h, got %q", dry)
	}

	// The warning glyph must appear beside the moved gauge.
	reset := rows[0].Note
	// fa-warning U+F071 is the override glyph; it must be present.
	if !strings.Contains(reset, "\U0000F071") {
		t.Errorf("underburn override: Gauge should contain warning glyph \\uF071, got %q", reset)
	}
}

func TestBuildAggRows_OverburnWithoutGapUsesEmDash(t *testing.T) {
	rows := buildAggRows(map[quota.WindowName]quota.AggregateResult{
		quota.Window5Hour: {
			RemainingPct: 20,
			ExpectedPct:  80,
			GaugePos:     0,
		},
	}, 0, &dashboardContext{})

	if len(rows) != 1 {
		t.Fatalf("expected 1 aggregate row, got %d", len(rows))
	}

	pace := stripANSI(rows[0].PaceDiff)
	if strings.Contains(pace, "now") {
		t.Fatalf("expected missing gap duration to avoid now, got %q", pace)
	}
	if !strings.Contains(pace, "—") {
		t.Fatalf("expected missing gap duration to render em dash, got %q", pace)
	}

	dry := stripANSI(rows[0].Burndown)
	if strings.Contains(dry, "now") {
		t.Fatalf("expected missing gap start to avoid now, got %q", dry)
	}
	if !strings.Contains(dry, "—") {
		t.Fatalf("expected missing gap start to render em dash, got %q", dry)
	}
}

func TestBuildAggRows_OverburnImmediateGapRendersNowAndDuration(t *testing.T) {
	rows := buildAggRows(map[quota.WindowName]quota.AggregateResult{
		quota.Window5Hour: {
			RemainingPct: 20,
			ExpectedPct:  80,
			GaugePos:     0,
			GapStartS:    0,
			GapDurationS: 3600,
		},
	}, 0, &dashboardContext{})

	if len(rows) != 1 {
		t.Fatalf("expected 1 aggregate row, got %d", len(rows))
	}

	pace := stripANSI(rows[0].PaceDiff)
	if !strings.Contains(pace, "1h") {
		t.Fatalf("expected immediate gap duration to render formatted duration, got %q", pace)
	}

	dry := stripANSI(rows[0].Burndown)
	if !strings.Contains(dry, "now") {
		t.Fatalf("expected immediate gap start to render now, got %q", dry)
	}
}

func TestBuildTTYModel_MultipleSections(t *testing.T) {
	now := time.Unix(1000, 0)
	report := app.Report{
		GeneratedAt: now,
		Providers: []app.ProviderReport{
			{
				ID:   provider.Claude,
				Name: "claude",
				Results: []quota.Result{
					{Status: quota.StatusOK, Windows: map[quota.WindowName]quota.Window{
						quota.Window5Hour: {RemainingPct: 50, ResetAtUnix: 5000},
					}},
				},
			},
			{
				ID:   provider.Codex,
				Name: "codex",
				Results: []quota.Result{
					{Status: quota.StatusOK, Windows: map[quota.WindowName]quota.Window{
						quota.WindowPro: {RemainingPct: 90, ResetAtUnix: 80000},
					}},
				},
			},
		},
	}

	model := BuildTTYModel(report, now)

	if len(model.Sections) != 2 {
		t.Fatalf("expected 2 sections, got %d", len(model.Sections))
	}
	if model.Sections[0].Separator == "" {
		t.Error("first section should have separator")
	}
	if model.Sections[1].Separator == "" {
		t.Error("second section should have separator")
	}
}

func TestBuildTTYModel_MultiResultProviderClosingSeparator(t *testing.T) {
	now := time.Unix(1000, 0)
	report := app.Report{
		GeneratedAt: now,
		Providers: []app.ProviderReport{
			{
				ID:   provider.Claude,
				Name: "claude",
				Results: []quota.Result{
					{Status: quota.StatusOK, Email: "a@b.com", Windows: map[quota.WindowName]quota.Window{
						quota.Window5Hour: {RemainingPct: 50, ResetAtUnix: 5000},
					}},
					{Status: quota.StatusOK, Email: "c@d.com", Windows: map[quota.WindowName]quota.Window{
						quota.Window5Hour: {RemainingPct: 80, ResetAtUnix: 5000},
					}},
				},
			},
		},
	}

	model := BuildTTYModel(report, now)

	// Two results in one provider → 2 sections (first with separator, second without)
	if len(model.Sections) != 2 {
		t.Fatalf("expected 2 sections, got %d", len(model.Sections))
	}
	if model.Sections[0].Separator == "" {
		t.Error("first section should have separator")
	}
	if model.Sections[1].Separator != "" {
		t.Error("continuation section should have no separator")
	}
	// ClosingSeparator must always be set regardless of which section is last
	if model.ClosingSeparator == "" {
		t.Error("ClosingSeparator should be set even when last section has no separator")
	}
}

func TestBuildTTYModel_EmptyProviders(t *testing.T) {
	model := BuildTTYModel(app.Report{}, time.Unix(1000, 0))
	if len(model.Sections) != 0 {
		t.Errorf("expected 0 sections, got %d", len(model.Sections))
	}
	if model.ClosingSeparator != "" {
		t.Errorf("expected empty ClosingSeparator for empty report, got %q", model.ClosingSeparator)
	}
}

func TestRenderBar_Width(t *testing.T) {
	bar := renderBar(50, greenStyle, -1)
	// Strip ANSI codes to count visible characters
	stripped := stripANSI(bar)
	if len([]rune(stripped)) != barWidth {
		t.Errorf("bar visible width = %d, want %d (stripped: %q)", len([]rune(stripped)), barWidth, stripped)
	}
}

func TestRenderBar_PaceMarker(t *testing.T) {
	bar := renderBar(50, greenStyle, 50)
	if !strings.Contains(bar, "|") {
		t.Error("expected pace marker '|' in bar")
	}
}

func TestRenderSustainGauge_Width(t *testing.T) {
	gauge := renderSustainGauge(3, false) // on-pace position
	stripped := stripANSI(gauge)
	if len([]rune(stripped)) != gaugeWidth {
		t.Errorf("gauge visible width = %d, want %d", len([]rune(stripped)), gaugeWidth)
	}
}

func TestRenderSustainGauge_Positions(t *testing.T) {
	for pos := 0; pos < gaugeWidth; pos++ {
		gauge := renderSustainGauge(pos, false)
		stripped := stripANSI(gauge)
		if len([]rune(stripped)) != gaugeWidth {
			t.Errorf("pos=%d: visible width = %d, want %d", pos, len([]rune(stripped)), gaugeWidth)
		}
		runes := []rune(stripped)
		if runes[pos] != '\u2502' {
			t.Errorf("pos=%d: expected marker at position %d, got %c", pos, pos, runes[pos])
		}
	}
}

func TestMeasuredSepWidth(t *testing.T) {
	t.Run("empty model returns 0", func(t *testing.T) {
		model := TTYModel{}
		got := measuredSepWidth(model)
		if got != 0 {
			t.Errorf("measuredSepWidth(empty) = %d, want 0", got)
		}
	})

	t.Run("measures widest row", func(t *testing.T) {
		short := TTYWindowRow{Label: "  5h  ", Bar: "bar", Pct: "50%", Reset: "1h", PaceDiff: "+1", Burndown: "2h"}
		long := TTYWindowRow{Label: "  7d  ", Bar: "longbar1234567890", Pct: "100%", Reset: "6d 23h", PaceDiff: "dry 1d 3h", Burndown: "in 1d 9h"}
		model := TTYModel{
			Sections: []TTYSection{
				{WindowRows: []TTYWindowRow{short}, AggRows: []TTYWindowRow{long}},
			},
		}
		got := measuredSepWidth(model)
		want := rowVisibleWidth(long)
		if got != want {
			t.Errorf("measuredSepWidth = %d, want %d (widest row)", got, want)
		}
	})

	t.Run("wide header wins over narrow rows", func(t *testing.T) {
		header := "  ✻   Claude max 20x · very.long.email.address.that.makes.header.wide@example-domain.com"
		narrow := TTYWindowRow{Label: "  5h  ", Bar: "bar", Pct: "50%"}
		model := TTYModel{
			Sections: []TTYSection{
				{Header: header, WindowRows: []TTYWindowRow{narrow}},
			},
		}
		got := measuredSepWidth(model)
		headerW := visibleWidth(header)
		if got != headerW {
			t.Errorf("measuredSepWidth = %d, want %d (header width)", got, headerW)
		}
	})
}

func TestHeaderVisibleWidth(t *testing.T) {
	tests := []struct {
		name string
		r    quota.Result
		id   provider.ID
		want int
	}{
		{
			name: "no plan no email",
			r:    quota.Result{},
			id:   provider.Claude,
			want: 12,
		},
		{
			name: "with plan only",
			r:    quota.Result{Plan: "max"},
			id:   provider.Claude,
			want: 12 + 1 + len("max"), // " max"
		},
		{
			name: "plan with multiplier",
			r:    quota.Result{Plan: "max", RateLimitTier: "default_claude_max_20x"},
			id:   provider.Claude,
			want: 12 + 1 + len("max") + len(" 20x"),
		},
		{
			name: "plan with email",
			r:    quota.Result{Plan: "max", Email: "a@b.com"},
			id:   provider.Claude,
			want: 12 + 1 + len("max") + 3 + len("a@b.com"),
		},
		{
			name: "Codex canonical business label",
			r:    quota.Result{Plan: "self_serve_business_prolite"},
			id:   provider.Codex,
			want: 12 + 1 + len("business premium 5x"),
		},
		{
			name: "Codex unknown business variant",
			r:    quota.Result{Plan: "self_serve_business_promax"},
			id:   provider.Codex,
			want: 12 + 1 + len("self_serve_business_promax"),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := headerVisibleWidth(tt.r, tt.id)
			if got != tt.want {
				t.Errorf("headerVisibleWidth() = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestProviderIcon(t *testing.T) {
	tests := []struct {
		id   provider.ID
		want string
	}{
		{provider.Claude, "\u273B"},
		{provider.Codex, "\uF120"},
		{provider.Gemini, "\uF51B"},
		{provider.Grok, "𝕏"},
		{provider.ID("unknown"), "\u25CF"},
		{provider.ID(""), "\u25CF"},
	}
	for _, tt := range tests {
		got := providerIcon(tt.id)
		if got != tt.want {
			t.Errorf("providerIcon(%q) = %q, want %q", tt.id, got, tt.want)
		}
	}
}

func TestProviderDisplayName(t *testing.T) {
	tests := []struct {
		id   provider.ID
		want string
	}{
		{provider.Claude, "Claude"},
		{provider.Codex, "Codex"},
		{provider.Gemini, "Gemini"},
		{provider.ZAI, "Z.ai"},
		{provider.ID(""), ""},
	}
	for _, tt := range tests {
		got := providerDisplayName(tt.id)
		if got != tt.want {
			t.Errorf("providerDisplayName(%q) = %q, want %q", tt.id, got, tt.want)
		}
	}
}

func TestRenderBar_ClampAbove100(t *testing.T) {
	// renderBar(150, ...) must not panic and must produce a bar of barWidth visible chars.
	bar := renderBar(150, greenStyle, -1)
	stripped := stripANSI(bar)
	if len([]rune(stripped)) != barWidth {
		t.Errorf("renderBar(150) visible width = %d, want %d", len([]rune(stripped)), barWidth)
	}
	// All characters should be filled (█ / ━ style), not empty (╌ style).
	// The bar at 100% has no dim characters — verify no ╌ present.
	if strings.Contains(stripped, "\u254C") {
		t.Error("renderBar(150) should be fully filled but contains dim char ╌")
	}
}

func TestRenderBar_ClampBelowZero(t *testing.T) {
	// renderBar(-10, ...) must not panic and must produce a bar of barWidth visible chars.
	bar := renderBar(-10, greenStyle, -1)
	stripped := stripANSI(bar)
	if len([]rune(stripped)) != barWidth {
		t.Errorf("renderBar(-10) visible width = %d, want %d", len([]rune(stripped)), barWidth)
	}
	// The bar at 0% should be all empty characters — no filled chars (━).
	if strings.Contains(stripped, "\u2501") {
		t.Error("renderBar(-10) should be empty but contains filled char ━")
	}
}

func TestRenderSustainGauge_Unknown(t *testing.T) {
	// renderSustainGauge(-1, false) must not panic and must not contain a
	// marker character — pos -1 means "unknown", so no marker is placed.
	gauge := renderSustainGauge(-1, false)
	stripped := stripANSI(gauge)
	if strings.Contains(stripped, "\u2502") {
		t.Errorf("renderSustainGauge(-1) should have no marker, got %q", stripped)
	}
	if len([]rune(stripped)) != gaugeWidth {
		t.Errorf("renderSustainGauge(-1) visible width = %d, want %d", len([]rune(stripped)), gaugeWidth)
	}
}

func TestRenderBarMarkerOverlapsFilled(t *testing.T) {
	// When pct equals expectedPct, the marker should replace a filled cell.
	bar := renderBar(50, lipgloss.Style{}, 50)
	stripped := stripANSI(bar)
	if len([]rune(stripped)) != barWidth {
		t.Errorf("renderBar(50, 50) visible width = %d, want %d", len([]rune(stripped)), barWidth)
	}
	// The marker "|" must appear exactly once.
	count := strings.Count(stripped, "|")
	if count != 1 {
		t.Errorf("renderBar(50, 50) marker count = %d, want 1; bar = %q", count, stripped)
	}
}

func TestRenderBarMarkerAt100Pct(t *testing.T) {
	// When expectedPct is 100, the marker is clamped to the last position.
	bar := renderBar(100, lipgloss.Style{}, 100)
	stripped := stripANSI(bar)
	if len([]rune(stripped)) != barWidth {
		t.Errorf("renderBar(100, 100) visible width = %d, want %d", len([]rune(stripped)), barWidth)
	}
	runes := []rune(stripped)
	if runes[barWidth-1] != '|' {
		t.Errorf("renderBar(100, 100) last char = %q, want '|'", runes[barWidth-1])
	}
}

func TestOrderedWindowKeys_DynamicWindowOrder(t *testing.T) {
	windows := map[quota.WindowName]quota.Window{
		quota.Window5Hour:                          {},
		quota.Window7Day:                           {},
		quota.WindowName("7d:sonnet"):              {},
		quota.WindowName("5h:gpt-5.3-codex-spark"): {},
		quota.WindowName("7d:gpt-5.3-codex-spark"): {},
		quota.WindowPro:                            {},
	}

	got := orderedWindowKeys(windows)
	want := []quota.WindowName{
		quota.Window5Hour,
		quota.Window7Day,
		quota.WindowName("7d:sonnet"),
		quota.WindowName("5h:gpt-5.3-codex-spark"),
		quota.WindowName("7d:gpt-5.3-codex-spark"),
		quota.WindowPro,
	}

	if len(got) != len(want) {
		t.Fatalf("orderedWindowKeys length = %d, want %d (%v)", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("orderedWindowKeys[%d] = %q, want %q (all=%v)", i, got[i], want[i], got)
		}
	}
}

func TestBuildTTYModel_ModelScopedWindowsUseBucketHeaders(t *testing.T) {
	now := time.Unix(1000, 0)
	report := app.Report{
		GeneratedAt: now,
		Providers: []app.ProviderReport{
			{
				ID:   provider.Codex,
				Name: "codex",
				Results: []quota.Result{
					{
						Status: quota.StatusOK,
						Plan:   "plus",
						Windows: map[quota.WindowName]quota.Window{
							quota.Window5Hour:                          {RemainingPct: 75, ResetAtUnix: 10000},
							quota.Window7Day:                           {RemainingPct: 90, ResetAtUnix: 20000},
							quota.WindowName("7d:sonnet"):              {RemainingPct: 70, ResetAtUnix: 30000},
							quota.WindowName("5h:gpt-5.3-codex-spark"): {RemainingPct: 65, ResetAtUnix: 11000},
							quota.WindowName("7d:gpt-5.3-codex-spark"): {RemainingPct: 85, ResetAtUnix: 21000},
						},
					},
				},
			},
		},
	}

	model := BuildTTYModel(report, now)
	sec := model.Sections[0]

	labels := make([]string, 0, len(sec.WindowRows))
	for _, row := range sec.WindowRows {
		labels = append(labels, strings.TrimSpace(stripANSI(row.Label)))
	}

	want := []string{"5h", "7d", "sonnet", "7d", "gpt-5.3-codex-spark", "5h", "7d"}
	if len(labels) != len(want) {
		t.Fatalf("window row count = %d, want %d (%v)", len(labels), len(want), labels)
	}
	for i := range want {
		if labels[i] != want[i] {
			t.Fatalf("labels[%d] = %q, want %q (all=%v)", i, labels[i], want[i], labels)
		}
	}

	if strings.Contains(sec.WindowRows[2].Label, "\x1b[3m") || strings.Contains(sec.WindowRows[4].Label, "\x1b[3m") {
		t.Fatalf("bucket header labels should not be italic: %q / %q", sec.WindowRows[2].Label, sec.WindowRows[4].Label)
	}
}

// stripANSI removes ANSI escape sequences from a string.
func stripANSI(s string) string {
	var b strings.Builder
	i := 0
	for i < len(s) {
		if s[i] == '\033' {
			j := i + 1
			if j < len(s) && s[j] == '[' {
				j++
				for j < len(s) && !((s[j] >= 'A' && s[j] <= 'Z') || (s[j] >= 'a' && s[j] <= 'z')) {
					j++
				}
				if j < len(s) {
					j++ // skip the final letter
				}
				i = j
				continue
			}
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String()
}
