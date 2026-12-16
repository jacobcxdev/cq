package output

import (
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/lipgloss"
	"github.com/jacobcxdev/cq/internal/app"
	"github.com/jacobcxdev/cq/internal/provider"
	"github.com/jacobcxdev/cq/internal/quota"
	"github.com/muesli/termenv"
)

func TestZAIPeakClock(t *testing.T) {
	oldProfile := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.ANSI)
	t.Cleanup(func() { lipgloss.SetColorProfile(oldProfile) })

	paid := quota.Result{
		Status: quota.StatusOK, AccountID: "paid", Plan: "Coding Plan",
		Windows: map[quota.WindowName]quota.Window{quota.Window7Day: {RemainingPct: 80}},
	}
	start := quota.Result{
		Status: quota.StatusOK, AccountID: "start", Plan: "ZCode Start",
		Windows: map[quota.WindowName]quota.Window{"GLM · 7d": {RemainingPct: 100}},
	}
	for _, tt := range []struct {
		name   string
		hour   int
		minute int
		hold   bool
		want   string
	}{
		{"off-peak before warning", 4, 59, false, greenStyle.Render("󰡳   1h 1m")},
		{"hour before peak with hold enabled", 5, 0, true, yellowStyle.Render("󰡳      1h")},
		{"peak starts", 6, 0, false, redStyle.Render("󰡴      4h")},
		{"peak starts with hold enabled", 6, 0, true, boldRedStyle.Render("󰡴      4h")},
		{"peak ends with hold enabled", 10, 0, true, greenStyle.Render("󰡳     20h")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			now := time.Date(2026, 12, 7, tt.hour, tt.minute, 0, 0, time.UTC)
			report := app.Report{Providers: []app.ProviderReport{{ID: provider.ZAI, Results: []quota.Result{start, paid, paid}, ZAIPeakHoldEnabled: tt.hold}}}
			model := BuildTTYModel(report, now)
			matches := 0
			for _, section := range model.Sections {
				if strings.Contains(section.Header, tt.want) && strings.Contains(section.Header, "Coding Plan") {
					matches++
				}
				if strings.Contains(section.Header, "ZCode Start") && strings.ContainsAny(section.Header, "󰡴󰡳") {
					t.Fatalf("Start Plan got paid billing clock: %q", section.Header)
				}
			}
			if matches != 1 {
				t.Fatalf("got %d paid billing clocks, want one with %q", matches, tt.want)
			}
		})
	}
}

func TestZAIResetDashboardDistinguishesWindowAndAccount(t *testing.T) {
	now := time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC)
	next, pinned, expiry := now.Add(time.Hour), now.Add(2*time.Hour), now.Add(20*time.Hour)
	count, pace := 2, 135
	result := func(id string) quota.Result {
		return quota.Result{Status: quota.StatusOK, AccountID: id, Email: id, Windows: map[quota.WindowName]quota.Window{
			quota.Window5Hour: {RemainingPct: 60}, quota.Window7Day: {RemainingPct: 60},
		}}
	}
	report := app.Report{Providers: []app.ProviderReport{{
		ID: provider.ZAI, Results: []quota.Result{result("shared-label-a"), result("shared-label-b")},
		ZAIResetAccounts: map[string]map[quota.WindowName]app.ZAIResetWindowReport{
			"shared-label-a": {quota.Window5Hour: {Count: &count, PlannedAt: &next, PinnedAt: &pinned, NextExpiry: &expiry, RecommendedPacePct: &pace}},
			"shared-label-b": {quota.Window7Day: {PinnedAt: &next, PlannedAt: &next}},
		},
	}}}
	model := BuildTTYModel(report, now)
	for _, section := range model.Sections {
		switch {
		case strings.Contains(section.Header, "shared-label-a"):
			short := stripANSI(section.WindowRows[0].Note)
			want := []string{"󰖅       2", "󱢏     ~1h", "󰓅    135%", "󰻢     20h", "\n", "      2h"}
			for _, item := range want {
				if !strings.Contains(short, item) {
					t.Fatalf("missing %q in 5h note %q", item, short)
				}
			}
			if section.WindowRows[1].Note != "" {
				t.Fatal("short card leaked into weekly row")
			}
		case strings.Contains(section.Header, "shared-label-b"):
			weekly := stripANSI(section.WindowRows[1].Note)
			if section.WindowRows[0].Note != "" || !strings.Contains(weekly, "      1h") || strings.ContainsAny(weekly, "󱢏\n") {
				t.Fatalf("one pinned weekly clock expected, got %q", weekly)
			}
		}
	}
}

func TestZAIWindowDashboard(t *testing.T) {
	now := time.Unix(1800000000, 0)
	next, expiry := now.Add(time.Hour), now.Add(20*time.Hour)
	count, pace := 2, 75
	pr := app.ProviderReport{ID: provider.ZAI, Results: []quota.Result{{Status: quota.StatusOK, AccountID: "first", Windows: map[quota.WindowName]quota.Window{quota.Window5Hour: {RemainingPct: 60, ResetAtUnix: now.Unix() + 7200}, quota.Window7Day: {RemainingPct: 60}}}},
		ZAIResetAccounts: map[string]map[quota.WindowName]app.ZAIResetWindowReport{"first": {quota.Window5Hour: {Count: &count, PlannedAt: &next, NextExpiry: &expiry}}},
		Aggregate: &app.AggregateReport{ProviderID: provider.ZAI, Windows: map[quota.WindowName]quota.AggregateResult{
			quota.Window5Hour: {RemainingPct: 60, NextNaturalRefillAtUnix: now.Unix() + 7200, GaugePos: 1, GapDurationS: 3600, GapStartS: 3600, PaceAdvice: quota.PaceSlowDown, PaceTargetPct: &pace},
			quota.Window7Day:  {RemainingPct: 60, NextNaturalRefillAtUnix: now.Unix() + 172800, GaugePos: 5, WastedPct: 12, WasteDeadlineS: 172800},
		}}}
	s := BuildTTYModel(app.Report{Providers: []app.ProviderReport{pr}}, now).Sections[0]
	for i, row := range s.AggRows {
		if !strings.Contains(stripANSI(s.WindowRows[i].PaceDiff), codexDriftIcon) || !strings.Contains(stripANSI(row.Reset), resetIcon) || strings.Count(stripANSI(row.Note), "─") != barWidth-1 {
			t.Fatalf("wrong dashboard row %+v", row)
		}
	}
	short, week := s.AggRows[0], s.AggRows[1]
	for _, v := range []string{"󰾆     75%", "󰖅       2", "󱢏     ~1h", "󰻢     20h"} {
		if !strings.Contains(stripANSI(short.Note), v) {
			t.Errorf("missing %q in %q", v, short.Note)
		}
	}
	if !strings.Contains(stripANSI(week.PaceDiff), "12%") || strings.ContainsAny(week.Note, "󱢏󰖅󰻢") {
		t.Fatal(week)
	}
}
