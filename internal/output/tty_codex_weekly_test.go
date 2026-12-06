package output

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/lipgloss"
	"github.com/jacobcxdev/cq/internal/app"
	"github.com/jacobcxdev/cq/internal/provider"
	"github.com/jacobcxdev/cq/internal/quota"
	"github.com/muesli/termenv"
)

func TestTTYCodexWeeklyAlignsAccountAndPoolForecast(t *testing.T) {
	now := time.Unix(50_000, 0).UTC()
	at := func(hours int) time.Time { return now.Add(time.Duration(hours) * time.Hour) }
	first, count, waste := 75, 4, 1
	accountCount := 2
	report := app.Report{Providers: []app.ProviderReport{{
		ID: provider.Codex,
		Results: []quota.Result{
			{Status: quota.StatusOK, AccountKey: "a", Email: "test-a@example.com", Windows: map[quota.WindowName]quota.Window{
				quota.Window7Day: {RemainingPct: 48, ResetAtUnix: at(48).Unix()},
			}, BankedResets: &quota.BankedResetForecast{
				ScheduledAtUnix: []int64{at(45).Unix(), at(46).Unix()},
				NextResetPinned: true,
				CreditInventory: &quota.ResetCreditInventorySummary{Count: &accountCount, NextExpiry: at(48)},
			}},
			{Status: quota.StatusOK, AccountKey: "b", Windows: map[quota.WindowName]quota.Window{
				quota.Window7Day: {RemainingPct: 21, ResetAtUnix: at(6).Unix()},
			}},
		},
		Aggregate: &app.AggregateReport{ProviderID: provider.Codex, Windows: map[quota.WindowName]quota.AggregateResult{
			quota.Window7Day: {
				RemainingPct: 10, ExpectedPct: 40, GaugePos: 2, GapStartS: 24 * 3600, GapDurationS: 12 * 3600,
				NextRefillWastePct: &waste, NextRefillWasteAtUnix: at(6).Unix(), WeeklyPlan: &quota.WeeklyPlan{
					AsOf: now, Until: at(6), Event: "natural_weekly", RateKnown: true,
					Advice: quota.PaceSlowDown, TargetPct: &first, CreditAt: at(24), CreditAccount: "a", CreditExpiry: at(72),
				},
			},
		}},
		SharedResetPlan: &quota.SharedResetPlanStatus{
			Shadow: true, Revision: 1, AsOf: now, ExpiresAt: now.Add(time.Minute), BankedCredits: &count,
			NextCreditExpiry: at(72),
		},
	}}}
	oldProfile := lipgloss.ColorProfile()
	t.Cleanup(func() { lipgloss.SetColorProfile(oldProfile) })
	lipgloss.SetColorProfile(termenv.Ascii)
	var plain bytes.Buffer
	if err := writeTTY(&plain, BuildTTYModel(report, now)); err != nil {
		t.Fatal(err)
	}
	lipgloss.SetColorProfile(termenv.ANSI)
	var rendered bytes.Buffer
	if err := writeTTY(&rendered, BuildTTYModel(report, now)); err != nil {
		t.Fatal(err)
	}
	if got := stripANSI(rendered.String()); got != plain.String() {
		t.Fatal("colour changed visible output")
	}
	for _, field := range []struct {
		style lipgloss.Style
		text  string
	}{
		{redStyle, "󰾆     75%"},
		{dimStyle, ""},
		{greenStyle, "󰖅       2"},
		{greenStyle, "󰖅       4"},
		{yellowStyle, "      1%"},
		{yellowStyle, "󱢏  1d 21h"},
		{redStyle, "󱢏     ~1d"},
		{yellowStyle, "󰅕     +1h"},
		{yellowStyle, "󰻢      2d"},
		{yellowStyle, "󰻢      3d"},
		{redStyle, "󰦖      6h"},
	} {
		if want := field.style.Render(field.text); !strings.Contains(rendered.String(), want) {
			t.Errorf("missing coloured field %q", want)
		}
	}
	lines := strings.Split(plain.String(), "\n")
	find := func(fragment string) string {
		t.Helper()
		for _, line := range lines {
			if strings.Contains(line, fragment) {
				return line
			}
		}
		t.Fatalf("missing %q in:\n%s", fragment, rendered.String())
		return ""
	}
	const (
		paceColumn   = 37
		resetColumn  = 48
		gapColumn    = 59
		runoutColumn = 70
	)
	fieldAt := func(line string, column int, field string) {
		t.Helper()
		cells := []rune(line)
		if !strings.HasPrefix(string(cells[min(column, len(cells)):]), field) {
			t.Errorf("column %d must start with %q in %q", column+1, field, line)
		}
	}
	quotaLine := find("󰪟     10%")
	fieldAt(quotaLine, resetColumn, "󰦖      6h")
	fieldAt(quotaLine, gapColumn, "     12h")
	fieldAt(quotaLine, runoutColumn, "󰅒      1d")
	paceLine := find("󰾆     75%")
	fieldAt(paceLine, paceColumn, "󰾆     75%")
	fieldAt(paceLine, resetColumn, "󰖅       4")
	fieldAt(paceLine, gapColumn, "      1%")
	fieldAt(paceLine, runoutColumn, "󱢏     ~1d")
	track := []rune(paceLine)[14:34]
	if strings.Count(string(track), "│") != 1 || strings.Trim(string(track), "│─") != "" {
		t.Errorf("expected 20-cell gauge below the quota bar, got %q", string(track))
	}
	timeline := find("󰅕     +1h")
	fieldAt(timeline, paceColumn, "󰖅       2")
	fieldAt(timeline, resetColumn, "󱢏  1d 21h")
	fieldAt(timeline, runoutColumn, "󰻢      2d")
	fieldAt(find("󰻢      3d"), resetColumn, "󰻢      3d")
}

func TestCodexWeeklyCountdownUrgency(t *testing.T) {
	now := time.Unix(50_000, 0).UTC()
	oldProfile := lipgloss.ColorProfile()
	t.Cleanup(func() { lipgloss.SetColorProfile(oldProfile) })
	lipgloss.SetColorProfile(termenv.ANSI)
	for _, tt := range []struct {
		duration time.Duration
		style    lipgloss.Style
	}{
		{6 * 24 * time.Hour, greenStyle},
		{2 * 24 * time.Hour, yellowStyle},
		{27 * time.Minute, redStyle},
	} {
		t.Run(tt.duration.String(), func(t *testing.T) {
			at := now.Add(tt.duration)
			forecast := &quota.BankedResetForecast{EarlierScheduledAtUnix: []int64{at.Unix()}}
			credits := &quota.ResetCreditInventorySummary{NextExpiry: at}
			value := fmtDuration(int64(tt.duration.Seconds()))
			check := func(rendered, icon, text string, style lipgloss.Style) {
				t.Helper()
				if want := style.Render(codexTTYField(icon, text)); !strings.Contains(rendered, want) {
					t.Errorf("missing %q in %q", want, rendered)
				}
			}
			notes := strings.Join(codexAccountNotes(forecast, "a", credits, now.Unix()), "\n")
			check(notes, codexScheduledIcon, "~"+value, tt.style)
			check(notes, codexExpiryIcon, value, tt.style)
			row := buildCodexWeeklyAggregate(quota.AggregateResult{
				RemainingPct: 5, NextNaturalRefillAtUnix: at.Unix(),
			}, now.Unix(), codexTTYContext{credits: credits})
			check(row.Note, codexExpiryIcon, value, tt.style)
			check(row.Reset, resetIcon, value, tt.style)
			blocked := buildCodexWeeklyAggregate(quota.AggregateResult{
				NextNaturalRefillAtUnix: at.Unix(),
			}, now.Unix(), codexTTYContext{})
			check(blocked.Reset, resetIcon, value, boldRedStyle)
		})
	}
}

func TestCodexGaugeUsesForecastRatioWithinEachSeverity(t *testing.T) {
	if pos := codexGaugeMarker(-1, 0); pos != -1 {
		t.Fatalf("unknown gauge gets marker %d", pos)
	}
	if pos := codexGaugeMarker(0, 0); pos != 0 {
		t.Fatalf("exhausted gauge gets marker %d", pos)
	}
	if left, right := codexGaugeMarker(2, 1.2), codexGaugeMarker(2, 1.06); left >= right || right >= barWidth/2 {
		t.Errorf("overburn marker positions %d and %d do not resolve different deficits", left, right)
	}
	if pos := codexGaugeMarker(3, 1.04); pos != barWidth/2 {
		t.Errorf("on-pace marker is %d", pos)
	}
	if left, right := codexGaugeMarker(4, 0.93), codexGaugeMarker(4, 0.72); left <= barWidth/2 || left >= right {
		t.Errorf("underburn marker positions %d and %d do not resolve different surpluses", left, right)
	}
}

func TestCodexRefillWasteRequiresMatchingRefill(t *testing.T) {
	waste := 1
	result := quota.AggregateResult{
		NextRefillWasteAtUnix: 375, NextRefillWastePct: &waste,
	}
	if got := codexRefillWaste(result, 375, -1); got != "      1%" {
		t.Errorf("expected waste at its actual refill, got %q", got)
	}
	if got := codexRefillWaste(result, 400, -1); got != "" {
		t.Errorf("waste from an earlier refill leaked into the next clock, got %q", got)
	}
	if got := codexRefillWaste(result, 375, 1); got != "" {
		t.Errorf("duplicated the waste already shown on the quota row, got %q", got)
	}
}

func TestCodexWeekShowsDueCreditAndHidesExpiredSharedCount(t *testing.T) {
	now := time.Unix(50_000, 0).UTC()
	count := 2
	view := codexTTYContext{shared: &quota.SharedResetPlanStatus{
		Revision: 1, AsOf: now.Add(-time.Minute), ExpiresAt: now.Add(time.Minute),
		BankedCredits: &count, NextCreditExpiry: now,
	}}
	row := buildCodexWeeklyAggregate(quota.AggregateResult{
		NextScheduledResetAtUnix: now.Unix(), NextNaturalRefillAtUnix: now.Add(time.Hour).Unix(),
		WeeklyPlan: &quota.WeeklyPlan{CreditAt: now},
	}, now.Unix(), view)
	if row.Reset != "󰦖     now" || strings.Contains(row.Note, "󱢏") || strings.Contains(row.Note, "󰖅") {
		t.Fatalf("expected a due reset and an unknown banked count, got %+v", row)
	}
}
