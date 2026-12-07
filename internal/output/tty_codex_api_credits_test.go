package output

import (
	"bytes"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/lipgloss"
	"github.com/jacobcxdev/cq/internal/aggregate"
	"github.com/jacobcxdev/cq/internal/app"
	"github.com/jacobcxdev/cq/internal/provider"
	"github.com/jacobcxdev/cq/internal/quota"
	"github.com/muesli/termenv"
)

func TestTTYCodexAPICreditHeaders(t *testing.T) {
	oldProfile := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.ANSI)
	t.Cleanup(func() { lipgloss.SetColorProfile(oldProfile) })

	now := time.Unix(50_000, 0).UTC()
	longEmail := strings.Repeat("界", 31) + "@example.com"
	result := func(email string) quota.Result {
		return quota.Result{Email: email, Status: quota.StatusOK, Plan: "pro", Windows: map[quota.WindowName]quota.Window{
			quota.Window7Day: {RemainingPct: 49, ResetAtUnix: now.Add(time.Hour * 24).Unix()},
		}}
	}
	summary := func(multiplier int, label string) *app.AggregateReport {
		return &app.AggregateReport{ProviderID: provider.Codex, Summary: aggregate.AccountSummary{TotalMulti: multiplier, Label: label},
			Windows: map[quota.WindowName]quota.AggregateResult{quota.Window7Day: {RemainingPct: 43}}}
	}
	pr := app.ProviderReport{
		ID:        provider.Codex,
		Results:   []quota.Result{result("ICLOUD@example.com"), result("personal@example.com"), result(longEmail), result("unknown@example.com")},
		Aggregate: summary(145, "2 × Pro 50x + 2 × Pro 20x + 1 × Business Premium 5x = 145x"),
		ProxyPools: []app.ProxyPoolReport{{
			Name:                   "Cyber",
			ProxyEligibilityReport: app.ProxyEligibilityReport{Aggregate: summary(125, "2 × Pro 50x + 1 × Business Premium 5x + 1 × Pro 20x = 125x")},
		}},
	}
	report := app.Report{Providers: []app.ProviderReport{pr}}
	withoutCredits := BuildTTYModel(report, now)
	report.Providers[0].CodexAPICredits = &app.CodexAPICreditDisplay{
		AccountMicros: map[string]int64{"icloud@example.com": 512_130_000, "personal@example.com": 359_000_000, longEmail: 0},
		TotalMicros:   871_130_000,
	}
	withCredits := BuildTTYModel(report, now)
	var buf bytes.Buffer
	if err := writeTTY(&buf, withCredits); err != nil {
		t.Fatal(err)
	}
	plain := stripANSI(buf.String())
	for _, want := range []struct {
		name  string
		field string
		style lipgloss.Style
	}{
		{"ICLOUD@example.com", "󰄔 $512.13", greenStyle},
		{"personal@example.com", "󰄔 $359.00", greenStyle},
		{"Codex 145x", "󰄔 $871.13", greenStyle},
		{"界界", "󰄔   $0.00", redStyle},
	} {
		var line string
		for _, candidate := range strings.Split(plain, "\n") {
			if strings.Contains(candidate, want.name) {
				line = candidate
				break
			}
		}
		prefix, rest, found := strings.Cut(line, "󰄔")
		if !found || lipgloss.Width(prefix) != 70 || "󰄔"+rest != want.field ||
			!strings.HasPrefix(line, "  ") {
			t.Errorf("%s header = %q, want %q at column 70 after the existing gutter", want.name, line, want.field)
		}
		if !strings.Contains(buf.String(), want.style.Render(want.field)) {
			t.Errorf("%s credit field did not use the expected status colour", want.name)
		}
		if want.name == "界界" && !strings.HasSuffix(strings.TrimRight(prefix, " "), "…") {
			t.Errorf("long account title was not elided before the credit field: %q", line)
		}
	}
	for idx, section := range withCredits.Sections {
		if !slices.Equal(section.WindowRows, withoutCredits.Sections[idx].WindowRows) ||
			!slices.Equal(section.AggRows, withoutCredits.Sections[idx].AggRows) {
			t.Errorf("credit fields changed the account or aggregate quota rows in section %d", idx)
		}
		if strings.Contains(section.Header, "unknown@example.com") &&
			section.Header != withoutCredits.Sections[idx].Header {
			t.Errorf("account without credit data gained a field: %q", section.Header)
		}
	}
	if strings.Contains(plain, " × ") || !strings.Contains(plain, "          Cyber 125x\n") {
		t.Errorf("uncompacted pool headers or a Cyber credit field:\n%s", plain)
	}
}
