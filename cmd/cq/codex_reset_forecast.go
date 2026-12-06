package main

import (
	"context"
	"slices"
	"time"

	codex "github.com/jacobcxdev/cq/internal/provider/codex"
	"github.com/jacobcxdev/cq/internal/proxy"
	"github.com/jacobcxdev/cq/internal/quota"
)

func loadCodexResetForecast(ctx context.Context, now, announced time.Time) map[string]quota.BankedResetForecast {
	deps, err := localCodexResetScheduleDependencies()
	if err != nil {
		return nil
	}
	return codexResetForecastFrom(ctx, now, announced, reportResetSchedule(deps), deps.ExecutorStatus)
}

func codexResetForecastFrom(
	ctx context.Context,
	now, announced time.Time,
	store *codex.ResetAutomationStore,
	executorStatus func(context.Context) proxy.CodexResetSchedulerStatus,
) map[string]quota.BankedResetForecast {
	state, err := store.Load()
	if err != nil {
		return nil
	}
	if state.SharedPlan != nil && announced.IsZero() {
		announced = state.AnnouncedResetAt
	}
	state = state.WithAnnouncedReset(now, announced)

	forecasts := make(map[string]quota.BankedResetForecast)
	if state.DemandHint.Active(now) {
		for key := range state.DemandHint.AccountRates {
			forecasts[key] = quota.BankedResetForecast{DemandHint: state.DemandHint}
		}
	}
	unresolved := make(map[codex.AccountKey]bool)
	for _, entry := range state.Entries {
		if entry.Claimed() ||
			(entry.State == codex.ResetAutomationBlocked && entry.LastError == "consume_indeterminate") {
			unresolved[entry.AccountKey] = true
		}
		if entry.State != codex.ResetAutomationCompleted || entry.Outcome != codex.ConsumeReset ||
			entry.UpdatedAt.IsZero() || entry.UpdatedAt.After(now) {
			continue
		}
		key := string(entry.AccountKey)
		forecast := forecasts[key]
		if redeemedAt := entry.UpdatedAt.Unix(); redeemedAt > forecast.LastRedeemedAtUnix {
			forecast.LastRedeemedAtUnix = redeemedAt
			forecasts[key] = forecast
		}
	}

	if !state.Enabled {
		if preview := sharedResetPreview(state, now, announced); preview != nil {
			for _, key := range preview.Accounts {
				forecast := forecasts[key]
				forecast.WeeklyPlan = preview
				forecast.SharedWeeklyPlan = true
				forecasts[key] = forecast
			}
		}
		return forecasts
	}
	adaptiveReady := state.FreshAdaptivePlan(now)
	upcoming := make(map[string][]int64)
	pinned := make(map[string]int64)
	expiries := make(map[string]time.Time)
	for _, entry := range state.Entries {
		if entry.State != codex.ResetAutomationPending || entry.At == nil || entry.At.Before(now) ||
			unresolved[entry.AccountKey] ||
			(state.Mode == codex.ResetAutomationAdaptive && !entry.Pinned && !adaptiveReady) {
			continue
		}
		if (entry.ExpiresAt != nil && !entry.At.Before(*entry.ExpiresAt)) ||
			(entry.NextAttemptAt != nil && entry.NextAttemptAt.After(*entry.At)) {
			continue
		}
		key := string(entry.AccountKey)
		upcoming[key] = append(upcoming[key], entry.At.Unix())
		if entry.Pinned && (pinned[key] == 0 || entry.At.Unix() < pinned[key]) {
			pinned[key] = entry.At.Unix()
		}
		if expiry := expiries[key]; entry.ExpiresAt != nil && (expiry.IsZero() || entry.ExpiresAt.Before(expiry)) {
			expiries[key] = *entry.ExpiresAt
		}
	}

	plan := sharedReportRevision(state.FreshWeeklyPlan(now, announced), state.SharedPlan)
	if len(upcoming) == 0 && plan == nil {
		return forecasts
	}
	status := executorStatus(ctx)
	if !status.Running || status.State != "running" || status.LastError != "" {
		return forecasts
	}
	if plan != nil {
		for _, key := range plan.Accounts {
			forecast := forecasts[key]
			forecast.WeeklyPlan = plan
			forecast.SharedWeeklyPlan = state.SharedPlan != nil
			forecasts[key] = forecast
		}
	}
	for key, scheduled := range upcoming {
		slices.Sort(scheduled)
		forecast := forecasts[key]
		forecast.ScheduledAtUnix = slices.Compact(scheduled)
		forecast.NextResetPinned = pinned[key] == scheduled[0]
		if expiry := expiries[key]; !expiry.IsZero() {
			forecast.CreditInventory = &quota.ResetCreditInventorySummary{NextExpiry: expiry}
		}
		forecasts[key] = forecast
	}
	return forecasts
}

// A mirror has its own local transaction counter. Report the coordinator's
// revision only after the existing mirror freshness guards have passed.
func sharedReportRevision(plan *quota.WeeklyPlan, shared *quota.SharedResetPlanStatus) *quota.WeeklyPlan {
	if plan == nil || shared == nil {
		return plan
	}
	view := *plan
	view.Revision = shared.Revision
	return &view
}

func sharedResetPreview(state codex.ResetAutomationState, now, announced time.Time) *quota.WeeklyPlan {
	shared, plan := state.SharedPlan, state.WeeklyPlan
	if shared == nil || !shared.Preview || shared.At(now).State != "current" || plan == nil ||
		plan.Revision != state.Revision || !plan.AsOf.Equal(shared.AsOf) || !plan.Until.After(now) ||
		!plan.GlobalResetAt.Equal(announced) {
		return nil
	}
	// Previews can show pace but carry no queued credit or routing authority.
	view := *plan
	view.CreditAt, view.CreditExpiry, view.PinnedCreditAt = time.Time{}, time.Time{}, time.Time{}
	view.CreditID, view.CreditAccount, view.PinnedCreditID, view.PinnedCreditAccount = "", "", "", ""
	view.PriorityAccount, view.RoutePriorities = "", nil
	view.PriorityUntil, view.PriorityResetAt = time.Time{}, time.Time{}
	view.CreditPaceTargets, view.NextPace = nil, nil
	return sharedReportRevision(&view, shared)
}

func reportResetSchedule(deps codexResetsDependencies) *codex.ResetAutomationStore {
	if deps.SharedMode && deps.ReportSchedule != nil {
		return deps.ReportSchedule
	}
	return deps.App.Schedule
}
