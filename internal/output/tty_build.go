package output

import (
	"fmt"
	"math"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/charmbracelet/lipgloss"
	"github.com/jacobcxdev/cq/internal/app"
	"github.com/jacobcxdev/cq/internal/provider"
	"github.com/jacobcxdev/cq/internal/provider/zai"
	"github.com/jacobcxdev/cq/internal/quota"
)

var icons = map[provider.ID]string{
	provider.Claude: "\u273B",     // ✻
	provider.Codex:  "\uF120",     //
	provider.Gemini: "\uF51B",     //
	provider.Grok:   "\U0001D54F", // 𝕏
	provider.ZAI:    "\U000F0C36", // nf-md-alpha_z_box_outline
}

const windowNoteIndent = "           "
const resetIcon = "\U000F0996"

// BuildTTYModel converts a Report into a structured TTYModel ready for rendering.
// It is a pure function — no I/O. The returned model contains pre-styled strings.
// Sections are built first, then separators are sized to the widest rendered line.
func BuildTTYModel(report app.Report, now time.Time) TTYModel {
	nowEpoch := now.Unix()

	model := TTYModel{
		Sections: make([]TTYSection, 0, len(report.Providers)+len(report.SharedBudgetSubscriptions)),
	}

	// Track which sections are provider-first (get separator) vs continuation (no separator).
	var providerFirstIdx []int
	for _, pr := range report.Providers {
		section := TTYSection{}
		isFirst := true
		var dashboard, poolView *dashboardContext
		var apiCredits *app.CodexAPICreditDisplay
		creditWidth := 0
		if pr.ID == provider.Codex {
			dashboard = &dashboardContext{
				globalAt: codexAnnouncement(pr, nowEpoch), credits: pr.CodexResetCreditInventory, shared: pr.SharedResetPlan,
			}
			poolView = &dashboardContext{globalAt: dashboard.globalAt}
			apiCredits = pr.CodexAPICredits
			if apiCredits != nil {
				creditWidth = max(7, len(formatAPICredit(apiCredits.Total.AvailableMicros)))
			}
		}
		if pr.ID == provider.ZAI {
			dashboard = &dashboardContext{shortWindow: true, zai: zaiResetAggregate(pr, now)}
			poolView = &dashboardContext{shortWindow: true}
		}
		var singleWeekly *quota.AggregateResult
		if pr.ID == provider.Codex && len(pr.Results) == 1 && pr.Aggregate != nil {
			if weekly := pr.Aggregate.Windows[quota.Window7Day]; weekly.WeeklyPlan != nil {
				singleWeekly = &weekly
			}
		}

		zaiClockShown := false
		for _, result := range accountDisplayOrder(pr, nowEpoch) {
			header, rows := buildResultBlock(result, pr.ID, nowEpoch, singleWeekly, dashboard)
			if apiCredits != nil {
				if balance, ok := apiCredits.Accounts[strings.ToLower(strings.TrimSpace(result.Email))]; ok {
					header = appendAPICredit(header, balance, creditWidth)
				}
			}
			if pr.ID == provider.ZAI {
				addZAIResetNotes(rows, pr.ZAIResetAccounts[result.AccountID], nowEpoch)
				if !zaiClockShown && zai.IsCodingPlanQuota(result) {
					header = appendZAIPeakClock(header, now, pr.ZAIPeakHoldEnabled)
					zaiClockShown = true
				}
			}
			if section.Header == "" {
				section.Header = header
				section.WindowRows = rows
			} else {
				if isFirst {
					providerFirstIdx = append(providerFirstIdx, len(model.Sections))
					isFirst = false
				}
				model.Sections = append(model.Sections, section)
				section = TTYSection{
					Header:     header,
					WindowRows: rows,
				}
			}
		}

		if pr.Aggregate != nil && singleWeekly == nil {
			section.AggHeader = buildAggHeader(pr.Aggregate)
			if apiCredits != nil {
				section.AggHeader = appendAPICredit(section.AggHeader, apiCredits.Total, creditWidth)
			}
			section.AggRows = buildAggRows(pr.Aggregate.Windows, nowEpoch, dashboard)
		}
		if pr.ProxyEligibility != nil && pr.ProxyEligibility.ExcludedCount > 0 {
			section.ProxyHeader = buildProxyEligibilityHeader(pr.ID, pr.ProxyEligibility)
			if pr.ProxyEligibility.Aggregate != nil {
				section.ProxyRows = buildAggRows(pr.ProxyEligibility.Aggregate.Windows, nowEpoch, poolView)
			}
		}
		for i := range pr.ProxyPools {
			pool := &pr.ProxyPools[i]
			block := TTYProxyBlock{Header: buildProxyPoolHeader(pr.ID, pool)}
			if pool.Aggregate != nil {
				block.Rows = buildAggRows(pool.Aggregate.Windows, nowEpoch, poolView)
			}
			section.ProxyPools = append(section.ProxyPools, block)
		}

		if isFirst {
			providerFirstIdx = append(providerFirstIdx, len(model.Sections))
		}
		model.Sections = append(model.Sections, section)
	}
	subscriptions := report.SharedBudgetSubscriptions
	lastAccount := make(map[string]int)
	for i, subscription := range subscriptions {
		lastAccount[subscription.ProviderID] = i
	}
	for i, subscription := range subscriptions {
		if i == 0 || subscriptions[i-1].ProviderID != subscription.ProviderID {
			providerFirstIdx = append(providerFirstIdx, len(model.Sections))
		}
		header, rows := buildSharedBudgetBlock(subscription, nowEpoch)
		section := TTYSection{Header: header, WindowRows: rows}
		if summary, ok := report.SharedBudgetAggregates[subscription.ProviderID]; ok && lastAccount[subscription.ProviderID] == i {
			section.AggHeader, section.AggRows = buildSharedBudgetAggregate(subscription, summary, nowEpoch)
		}
		model.Sections = append(model.Sections, section)
	}

	// Measure actual max width across all rendered content.
	sepWidth := measuredSepWidth(model)

	// Insert separators only on provider-first sections.
	firstSet := make(map[int]bool, len(providerFirstIdx))
	for _, idx := range providerFirstIdx {
		firstSet[idx] = true
	}
	for i := range model.Sections {
		if firstSet[i] {
			model.Sections[i].Separator = buildSeparator(sepWidth)
		}
		if model.Sections[i].AggHeader != "" || model.Sections[i].ProxyHeader != "" || len(model.Sections[i].ProxyPools) > 0 {
			model.Sections[i].ThinSep = buildThinSeparator(sepWidth)
		}
	}
	if len(model.Sections) > 0 {
		model.ClosingSeparator = buildSeparator(sepWidth)
	}

	return model
}

func ttyHeader(icon, status, label string) string {
	// Reserve room for "  <icon> · <status>    " even without a status.
	const labelOffset = 11
	prefix := "  " + icon + status
	return prefix + strings.Repeat(" ", max(0, labelOffset-lipgloss.Width(prefix))) + boldStyle.Render(label)
}

func ttyAccountHeader(icon, status, name, plan, email string) string {
	header := ttyHeader(icon, status, name)
	if plan != "" {
		header += " " + boldDimItalicStyle.Render(plan)
	}
	if email != "" {
		header += " " + brightBlackStyle.Render("\u00b7 "+email)
	}
	return header
}

// buildResultBlock builds the header and window rows for a single quota.Result.
func buildResultBlock(r quota.Result, id provider.ID, nowEpoch int64, singleWeekly *quota.AggregateResult, view *dashboardContext) (string, []TTYWindowRow) {
	displayName := providerDisplayName(id)
	icon := providerIcon(id)
	status := ""
	if id == provider.Codex {
		status = extraCreditsStatus(r.ExtraCredits)
	}
	plan := resultPlanLabel(r, id)

	if !r.IsUsable() {
		header := ttyAccountHeader(boldRedStyle.Render(icon), status, displayName, plan, r.Email)
		header += " " + brightBlackStyle.Render("\u00b7") + " " + boldRedStyle.Render(usageErrorMessage(id, r.Error))
		return header, nil
	}

	minPct := r.MinRemainingPct()
	iconStyle := pctStyle(minPct)
	if r.Status == quota.StatusExhausted {
		iconStyle = redStyle
	}

	header := ttyAccountHeader(iconStyle.Render(icon), status, displayName, plan, r.Email)

	if r.CacheAge > 0 && r.Error != nil {
		header += " " + brightBlackStyle.Render("\u00b7") + " " +
			boldRedStyle.Render(usageErrorMessage(id, r.Error)) + " " +
			dimStyle.Render(fmt.Sprintf("\u2014 using cache from %s ago", fmtDuration(r.CacheAge)))
	}

	isExhausted := r.Status == quota.StatusExhausted
	var barForce lipgloss.Style
	if isExhausted {
		barForce = redStyle
	}

	keys := orderedWindowKeys(r.Windows)
	rows := make([]TTYWindowRow, 0, len(keys))
	currentBucket := ""
	forecast := r.BankedResets.WithWeeklyUsage(r.Windows[quota.Window7Day], nowEpoch)
	for _, winName := range keys {
		bucket := quota.WindowBucket(winName)
		if bucket == "" {
			currentBucket = ""
		} else if bucket != currentBucket {
			rows = append(rows, TTYWindowRow{Label: "       " + boldDimStyle.Render(bucket)})
			currentBucket = bucket
		}

		w := r.Windows[winName]
		periodS := periodSeconds(winName)
		if w.ResetAtUnix <= 0 && periodS > 0 && !isExhausted {
			w.ResetAtUnix = quota.DefaultResetEpoch(periodS, nowEpoch)
		}

		row := TTYWindowRow{Label: windowLabel(string(quota.BaseWindow(winName)))}
		pacePeriod, paceReset, burnPeriod := periodS, w.ResetAtUnix, periodS
		if id == provider.Codex && forecast != nil && (winName == quota.Window5Hour || winName == quota.Window7Day) {
			start, next := forecast.WindowBounds(winName, w, nowEpoch)
			if start <= nowEpoch && next > nowEpoch {
				pacePeriod, paceReset = next-start, next
				burnPeriod = w.ResetAtUnix - start
			}
		}
		if id == provider.Codex && winName == quota.Window7Day {
			var credits *quota.ResetCreditInventorySummary
			if r.BankedResets != nil {
				credits = r.BankedResets.CreditInventory
			}
			var warning string
			var globalAt int64
			if singleWeekly != nil && view != nil {
				total, status := view.creditStatus(nowEpoch)
				warning = status
				globalAt = view.globalAt
				if credits == nil {
					credits = total
				}
			}
			notes := codexAccountNotes(forecast, r.AccountKey, credits, nowEpoch)
			if singleWeekly != nil {
				p := singleWeekly.WeeklyPlan
				if !p.LimitedScope && p.CreditPaceFeasibility != quota.CreditPaceWindowLimited {
					refill, _ := codexWeeklyClock(*singleWeekly, globalAt, nowEpoch)
					waste := codexRefillWaste(*singleWeekly, refill, -1)
					note := codexWeekNote{pace: codexPaceField(p.PaceAdviceAt(nowEpoch))}
					phase := codexPhaseNote(p, nowEpoch, note.pace, waste).render()
					if phase == "" {
						note.gap = waste
					}
					if line := note.render(); line != "" {
						notes = append(notes, line)
					}
					if phase != "" {
						notes = append(notes, phase)
					}
				}
				if warning == "" && p.CreditPaceFeasibility == quota.CreditPaceWindowLimited {
					warning = redStyle.Render("⚠ 5h window limits pace")
				}
			}
			if warning != "" {
				notes = append(notes, warning)
			}
			row.Note = strings.Join(notes, "\n")
		}

		var pace int
		hasPace := false
		if periodS > 0 && w.ResetAtUnix > 0 {
			pace = calcPace(pacePeriod, paceReset, nowEpoch)
			hasPace = true
		}
		if singleWeekly != nil && winName == quota.Window7Day && singleWeekly.WeeklyPlan.DriftPct != nil {
			pace = w.RemainingPct - *singleWeekly.WeeklyPlan.DriftPct
			hasPace = true
		}
		pacePtr := -1
		if hasPace {
			pacePtr = pace
		}
		row.Bar = renderBar(w.RemainingPct, barForce, pacePtr)

		pc := pctStyle(w.RemainingPct)
		if isExhausted {
			pc = dimStyle
		}
		row.Pct = windowPercentage(pc, fmt.Sprintf("%d%%", w.RemainingPct))

		rc := dimStyle
		if w.ResetAtUnix > 0 {
			rc = resetStyle(w.RemainingPct, w.ResetAtUnix, nowEpoch, periodS)
			if isExhausted && w.RemainingPct > 0 {
				rc = dimStyle
			}
		}
		row.Reset = windowReset(rc, w.ResetAtUnix, nowEpoch)
		if id == provider.Codex && winName == quota.Window7Day {
			var globalAt int64
			if view != nil {
				globalAt = view.globalAt
			}
			if globalAt <= nowEpoch && forecast != nil {
				globalAt = forecast.GlobalResetAtUnix
			}
			if globalAt > nowEpoch {
				style := resetStyle(w.RemainingPct, globalAt, nowEpoch, periodS)
				row.Reset = style.Render(codexTTYField(codexGlobalIcon, "~"+fmtDuration(globalAt-nowEpoch)))
			}
		}

		driftIcon := "\U000F04C5"
		if id == provider.Codex || id == provider.ZAI {
			driftIcon = codexDriftIcon
		}
		if hasPace {
			diff := w.RemainingPct - pace
			dc := diffStyle(diff)
			if isExhausted {
				dc = dimStyle
			}
			row.PaceDiff = dc.Render(fmt.Sprintf("%s %+7d", driftIcon, diff))

			burn := ""
			if periodS > 0 && w.ResetAtUnix > 0 {
				if b, ok := w.Burndown(burnPeriod, nowEpoch); ok && (paceReset == w.ResetAtUnix || b < paceReset-nowEpoch) {
					burn = fmtDuration(b)
				}
			}
			if burn != "" {
				row.Burndown = dc.Render(fmt.Sprintf("\U000F0152 %7s", burn))
			} else {
				row.Burndown = dc.Render(fmt.Sprintf("\U000F0152 %7s", "\u2014"))
			}
		} else {
			row.PaceDiff = dimStyle.Render(codexTTYField(driftIcon, "—"))
			row.Burndown = dimStyle.Render(fmt.Sprintf("\U000F0152 %7s", "\u2014"))
		}

		rows = append(rows, row)
	}

	return header, rows
}

func buildSharedBudgetBlock(subscription quota.SharedBudgetReport, nowEpoch int64) (string, []TTYWindowRow) {
	minPct := 100
	blocked := false
	for _, window := range subscription.Windows {
		pct := int(math.Round(window.RemainingPct))
		minPct = min(minPct, pct)
		blocked = blocked || window.RemainingPct == 0
	}
	rows := make([]TTYWindowRow, 0, len(subscription.Windows))
	for _, window := range subscription.Windows {
		rows = append(rows, buildSharedBudgetAllowanceRow(window.Name, window.RemainingPct, window.ResetAtUnix, nowEpoch, blocked))
	}
	iconStyle := pctStyle(minPct)
	if len(rows) == 0 {
		iconStyle = dimStyle
	}
	header := ttyAccountHeader(iconStyle.Render(subscription.Icon), extraCreditsStatus(subscription.ExtraUsage), subscription.ProviderName, subscription.Plan, subscription.Email)
	if len(rows) == 0 {
		header += " " + brightBlackStyle.Render("\u00b7") + " " + dimStyle.Render("allowance unavailable — check account access")
	}
	return header, rows
}

func buildSharedBudgetAllowanceRow(name string, remaining float64, resetAt, nowEpoch int64, blocked bool) TTYWindowRow {
	pct := int(math.Round(remaining))
	percentage := fmt.Sprintf("%d%%", pct)
	if remaining > 0 && remaining < 1 {
		percentage = "<1%"
	}
	barStyle := lipgloss.Style{}
	pctColor := pctStyle(pct)
	periodS := periodSeconds(quota.WindowName(name))
	if name == "1mo" {
		// The billing reset has an exact timestamp, but the start is unavailable.
		periodS = int64(30 * 24 * time.Hour / time.Second)
	}
	resetPct := pct
	if remaining > 0 && resetPct == 0 {
		resetPct = 1
	}
	resetColor := resetStyle(resetPct, resetAt, nowEpoch, periodS)
	if blocked {
		barStyle = redStyle
		pctColor = dimStyle
		if remaining > 0 {
			resetColor = dimStyle
		}
	}
	return TTYWindowRow{
		Label: windowLabel(name),
		Bar:   renderBar(pct, barStyle, -1),
		Pct:   windowPercentage(pctColor, percentage),
		Reset: windowReset(resetColor, resetAt, nowEpoch),
	}
}

func buildSharedBudgetAggregate(subscription quota.SharedBudgetReport, summary app.SharedBudgetAggregateReport, nowEpoch int64) (string, []TTYWindowRow) {
	minPct := 100
	rows := make([]TTYWindowRow, 0, len(summary.Windows))
	for _, window := range summary.Windows {
		minPct = min(minPct, int(math.Round(window.MeanRemainingPct)))
		rows = append(rows, buildSharedBudgetAllowanceRow(string(window.Name), window.MeanRemainingPct, window.NextResetAtUnix, nowEpoch, false))
	}
	label := fmt.Sprintf("%d accounts · mean allowance", summary.AccountCount)
	return ttyAccountHeader(pctStyle(minPct).Render(subscription.Icon), "", subscription.ProviderName, label, ""), rows
}

func windowLabel(name string) string {
	return "       " + strings.Repeat(" ", max(0, 5-visibleWidth(name))) + name + "  "
}

func windowPercentage(style lipgloss.Style, percentage string) string {
	return " " + style.Render(fmt.Sprintf("\U000F0A9F %7s", percentage))
}

func windowReset(style lipgloss.Style, resetAt, now int64) string {
	remaining := "\u2014"
	if resetAt > 0 {
		remaining = fmtDuration(resetAt - now)
	} else {
		style = dimStyle
	}
	return style.Render(resetIcon + fmt.Sprintf(" %7s", remaining))
}

func extraCreditsStatus(credits *quota.ExtraCredits) string {
	if credits == nil {
		return ""
	}
	icon := boldRedStyle.Render("\U000F05E4")
	if credits.Enabled {
		icon = redStyle.Render("\U000F0FAF")
		if credits.Available != nil && *credits.Available {
			icon = greenStyle.Render("\U000F13D1")
		}
	}
	return " " + brightBlackStyle.Render("\u00b7") + " " + icon
}

// buildAggHeader builds the aggregate header line.
func buildAggHeader(agg *app.AggregateReport) string {
	minPct := 100
	for _, a := range agg.Windows {
		if a.RemainingPct < minPct {
			minPct = a.RemainingPct
		}
	}
	iconStyle := pctStyle(minPct)
	label := aggregateHeaderLabel(agg, agg.ProviderID == provider.Codex || agg.ProviderID == provider.ZAI)
	if label == "" {
		label = "\u0192(n)"
	}
	return ttyHeader(iconStyle.Render(providerIcon(agg.ProviderID)), "", providerDisplayName(agg.ProviderID)) +
		" " + boldDimItalicStyle.Render(label)
}

func buildProxyEligibilityHeader(id provider.ID, eligibility *app.ProxyEligibilityReport) string {
	return buildProxyHeader(id, "Proxy", eligibility, false)
}

func buildProxyPoolHeader(id provider.ID, pool *app.ProxyPoolReport) string {
	return buildProxyHeader(id, pool.Name, &pool.ProxyEligibilityReport, id == provider.Codex || id == provider.ZAI)
}

func buildProxyHeader(id provider.ID, label string, eligibility *app.ProxyEligibilityReport, compact bool) string {
	iconStyle := boldStyle
	if eligibility.Aggregate != nil {
		minPct := 100
		for _, window := range eligibility.Aggregate.Windows {
			if window.RemainingPct < minPct {
				minPct = window.RemainingPct
			}
		}
		iconStyle = pctStyle(minPct)
	}
	header := ttyHeader(iconStyle.Render(providerIcon(id)), "", label)
	if eligibility.Aggregate != nil {
		if summary := aggregateHeaderLabel(eligibility.Aggregate, compact); summary != "" {
			header += " " + boldDimItalicStyle.Render(summary)
		}
	}
	return header
}

func aggregateHeaderLabel(agg *app.AggregateReport, compact bool) string {
	if compact && agg.Summary.TotalMulti > 0 {
		return fmt.Sprintf("%dx", agg.Summary.TotalMulti)
	}
	return agg.Summary.Label
}

// buildAggRows builds window rows for aggregate data.
func buildAggRows(windows map[quota.WindowName]quota.AggregateResult, nowEpoch int64, view *dashboardContext) []TTYWindowRow {
	orderedKeys := orderedAggWindowKeys(windows)
	rows := make([]TTYWindowRow, 0, len(orderedKeys))
	currentBucket := ""
	for _, winName := range orderedKeys {
		bucket := quota.WindowBucket(winName)
		if bucket == "" {
			currentBucket = ""
		} else if bucket != currentBucket {
			rows = append(rows, TTYWindowRow{Label: "       " + boldDimStyle.Render(bucket)})
			currentBucket = bucket
		}

		a := windows[winName]
		if view != nil && (winName == quota.Window7Day || view.shortWindow && winName == quota.Window5Hour) {
			rows = append(rows, buildDashboardAggregate(winName, a, nowEpoch, *view))
			continue
		}
		globalReset := ""
		if forecast := a.AnnouncedResetForecast; a.WeeklyPlan == nil && forecast != nil && a.AnnouncedResetAtUnix > nowEpoch {
			deadline := a.AnnouncedResetAtUnix - nowEpoch
			globalReset = "global reset in ~" + fmtDuration(deadline)
			a.GapStartS, a.GapDurationS = forecast.GapStartS, forecast.GapDurationS
			a.GaugePos, a.GaugeOverride = forecast.GaugePos, forecast.GaugeOverride
			a.WastedPct, a.WasteDeadlineS = forecast.RemainingAtResetPct, deadline
			a.PaceAdvice, a.PaceTargetPct = forecast.PaceAdvice, forecast.PaceTargetPct
			a.RemainingAtNextResetPct = &forecast.RemainingAtResetPct
		}
		row := TTYWindowRow{Label: fmt.Sprintf("       %5s  ", quota.BaseWindow(winName))}

		var barForce lipgloss.Style
		if a.RemainingPct <= 0 {
			barForce = redStyle
		}
		row.Bar = renderBar(a.RemainingPct, barForce, a.ExpectedPct)

		pc := pctStyle(a.RemainingPct)
		if a.RemainingPct <= 0 {
			pc = dimStyle
		}
		row.Pct = windowPercentage(pc, fmt.Sprintf("%d%%", a.RemainingPct))

		// Sustainability gauge (replaces reset time slot). GaugeOverride only
		// controls the warning glyph; GaugePos still selects the natural gauge
		// styling and downstream overburn/on-pace/underburn layout.
		isDim := a.RemainingPct <= 0
		sc := gaugeStyle(a.GaugePos)
		if isDim {
			sc = dimStyle
		}
		gaugeIcon := "\U000F029A"
		if a.GaugeOverride == "imminent_block" && !isDim {
			gaugeIcon = "\U0000F071"
			sc = boldRedStyle
		}
		gauge := renderSustainGauge(a.GaugePos, isDim)
		if !isDim && a.PaceDiff <= -15 {
			gauge = renderSustainGaugeWithStyle(a.GaugePos, isDim, sc, true)
		}
		row.Reset = sc.Render(gaugeIcon) + " " + gauge

		gc := gaugeStyle(a.GaugePos)
		if a.RemainingPct <= 0 {
			gc = dimStyle
		}
		switch {
		case a.GaugePos >= 0 && a.GaugePos < 3:
			gapDuration := "—"
			gapStart := "—"
			if a.GapStartS > 0 || a.GapDurationS > 0 {
				gapDuration = fmtDuration(a.GapDurationS)
				gapStart = fmtDuration(a.GapStartS)
			}
			row.PaceDiff = gc.Render(fmt.Sprintf("\uEE8E %7s", gapDuration))
			row.Burndown = gc.Render(fmt.Sprintf("\U000F0152 %7s", gapStart))
		case a.GaugePos >= 4:
			row.PaceDiff = gc.Render(fmt.Sprintf("\uEFC7 %7s", fmt.Sprintf("%d%%", a.WastedPct)))
			if a.WasteDeadlineS > 0 {
				row.Burndown = gc.Render(fmt.Sprintf("\U000F1557 %7s", fmtDuration(a.WasteDeadlineS)))
			} else {
				row.Burndown = gc.Render(fmt.Sprintf("\U000F1557 %7s", "\u2014"))
			}
		default:
			row.PaceDiff = gc.Render(fmt.Sprintf("\U000F012C %7s", "\u2014"))
			row.Burndown = gc.Render(fmt.Sprintf("\U000F0152 %7s", "\u2014"))
		}
		var note string
		if globalReset != "" && a.PaceAdvice != "" {
			note = resetPaceNote(a, globalReset, globalReset)
		} else if a.ScheduledResetCount > 0 || a.NextRefillAtUnix > nowEpoch {
			nextRefill := a.NextRefillAtUnix
			if nextRefill == 0 {
				nextRefill = a.NextScheduledResetAtUnix
			}
			next := fmtDuration(nextRefill - nowEpoch)
			if a.PaceAdvice != "" {
				note = resetPaceNote(a, "refill in "+next, "next in "+next)
			} else if a.ScheduledResetCount > 0 {
				resetLabel := "scheduled reset"
				if a.ScheduledResetCount > 1 {
					resetLabel += "s"
				}
				note = fmt.Sprintf("Forecast includes %d %s · next in %s", a.ScheduledResetCount, resetLabel, fmtDuration(a.NextScheduledResetAtUnix-nowEpoch))
				if a.GapDurationS == 0 && a.GaugePos >= 3 {
					note += " · no gap projected"
				}
			}
		}
		if a.LegacyResetForecast && note != "" {
			note = "Earlier schedule estimate · " + note
		}
		row.Note = dimStyle.Render(note)

		rows = append(rows, row)
	}
	return rows
}

// WeeklyPlanSummary renders the published pace and its consequences at the report time.
func WeeklyPlanSummary(plan *quota.WeeklyPlan, now int64) string {
	duration := func(at time.Time) string { return fmtDuration(max(0, at.Unix()-now)) }
	event := "free weekly refill in " + duration(plan.Until)
	switch plan.Event {
	case "global_weekly":
		event = "announced global weekly reset in ~" + duration(plan.Until)
	case "credit_expiry":
		event = "credit expiry in " + duration(plan.Until)
	}
	if plan.LimitedScope {
		note := "Pool demand unknown · " + event
		if !plan.PinnedCreditAt.IsZero() {
			note += "\nPinned credit in " + duration(plan.PinnedCreditAt)
		}
		if !plan.CreditAt.IsZero() {
			note += "\nPortfolio projects a conditional credit for this pool in " + duration(plan.CreditAt)
		}
		return note
	}
	preCredit := plan.PreCreditPace(now)
	var action string
	switch plan.Advice {
	case quota.PaceSlowDown:
		action = "Slow down"
	case quota.PaceBurnHarder:
		action = "Burn harder"
	case quota.PaceKeep:
		action = "Keep pace"
	case quota.PaceNeedsRefill:
		action = "Refill needed"
	default:
		if plan.CreditPaceFeasibility == quota.CreditPaceWindowLimited {
			break
		}
		if len(plan.PaceTargets) == 0 && preCredit == nil {
			action = "Insufficient burn history · " + event
			if !plan.PinnedCreditAt.IsZero() {
				return action + "\nPinned credit in " + duration(plan.PinnedCreditAt)
			}
			return action
		}
		action = "Target"
	}
	if plan.TargetPct == nil && len(plan.PaceTargets) > 0 {
		rate := fmt.Sprintf("%.3g weighted points/hour", plan.PaceTargets[0].Rate*time.Hour.Seconds())
		if action == "Target" {
			action += " " + rate
		} else {
			action += " at " + rate
		}
	}
	if plan.TargetPct != nil && *plan.TargetPct != 100 {
		action += fmt.Sprintf(" to %d%% of current burn", *plan.TargetPct)
	}
	lines := []string{action + " until " + event}
	if plan.CreditPaceFeasibility == quota.CreditPaceWindowLimited {
		lines[0] = "No feasible pace for this credit deadline · short quota window · " + event
	}
	demand := "At current burn"
	if plan.CreditPaceFeasibility == quota.CreditPaceWindowLimited && !plan.RateKnown {
		demand = "With current evidence"
	}
	if len(plan.PaceTargets) > 0 {
		demand = "At forecast demand"
	}
	if len(plan.PaceTargets) > 1 && preCredit == nil {
		lines[0] = action + " for " + duration(plan.PaceTargets[0].Until)
		for i, target := range plan.PaceTargets[1:] {
			end := " for " + fmtDuration(int64(target.Until.Sub(target.From)/time.Second))
			if i+2 == len(plan.PaceTargets) {
				end = " until " + event
			}
			lines = append(lines, "Then run at "+weeklyTargetRate(target)+end)
		}
	}
	if !plan.PinnedCreditAt.IsZero() {
		lines[0] += " on free quota"
		lines = append(lines, "Pinned credit in "+duration(plan.PinnedCreditAt))
	}
	if !plan.HintUntil.IsZero() && plan.HintUntil.Unix() > now {
		demand = "At forecast demand"
		boundary := "refill"
		if plan.Event == "credit_expiry" {
			boundary = "expiry"
		}
		lines = append(lines, fmt.Sprintf("Expected workload for %s · about %.0f%% left at %s",
			duration(plan.HintUntil), plan.RemainingAtRefill, boundary))
		if !plan.SustainedGapAt.IsZero() && !plan.SustainedGapAt.Equal(plan.FreeGapAt) {
			lines = append(lines, "If current burn continues, a gap starts in "+duration(plan.SustainedGapAt))
		}
	}
	if plan.WorkloadUntil.Unix() > now {
		lines = append(lines, "Local workload forecast for "+duration(plan.WorkloadUntil))
		demand = "At forecast demand"
	}
	if plan.CreditPaceFeasibility == quota.CreditPaceUnverified {
		lines = append(lines, "Pace required to meet credit deadline · feasibility unverified")
	}
	if preCredit != nil {
		lines[0] = "Run at " + weeklyTargetRate(*preCredit) + " until the planned credit in " + duration(plan.CreditAt)
		if preCredit.Until.Before(plan.CreditAt) {
			lines[0] = "Run at " + weeklyTargetRate(*preCredit) + " for " + duration(preCredit.Until) + " · planned credit in " + duration(plan.CreditAt)
		}
		if !plan.FreeGapAt.IsZero() {
			lines = append(lines, demand+", quota runs out in "+duration(plan.FreeGapAt))
		}
	} else if !plan.CreditAt.IsZero() {
		lines = append(lines, demand+", a credit would be needed in "+duration(plan.CreditAt))
	} else if !plan.FreeGapAt.IsZero() && plan.FreeGapDuration > 0 {
		if !plan.PinnedCreditAt.IsZero() {
			demand += " on free quota"
		}
		lines = append(lines, demand+", a gap of "+fmtDuration(int64(plan.FreeGapDuration/time.Second))+
			" starts in "+duration(plan.FreeGapAt))
	}
	if plan.Shortfall > 0 {
		deadline := "by expiry"
		if !plan.ShortfallBy.IsZero() && !plan.ShortfallBy.Equal(plan.Until) {
			deadline = "across credit deadlines through " + duration(plan.ShortfallBy)
		}
		lines = append(lines, fmt.Sprintf("%s, %.1f weighted quota points short %s", demand, plan.Shortfall, deadline))
	}
	for _, target := range plan.CreditPaceTargets {
		if target.From.Before(plan.CreditAt) {
			if target.From.Unix() > now {
				lines = append(lines, fmt.Sprintf("Before the credit, run at %s from %s", weeklyTargetRate(target), duration(target.From)))
			}
			if !target.Until.After(plan.CreditAt) {
				continue
			}
			target.From = plan.CreditAt
		}
		lines = append(lines, fmt.Sprintf("If the credit is used, run at %s from %s for %s", weeklyTargetRate(target), duration(target.From), fmtDuration(int64(target.Until.Sub(target.From)/time.Second))))
	}
	if phase := plan.NextPace; phase != nil && phase.From.Unix() > now && phase.Until.After(phase.From) {
		lines = append(lines, fmt.Sprintf("In %s, run at %d%% of current burn for %s",
			duration(phase.From), phase.Percent, fmtDuration(int64(phase.Until.Sub(phase.From)/time.Second))))
	}
	return strings.Join(lines, "\n")
}

func weeklyTargetRate(target quota.WeeklyPaceTarget) string {
	if target.Percent != nil {
		return fmt.Sprintf("%d%% of current burn", *target.Percent)
	}
	return fmt.Sprintf("%.3g weighted points/hour", target.Rate*time.Hour.Seconds())
}

func resetPaceNote(a quota.AggregateResult, deadline, neededDeadline string) string {
	var pace string
	switch a.PaceAdvice {
	case quota.PaceBurnHarder:
		pace = "Burn harder"
	case quota.PaceSlowDown:
		pace = "Slow down"
	case quota.PaceNeedsRefill:
		if neededDeadline == "" {
			return "Refill needed"
		}
		return "Refill needed · " + neededDeadline
	default:
		pace = "Keep pace"
	}
	if a.PaceTargetPct != nil {
		pace += fmt.Sprintf(" to %d%% of current burn", *a.PaceTargetPct)
	}
	note := pace
	if deadline != "" {
		note += " until " + deadline
	}
	if a.RemainingAtNextResetPct != nil && *a.RemainingAtNextResetPct > 0 {
		note += fmt.Sprintf(" · %d%% otherwise unused", *a.RemainingAtNextResetPct)
	}
	return note
}

// buildSeparator returns a thick em-dash separator line.
func buildSeparator(width int) string {
	return dimStyle.Render(strings.Repeat("\u2014", width))
}

// buildThinSeparator returns a thin separator line indented by 2 spaces.
func buildThinSeparator(width int) string {
	return "  " + dimStyle.Render(strings.Repeat("-", max(0, width-2)))
}

// measuredSepWidth returns the widest visible line across all sections.
func measuredSepWidth(model TTYModel) int {
	maxW := 0
	for _, sec := range model.Sections {
		if w := visibleWidth(sec.Header); w > maxW {
			maxW = w
		}
		for _, row := range sec.WindowRows {
			if w := rowVisibleWidth(row); w > maxW {
				maxW = w
			}
		}
		if w := visibleWidth(sec.AggHeader); w > maxW {
			maxW = w
		}
		for _, row := range sec.AggRows {
			if w := rowVisibleWidth(row); w > maxW {
				maxW = w
			}
		}
		if w := visibleWidth(sec.ProxyHeader); w > maxW {
			maxW = w
		}
		for _, row := range sec.ProxyRows {
			if w := rowVisibleWidth(row); w > maxW {
				maxW = w
			}
		}
		for _, pool := range sec.ProxyPools {
			if w := visibleWidth(pool.Header); w > maxW {
				maxW = w
			}
			for _, row := range pool.Rows {
				if w := rowVisibleWidth(row); w > maxW {
					maxW = w
				}
			}
		}
	}
	return maxW
}

// rowVisibleWidth returns the visible character width of a rendered window row.
// Mirrors the concatenation in writeWindowRow.
func rowVisibleWidth(row TTYWindowRow) int {
	if row.Bar == "" && row.Pct == "" && row.Reset == "" && row.PaceDiff == "" && row.Burndown == "" {
		return visibleWidth(row.Label)
	}
	width := visibleWidth(row.Label) + visibleWidth(row.Bar) +
		2 + visibleWidth(row.Pct) +
		2 + visibleWidth(row.Reset)
	if row.PaceDiff != "" || row.Burndown != "" {
		width += 2 + visibleWidth(row.PaceDiff) + 2 + visibleWidth(row.Burndown)
	}
	if row.Note != "" {
		for line := range strings.SplitSeq(row.Note, "\n") {
			width = max(width, visibleWidth(windowNoteIndent+line))
		}
	}
	return width
}

// visibleWidth returns terminal-cell width after ANSI styling is removed.
func visibleWidth(s string) int {
	return lipgloss.Width(s)
}

// headerVisibleWidth calculates the visible character width of a header line.
func headerVisibleWidth(r quota.Result, id provider.ID) int {
	// "  <icon>  <7-char name>" = 2 + icon(1) + 2 + len(displayName padded to 7) = 12 base
	w := 12
	if label := resultPlanLabel(r, id); label != "" {
		w += 1 + lipgloss.Width(label)
	}
	if r.Email != "" {
		w += 3 + lipgloss.Width(r.Email) // " · <email>"
	}
	return w
}

func resultPlanLabel(r quota.Result, id provider.ID) string {
	label := r.Plan
	if label == "" {
		label = r.Tier
	}
	if label == "" || label == "null" {
		return ""
	}
	label = provider.PlanDisplayLabel(id, label)
	m := quota.ExtractMultiplier(r.RateLimitTier)
	if id == provider.Codex {
		m, _ = provider.CodexUsageMultiplier(r.Plan, r.RateLimitTier)
	}
	if m > 1 {
		label += fmt.Sprintf(" %dx", m)
	}
	return label
}

// providerDisplayName returns the capitalised display name for a provider ID.
func providerDisplayName(id provider.ID) string {
	if id == provider.ZAI {
		return "Z.ai"
	}
	name := string(id)
	if len(name) == 0 {
		return ""
	}
	r, size := utf8.DecodeRuneInString(name)
	return string(unicode.ToUpper(r)) + name[size:]
}

// providerIcon returns the icon for a provider ID, defaulting to a bullet.
func providerIcon(id provider.ID) string {
	if icon, ok := icons[id]; ok {
		return icon
	}
	return "\u25CF" // ●
}

// orderedWindowKeys returns window names in canonical display order, filtered
// to only those present in the given map.
func orderedWindowKeys(windows map[quota.WindowName]quota.Window) []quota.WindowName {
	keys := make([]quota.WindowName, 0, len(windows))
	for k := range windows {
		keys = append(keys, k)
	}
	return quota.OrderedWindowNames(keys)
}

func orderedAggWindowKeys(windows map[quota.WindowName]quota.AggregateResult) []quota.WindowName {
	keys := make([]quota.WindowName, 0, len(windows))
	for k := range windows {
		keys = append(keys, k)
	}
	return quota.OrderedWindowNames(keys)
}
