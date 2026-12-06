package output

import (
	"strings"
	"time"

	"github.com/jacobcxdev/cq/internal/app"
	"github.com/jacobcxdev/cq/internal/provider/zai"
	"github.com/jacobcxdev/cq/internal/quota"
)

func appendZAIPeakClock(header string, now time.Time, holdEnabled bool) string {
	peak, next := zai.CodingPeakAt(now)
	icon, style := "󰡳", greenStyle
	if peak {
		icon, style = "󰡴", redStyle
		if holdEnabled {
			style = boldRedStyle
		}
	} else if next.Sub(now) <= time.Hour {
		style = yellowStyle
	}
	const clockColumn = 70
	return header + strings.Repeat(" ", max(2, clockColumn-visibleWidth(header))) +
		style.Render(codexTTYField(icon, fmtDuration(next.Unix()-now.Unix())))
}

func addZAIResetNotes(rows []TTYWindowRow, windows map[quota.WindowName]app.ZAIResetWindowReport, now int64) {
	for i := range rows {
		name := quota.WindowName(strings.TrimSpace(rows[i].Label))
		if reset, ok := windows[name]; ok && rows[i].Bar != "" {
			rows[i].Note = zaiResetNote(reset, now)
		}
	}
}

func zaiResetNote(reset app.ZAIResetWindowReport, now int64) string {
	var note codexWeekNote
	if reset.Count != nil && *reset.Count > 0 {
		note.pace = codexCreditField(*reset.Count)
	}
	if at := reset.NextExpiry; at != nil && at.Unix() > now {
		note.runout = codexDeadlineStyle(at.Unix(), now).Render(codexClockField(codexExpiryIcon, at.Unix(), now))
	}
	if pct := reset.RecommendedPacePct; pct != nil {
		advice := quota.PaceKeep
		switch {
		case *pct < 100:
			advice = quota.PaceSlowDown
		case *pct > 100:
			advice = quota.PaceBurnHarder
		}
		note.gap = codexPaceField(advice, pct)
	}
	adaptive, pin := reset.PlannedAt, reset.PinnedAt
	if pin != nil && (adaptive == nil || !adaptive.Before(*pin)) {
		note.reset = codexDeadlineStyle(pin.Unix(), now).Render(codexClockField(codexPinnedIcon, pin.Unix(), now))
	} else if adaptive != nil {
		note.reset = codexDeadlineStyle(adaptive.Unix(), now).Render(codexTTYField(codexScheduledIcon, "~"+fmtDuration(adaptive.Unix()-now)))
		if pin != nil {
			pinned := codexWeekNote{reset: codexDeadlineStyle(pin.Unix(), now).Render(codexClockField(codexPinnedIcon, pin.Unix(), now))}
			return note.render() + "\n" + pinned.render()
		}
	}
	return note.render()
}

func zaiResetAggregate(pr app.ProviderReport, now time.Time) map[quota.WindowName]app.ZAIResetWindowReport {
	if len(pr.ZAIResetAccounts) == 0 {
		return nil
	}
	summary := make(map[quota.WindowName]app.ZAIResetWindowReport, 2)
	for _, name := range []quota.WindowName{quota.Window5Hour, quota.Window7Day} {
		var combined app.ZAIResetWindowReport
		var total int
		complete := true
		for _, account := range pr.Results {
			if _, ok := account.Windows[name]; !account.IsUsable() || !ok {
				continue
			}
			reset := pr.ZAIResetAccounts[account.AccountID][name]
			if reset.Count == nil {
				complete = false
			} else {
				total += *reset.Count
			}
			combined.NextExpiry = earlierZAIClock(combined.NextExpiry, reset.NextExpiry)
			combined.PlannedAt = earlierZAIClock(combined.PlannedAt, reset.PlannedAt)
			combined.PinnedAt = earlierZAIClock(combined.PinnedAt, reset.PinnedAt)
		}
		if complete {
			combined.Count = &total
		}
		if combined.NextExpiry != nil && combined.NextExpiry.Sub(now) > 24*time.Hour {
			combined.NextExpiry = nil
		}
		summary[name] = combined
	}
	return summary
}

func earlierZAIClock(a, b *time.Time) *time.Time {
	if a == nil || b != nil && b.Before(*a) {
		return b
	}
	return a
}
