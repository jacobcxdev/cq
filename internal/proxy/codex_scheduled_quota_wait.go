package proxy

import (
	"context"
	"time"

	codex "github.com/jacobcxdev/cq/internal/provider/codex"
	"github.com/jacobcxdev/cq/internal/quota"
)

const (
	codexScheduledQuotaMaxHold     = 20 * time.Minute
	codexScheduledQuotaGrace       = 2 * time.Minute
	codexScheduledQuotaPoll        = 2 * time.Second
	codexScheduledQuotaReplanGrace = 50 * time.Second
)

// awaitScheduledQuota waits for the existing worker. It never claims a credit
// or alters the schedule, and requires fresh weekly quota before retrying.
func (s *CodexResetScheduler) awaitScheduledQuota(ctx context.Context, ledger *CodexCapacityLedger, accounts []codex.AccountKey, keepAlive func() error) bool {
	if s == nil || ledger == nil || len(accounts) == 0 || ctx.Err() != nil {
		return false
	}
	now := s.now()
	deadline := now.Add(codexScheduledQuotaMaxHold)
	if clientDeadline, ok := ctx.Deadline(); ok && clientDeadline.Before(deadline) {
		deadline = clientDeadline
	}
	waiting, shared := s.scheduledWeeklyBaselines(ledger, accounts, now, deadline)
	if len(waiting) == 0 {
		return false
	}
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	emitCodexTrace(ctx, CodexTraceEvent{Phase: "failover", Outcome: "waiting", Reason: "scheduled_quota_refill"})
	ticker := time.NewTicker(codexScheduledQuotaPoll)
	defer ticker.Stop()
	nextPing := now.Add(codexWSIdleKeepAliveInterval)
	start := now
	for {
		select {
		case <-ctx.Done():
			return false
		case <-ticker.C:
		}
		now = s.now()
		if ledger.observedScheduledWeeklyRefill(waiting, now) {
			return ctx.Err() == nil
		}
		state, ok := s.refillSchedule()
		if !ok {
			return false
		}
		pending := false
		for key := range waiting {
			if !scheduledCodexRefillDeadline(state, key, now, deadline, start).IsZero() {
				pending = true
				break
			}
		}
		if pending {
			shared = state.SharedPlan
		} else if !sharedRefillWaitRenewing(shared, state, now) {
			return false
		}
		if keepAlive != nil && !now.Before(nextPing) {
			if err := keepAlive(); err != nil {
				return false
			}
			nextPing = now.Add(codexWSIdleKeepAliveInterval)
		}
	}
}

func (s *CodexResetScheduler) scheduledWeeklyBaselines(ledger *CodexCapacityLedger, accounts []codex.AccountKey, now, deadline time.Time) (map[codex.AccountKey]codexWindowFact, *quota.SharedResetPlanStatus) {
	if s == nil || ledger == nil || len(accounts) == 0 {
		return nil, nil
	}
	state, ok := s.refillSchedule()
	if !ok {
		return nil, nil
	}
	waiting := make(map[codex.AccountKey]codexWindowFact)
	for _, key := range accounts {
		weekly, known := ledger.freshIncludedWeekly(key, now)
		if known && windowRemaining(weekly.window) == 0 &&
			!scheduledCodexRefillDeadline(state, key, now, deadline, time.Time{}).IsZero() {
			waiting[key] = weekly
		}
	}
	return waiting, state.SharedPlan
}

func (l *CodexCapacityLedger) observedScheduledWeeklyRefill(before map[codex.AccountKey]codexWindowFact, now time.Time) bool {
	for account, prior := range before {
		weekly, observed := l.freshIncludedWeekly(account, now)
		if observed && windowRemaining(weekly.window) > 0 && weekly.fact.ObservedAt.After(prior.fact.ObservedAt) &&
			weekly.window.ResetAtUnix > prior.window.ResetAtUnix && l.IncludedCapacity(account, CapacityBucketBase).State == CapacityPositive {
			return true
		}
	}
	return false
}

func (l *CodexCapacityLedger) freshIncludedWeekly(account codex.AccountKey, now time.Time) (codexWindowFact, bool) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	weekly, ok := l.includedWindows[account][quota.Window7Day]
	return weekly, ok && !weekly.fact.ObservedAt.After(now) &&
		now.Sub(weekly.fact.ObservedAt) < l.maxAge && weekly.window.ResetAtUnix > now.Unix()
}

func (s *CodexResetScheduler) refillSchedule() (codex.ResetAutomationState, bool) {
	status := s.Status()
	now := s.now()
	active := status.Running && status.LastError == "" || status.State == "executor_busy" && !status.CheckedAt.After(now) &&
		now.Sub(status.CheckedAt) < CodexResetSchedulerHeartbeatMaxAge
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.refillWaitState, active && !s.stopped
}

func scheduledCodexRefillDeadline(state codex.ResetAutomationState, account codex.AccountKey, now, limit, waitingSince time.Time) time.Time {
	if !state.Enabled || state.Mode != codex.ResetAutomationFixed && state.Mode != codex.ResetAutomationAdaptive {
		return time.Time{}
	}
	if shared := state.SharedPlan; shared != nil && (shared.Shadow || shared.Preview || shared.At(now).State != "current" || !state.PlanValid) {
		return time.Time{}
	}
	for _, entry := range state.Entries {
		if entry.AccountKey != account || entry.CreditID == "" {
			continue
		}
		if !waitingSince.IsZero() && entry.State == codex.ResetAutomationCompleted &&
			(entry.Outcome == codex.ConsumeReset || entry.Outcome == codex.ConsumeAlreadyRedeemed) &&
			!entry.UpdatedAt.Before(waitingSince) && !entry.UpdatedAt.After(now) &&
			now.Before(entry.UpdatedAt.Add(codexScheduledQuotaGrace)) {
			return entry.UpdatedAt.Add(codexScheduledQuotaGrace)
		}
		if entry.At == nil || entry.At.IsZero() || entry.LastError == "announced_reset" {
			continue
		}
		if entry.State == codex.ResetAutomationPending {
			if entry.LastError != "" ||
				(state.Mode == codex.ResetAutomationAdaptive && !entry.Pinned && !codexAdaptiveRefillWaitCurrent(state, now)) ||
				(entry.ExpiresAt != nil && (!entry.ExpiresAt.After(now) || !entry.At.Before(*entry.ExpiresAt))) ||
				quota.KeepCreditForAnnouncedReset(now, state.AnnouncedResetAt, entry.ExpiresAt) {
				continue
			}
		} else if !entry.Claimed() {
			continue
		}
		at := *entry.At
		if entry.NextAttemptAt != nil && entry.NextAttemptAt.After(at) {
			at = *entry.NextAttemptAt
		} else if entry.Claimed() && entry.UpdatedAt.After(at) {
			at = entry.UpdatedAt
		}
		if at.Before(limit) && now.Before(at.Add(codexScheduledQuotaGrace)) {
			return at.Add(codexScheduledQuotaGrace)
		}
		if state.Mode == codex.ResetAutomationAdaptive && state.SharedPlan == nil && state.WeeklyPlan != nil && state.NextReplanAt != nil &&
			entry.State == codex.ResetAutomationPending && !entry.Pinned && entry.NextAttemptAt == nil &&
			state.NextReplanAt.Equal(state.WeeklyPlan.FreeGapAt) && !now.Before(*state.NextReplanAt) && at.After(*state.NextReplanAt) {
			// A recheck at projected runout can bring forward a later flexible date.
			return state.NextReplanAt.Add(codexScheduledQuotaReplanGrace)
		}
	}
	return time.Time{}
}

// Only a hold established under a current plan may wait for the same shared
// revision to be replaced after its ordinary expiry.
func sharedRefillWaitRenewing(previous *quota.SharedResetPlanStatus, state codex.ResetAutomationState, now time.Time) bool {
	shared := state.SharedPlan
	return previous != nil && shared != nil && state.Enabled && state.Mode == codex.ResetAutomationAdaptive &&
		!shared.Shadow && !shared.Preview && shared.State != "roster_mismatch" && shared.Revision == previous.Revision &&
		shared.ExpiresAt.Equal(previous.ExpiresAt) && !now.Before(shared.ExpiresAt) && now.Before(shared.ExpiresAt.Add(codexScheduledQuotaReplanGrace))
}

// The local worker may still be reading usage when the old plan reaches its
// replan deadline. This grace only admits passive waits. Redemption still
// requires the ordinary current-plan checks.
func codexAdaptiveRefillWaitCurrent(state codex.ResetAutomationState, now time.Time) bool {
	if state.FreshAdaptivePlan(now) {
		return true
	}
	if state.SharedPlan != nil || state.NextReplanAt == nil {
		return false
	}
	overdue := now.Sub(*state.NextReplanAt)
	return overdue >= 0 && overdue < codexScheduledQuotaReplanGrace &&
		state.FreshAdaptivePlan(state.NextReplanAt.Add(-time.Nanosecond))
}
