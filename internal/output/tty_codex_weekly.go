package output

import (
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/charmbracelet/lipgloss"
	"github.com/jacobcxdev/cq/internal/app"
	"github.com/jacobcxdev/cq/internal/quota"
)

const (
	codexDriftIcon     = "\U000F029A"
	codexCreditIcon    = "\U000F0585"
	codexScheduledIcon = "\U000F188F"
	codexIntervalIcon  = "\U000F0155"
	codexExpiryIcon    = "\U000F0EE2"
	codexGlobalIcon    = "\uF06B"
	codexPhaseIcon     = "\U000F11FC"
	codexPinnedIcon    = "\uEBA0"
	codexWasteIcon     = "\uEFC7"
	codexRunoutColumn  = 70
)

type dashboardContext struct {
	shortWindow bool
	zai         map[quota.WindowName]app.ZAIResetWindowReport
	globalAt    int64
	credits     *quota.ResetCreditInventorySummary
	shared      *quota.SharedResetPlanStatus
}

func codexAnnouncement(pr app.ProviderReport, now int64) int64 {
	if reset := pr.AnnouncedReset; reset != nil && reset.At.Unix() > now {
		return reset.At.Unix()
	}
	if pr.Aggregate != nil {
		w := pr.Aggregate.Windows[quota.Window7Day]
		if w.AnnouncedResetAtUnix > now {
			return w.AnnouncedResetAtUnix
		}
		if w.WeeklyPlan != nil && w.WeeklyPlan.GlobalResetAt.Unix() > now {
			return w.WeeklyPlan.GlobalResetAt.Unix()
		}
	}
	for _, result := range pr.Results {
		if f := result.BankedResets; f != nil && f.GlobalResetAtUnix > now {
			return f.GlobalResetAtUnix
		}
	}
	return 0
}

type codexWeekNote struct {
	label, pace, reset, gap, runout string
}

func (n codexWeekNote) render() string {
	// The renderer adds the 11-cell note indent. These start under the
	// percentage, reset, gap, and runout columns of the quota row.
	var line strings.Builder
	for i, cell := range [...]string{n.label, n.pace, n.reset, n.gap, n.runout} {
		if cell == "" {
			continue
		}
		offset := [...]int{0, 26, 37, 48, codexRunoutColumn - len(windowNoteIndent)}[i]
		line.WriteString(strings.Repeat(" ", max(0, offset-visibleWidth(line.String()))))
		line.WriteString(cell)
	}
	return line.String()
}

func codexTTYField(icon, value string) string {
	return fmt.Sprintf("%s %7s", icon, value)
}

func codexCreditField(count int) string {
	style := greenStyle
	if count == 0 {
		style = dimStyle
	}
	return style.Render(codexTTYField(codexCreditIcon, fmt.Sprint(count)))
}

func codexClockField(icon string, at, now int64) string {
	if at <= 0 {
		return codexTTYField(icon, "—")
	}
	return codexTTYField(icon, fmtDuration(at-now))
}

func codexDeadlineStyle(at, now int64) lipgloss.Style {
	// These clocks describe time. Bold red is reserved for exhausted quota.
	return resetStyle(100, at, now, periodSeconds(quota.Window7Day))
}

func codexAccountNotes(forecast *quota.BankedResetForecast, key string, credits *quota.ResetCreditInventorySummary, now int64) []string {
	var rows []string
	var note codexWeekNote
	if credits != nil {
		if credits.Count != nil && *credits.Count > 0 {
			note.pace = codexCreditField(*credits.Count)
		}
		if credits.NextExpiry.Unix() > now {
			note.runout = codexDeadlineStyle(credits.NextExpiry.Unix(), now).Render(codexClockField(codexExpiryIcon, credits.NextExpiry.Unix(), now))
		}
	}
	if forecast != nil {
		scheduled := forecast.ScheduledAtUnix
		if len(scheduled) == 0 && forecast.WeeklyPlan != nil &&
			forecast.WeeklyPlan.CreditAccount == key && forecast.WeeklyPlan.CreditAt.Unix() > now {
			scheduled = []int64{forecast.WeeklyPlan.CreditAt.Unix()}
		}
		pinned := len(scheduled) > 0 && (forecast.NextResetPinned || forecast.PreviousWeeklyPlan != nil ||
			(forecast.WeeklyPlan != nil && forecast.WeeklyPlan.PinnedCreditAccount == key &&
				forecast.WeeklyPlan.PinnedCreditAt.Unix() == scheduled[0]))
		earlier := forecast.EarlierScheduledAtUnix
		if pinned && len(earlier) > 0 && earlier[0] == scheduled[0] {
			earlier = earlier[1:]
		}
		if len(earlier) > 0 {
			note.reset = codexDeadlineStyle(earlier[0], now).Render(codexTTYField(codexScheduledIcon, "~"+fmtDuration(earlier[0]-now)))
			if len(earlier) > 1 {
				note.gap = codexDeadlineStyle(earlier[1], now).Render(codexTTYField(codexIntervalIcon, "+"+fmtDuration(earlier[1]-earlier[0])))
			}
			if len(scheduled) > 0 {
				rows = append(rows, note.render())
				note = codexWeekNote{}
			}
		}
		if len(scheduled) > 0 {
			icon, value := codexScheduledIcon, fmtDuration(scheduled[0]-now)
			if pinned {
				icon = codexPinnedIcon
			} else if forecast.WeeklyPlan != nil && scheduled[0] > now {
				value = "~" + value
			}
			note.reset = codexDeadlineStyle(scheduled[0], now).Render(codexTTYField(icon, value))
			if len(scheduled) > 1 {
				note.gap = codexDeadlineStyle(scheduled[1], now).Render(codexTTYField(codexIntervalIcon, "+"+fmtDuration(scheduled[1]-scheduled[0])))
			}
		}
	}
	if line := note.render(); line != "" {
		rows = append(rows, line)
	}
	return rows
}

func codexPaceField(advice quota.PaceAdvice, percent *int) string {
	switch advice {
	case quota.PaceKeep:
		return greenStyle.Render(codexTTYField("\U000F0F85", "—"))
	case quota.PaceBurnHarder, quota.PaceSlowDown:
		if percent != nil {
			icon, style := "\U000F0F86", redStyle
			if advice == quota.PaceBurnHarder {
				icon, style = "\U000F04C5", yellowStyle
			}
			return style.Render(codexTTYField(icon, fmt.Sprintf("%d%%", *percent)))
		}
	}
	return ""
}

func codexPhaseNote(plan *quota.WeeklyPlan, now int64, currentPace, waste string) codexWeekNote {
	if plan == nil {
		return codexWeekNote{}
	}
	targets := plan.PaceTargets
	if plan.PreCreditPace(now) != nil {
		targets = plan.CreditPaceTargets
	}
	if len(targets) < 2 {
		return codexWeekNote{}
	}
	// Different forecast rates can round to the same visible recommendation.
	for _, phase := range targets[1:] {
		if phase.Percent == nil || phase.From.Unix() <= now {
			continue
		}
		advice := quota.PaceKeep
		switch {
		case *phase.Percent < 100:
			advice = quota.PaceSlowDown
		case *phase.Percent > 100:
			advice = quota.PaceBurnHarder
		}
		pace := codexPaceField(advice, phase.Percent)
		if pace == currentPace {
			continue
		}
		return codexWeekNote{
			label: dimStyle.Render(codexPhaseIcon + "  " + fmtDuration(phase.From.Unix()-now)),
			pace:  pace,
			gap:   waste,
		}
	}
	return codexWeekNote{}
}

func codexRefillWaste(a quota.AggregateResult, refill int64, alreadyShown int) string {
	if refill <= 0 {
		return ""
	}
	var pct *int
	if a.NextRefillWasteAtUnix == refill {
		pct = a.NextRefillWastePct
	} else if a.WeeklyPlan == nil && (a.NextRefillAtUnix == refill ||
		(a.NextRefillAtUnix == 0 && a.NextScheduledResetAtUnix == refill)) {
		pct = a.RemainingAtNextResetPct
	}
	if pct == nil || *pct <= 0 || *pct == alreadyShown {
		return ""
	}
	return yellowStyle.Render(codexTTYField(codexWasteIcon, fmt.Sprintf("%d%%", *pct)))
}

func codexWeeklyClock(a quota.AggregateResult, globalAt, now int64) (at int64, icon string) {
	if globalAt > now {
		return globalAt, codexGlobalIcon
	}
	at = a.NextNaturalRefillAtUnix
	if a.NextRefillAtUnix > now && (at <= now || a.NextRefillAtUnix < at) {
		at = a.NextRefillAtUnix
	}
	if plan := a.WeeklyPlan; plan != nil && (plan.Event == "natural_weekly" || plan.Event == "") &&
		plan.Until.Unix() > now && (at <= now || plan.Until.Unix() < at) {
		at = plan.Until.Unix()
	}
	if next, conditional := nextWeeklyCredit(a, now); !conditional && next > 0 && next >= now && (at <= now || next < at) {
		at = next
	}
	if at < now {
		at = 0
	}
	return at, resetIcon
}

func codexGaugeMarker(pos int, ratio float64) int {
	if pos < 0 {
		return -1
	}
	const center = barWidth / 2
	if ratio <= 0 {
		if pos == 3 {
			return center
		}
		return int(math.Round(float64(pos*(barWidth-1)) / 6))
	}
	if ratio > 1.05 {
		const edge = 1 - 1.0/1.05
		severity := min(1, (1-1/ratio-edge)/(.40-edge))
		return center - 1 - int(math.Round(severity*float64(center-1)))
	}
	if ratio < .95 {
		severity := min(1, (.95-ratio)/.55)
		return center + 1 + int(math.Round(severity*float64(barWidth-center-2)))
	}
	return center
}

func buildDashboardAggregate(name quota.WindowName, a quota.AggregateResult, now int64, view dashboardContext) TTYWindowRow {
	globalAt := view.globalAt
	if globalAt <= now {
		globalAt = a.AnnouncedResetAtUnix
	}
	if globalAt <= now && a.WeeklyPlan != nil {
		globalAt = a.WeeklyPlan.GlobalResetAt.Unix()
	}
	if forecast := a.AnnouncedResetForecast; globalAt > now && forecast != nil && (a.WeeklyPlan == nil || a.WeeklyPlan.LimitedScope) {
		a.GapStartS, a.GapDurationS = forecast.GapStartS, forecast.GapDurationS
		a.GaugePos, a.GaugeRatio, a.GaugeOverride = forecast.GaugePos, forecast.GaugeRatio, forecast.GaugeOverride
		a.WastedPct, a.WasteDeadlineS = forecast.RemainingAtResetPct, globalAt-now
		a.PaceAdvice, a.PaceTargetPct = forecast.PaceAdvice, forecast.PaceTargetPct
		a.NextRefillWasteAtUnix, a.NextRefillWastePct = globalAt, &forecast.RemainingAtResetPct
	}
	var barForce lipgloss.Style
	style, gaugeStyleForRow := pctStyle(a.RemainingPct), gaugeStyle(a.GaugePos)
	if a.RemainingPct <= 0 {
		barForce, style, gaugeStyleForRow = redStyle, dimStyle, dimStyle
	}
	refill, icon := codexWeeklyClock(a, globalAt, now)
	clock := codexClockField(icon, refill, now)
	if icon == codexGlobalIcon {
		clock = codexTTYField(icon, "~"+fmtDuration(refill-now))
	}
	clockStyle := dimStyle
	if refill > 0 {
		clockStyle = resetStyle(a.RemainingPct, refill, now, periodSeconds(name))
	}
	row := TTYWindowRow{
		Label:    windowLabel(string(name)),
		Bar:      renderBar(a.RemainingPct, barForce, a.ExpectedPct),
		Pct:      windowPercentage(style, fmt.Sprintf("%d%%", a.RemainingPct)),
		Reset:    clockStyle.Render(clock),
		PaceDiff: codexTTYField(" ", ""), // Reserve the optional impact column.
		Burndown: gaugeStyleForRow.Render(codexTTYField("\U000F0152", "—")),
	}
	hasGap := a.GapDurationS > 0 || a.GapStartS > 0
	shownWaste := -1
	switch {
	case hasGap:
		if a.GapDurationS > 0 {
			row.PaceDiff = gaugeStyleForRow.Render(codexTTYField("\uEE8E", fmtDuration(a.GapDurationS)))
		}
		row.Burndown = gaugeStyleForRow.Render(codexTTYField("\U000F0152", fmtDuration(a.GapStartS)))
	case a.GaugePos >= 4 && a.WastedPct > 0:
		shownWaste = a.WastedPct
		row.PaceDiff = gaugeStyleForRow.Render(codexTTYField(codexWasteIcon, fmt.Sprintf("%d%%", shownWaste)))
		if a.WasteDeadlineS > 0 {
			row.Burndown = gaugeStyleForRow.Render(codexTTYField("\U000F1557", fmtDuration(a.WasteDeadlineS)))
		}
	}

	gaugeIcon, markerStyle := codexDriftIcon, gaugeStyleForRow
	if a.GaugeOverride == "imminent_block" || (hasGap && a.GapStartS == 0) {
		gaugeIcon, markerStyle = "\uF071", boldRedStyle
	}
	marker := codexGaugeMarker(a.GaugePos, a.GaugeRatio)
	note := codexWeekNote{label: markerStyle.Render(gaugeIcon) + "  " + renderSustainTrack(barWidth, marker, markerStyle)}
	if plan := a.WeeklyPlan; plan != nil {
		if !plan.LimitedScope && plan.CreditPaceFeasibility != quota.CreditPaceWindowLimited {
			note.pace = codexPaceField(plan.PaceAdviceAt(now))
		}
	} else {
		note.pace = codexPaceField(a.PaceAdvice, a.PaceTargetPct)
	}
	if next, conditional := nextWeeklyCredit(a, now); next > 0 && next >= now && (next != refill || conditional) {
		value := fmtDuration(next - now)
		if conditional {
			value = "~" + value
		}
		note.runout = codexDeadlineStyle(next, now).Render(codexTTYField(codexScheduledIcon, value))
	}
	inventory, warning := view.creditStatus(now)
	if reset, ok := view.zai[name]; ok {
		inventory = &quota.ResetCreditInventorySummary{Count: reset.Count}
		if reset.NextExpiry != nil {
			inventory.NextExpiry = *reset.NextExpiry
		}
		note.runout, _ = zaiResetClocks(reset, now)
	}
	var expiry time.Time
	if inventory != nil {
		if inventory.Count != nil {
			note.reset = codexCreditField(*inventory.Count)
		}
		expiry = inventory.NextExpiry
	}
	if p := a.WeeklyPlan; p != nil {
		if p.CreditExpiry.Unix() > now && (expiry.Unix() <= now || p.CreditExpiry.Before(expiry)) {
			expiry = p.CreditExpiry
		}
		if p.Event == "credit_expiry" && p.Until.Unix() > now && (expiry.Unix() <= now || p.Until.Before(expiry)) {
			expiry = p.Until
		}
	}
	waste := codexRefillWaste(a, refill, shownWaste)
	phase := codexPhaseNote(a.WeeklyPlan, now, note.pace, waste)
	if a.WeeklyPlan != nil && a.WeeklyPlan.CreditPaceFeasibility == quota.CreditPaceWindowLimited && warning == "" {
		warning = redStyle.Render("⚠ 5h window limits pace")
	}
	if phase.label == "" {
		note.gap = waste
		phase.label, warning = warning, ""
	}
	expiryAt := expiry.Unix()
	if expiryAt > now && expiryAt-now <= int64(24*time.Hour/time.Second) {
		phase.reset = codexDeadlineStyle(expiryAt, now).Render(codexClockField(codexExpiryIcon, expiryAt, now))
	}
	notes := []string{note.render()}
	if line := phase.render(); line != "" {
		notes = append(notes, line)
	}
	if warning != "" {
		notes = append(notes, warning)
	}
	row.Note = strings.Join(notes, "\n")
	return row
}

func (v dashboardContext) creditStatus(now int64) (*quota.ResetCreditInventorySummary, string) {
	inventory := v.credits
	if v.shared == nil {
		return inventory, ""
	}
	status := v.shared.At(time.Unix(now, 0))
	if (status.State == "current" || status.State == "waiting") &&
		(status.NextCreditExpiry.IsZero() || status.NextCreditExpiry.Unix() > now) &&
		(status.BankedCredits != nil || !status.NextCreditExpiry.IsZero()) {
		shared := quota.ResetCreditInventorySummary{Count: status.BankedCredits, NextExpiry: status.NextCreditExpiry}
		switch {
		case inventory == nil || (status.State == "current" && !status.Shadow && shared.Count != nil):
			inventory = &shared
		case inventory.Count == nil && shared.Count != nil:
			merged := *inventory
			merged.Count = shared.Count
			if merged.NextExpiry.IsZero() || (!shared.NextExpiry.IsZero() && shared.NextExpiry.Before(merged.NextExpiry)) {
				merged.NextExpiry = shared.NextExpiry
			}
			inventory = &merged
		}
	}
	if status.State == "roster_mismatch" {
		return inventory, redStyle.Render("⚠ Shared account mismatch")
	}
	if status.Shadow {
		return inventory, ""
	}
	switch status.State {
	case "waiting":
		return inventory, yellowStyle.Render("⚠ Shared plan pending")
	case "stale":
		return inventory, redStyle.Render("⚠ Shared plan stale")
	case "current":
		if status.Preview {
			return inventory, dimStyle.Render("⚠ Shared resets paused")
		}
	}
	return inventory, ""
}
