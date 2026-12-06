package proxy

import (
	"context"
	"slices"
	"time"

	codex "github.com/jacobcxdev/cq/internal/provider/codex"
)

// Track only definite quota rejections for immediate recovery. Once ordinary
// routing is exhausted, a hold can also wait for other compatible pool members.
type codexScheduledQuotaRetry struct {
	recover   func(context.Context, []codex.AccountKey) bool
	scheduler *CodexResetScheduler
	capacity  *CodexCapacityLedger
	keepAlive func() error
	rejected  []codex.AccountKey
	eligible  []codex.AccountKey
	attempted bool
	held      bool
	restored  bool
}

func newCodexScheduledQuotaRetry(planner CodexNativeHTTPRequestPlanner) *codexScheduledQuotaRetry {
	if factory, ok := planner.(*CodexHTTPRequestPlanFactory); ok && (factory.RecoverScheduledQuota != nil || factory.ResetScheduler != nil) {
		return &codexScheduledQuotaRetry{
			recover: factory.RecoverScheduledQuota, scheduler: factory.ResetScheduler, capacity: factory.Capacity,
		}
	}
	return nil
}

func (retry *codexScheduledQuotaRetry) record(accounts ...codex.AccountKey) {
	if retry == nil || retry.attempted {
		return
	}
	for _, account := range accounts {
		if account != "" && !slices.Contains(retry.rejected, account) {
			retry.rejected = append(retry.rejected, account)
		}
	}
}

func (retry *codexScheduledQuotaRetry) scope(eligible []codex.AccountKey) {
	if retry != nil {
		retry.eligible = eligible
	}
}

func (retry *codexScheduledQuotaRetry) try(ctx context.Context) bool {
	if retry == nil || retry.recover == nil || retry.attempted || len(retry.rejected) == 0 || ctx.Err() != nil {
		return false
	}
	retry.attempted = true
	bounded, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var before map[codex.AccountKey]codexWindowFact
	if retry.scheduler != nil {
		now := retry.scheduler.now()
		before, _ = retry.scheduler.scheduledWeeklyBaselines(retry.capacity, retry.eligible, now, now.Add(codexScheduledQuotaMaxHold))
	}
	recovered := retry.recover(bounded, retry.rejected)
	if !recovered && len(before) != 0 {
		// The scheduler or a peer may have won while the immediate attempt ran.
		recovered = retry.capacity.observedScheduledWeeklyRefill(before, retry.scheduler.now())
	}
	return recovered && ctx.Err() == nil && retry.markRestored(ctx)
}

func (retry *codexScheduledQuotaRetry) hold(ctx context.Context) bool {
	if retry == nil || retry.held || retry.restored || retry.scheduler == nil || len(retry.eligible) == 0 || ctx.Err() != nil {
		return false
	}
	retry.held = true
	if !retry.scheduler.awaitScheduledQuota(ctx, retry.capacity, retry.eligible, retry.keepAlive) {
		return false
	}
	return retry.markRestored(ctx)
}

func (retry *codexScheduledQuotaRetry) markRestored(ctx context.Context) bool {
	retry.restored = true
	emitCodexTrace(ctx, CodexTraceEvent{Phase: "failover", Outcome: "replan", Reason: "scheduled_quota_refill", Retry: true})
	return true
}

func codexRefillRouteAccounts(candidates []CodexRoutePolicyCandidate, bound codex.AccountKey, frozen *RouteChoice) []codex.AccountKey {
	var result []codex.AccountKey
	for _, candidate := range candidates {
		choice := candidate.Choice
		if !candidate.Compatible || !candidate.Routable || choice.AccountKey == "" || bound != "" && bound != choice.AccountKey ||
			(frozen != nil && !codexRoutePolicyCompatibleWithFrozen(choice, *frozen)) ||
			!slices.Equal(choice.RequiredBuckets, []CapacityBucket{CapacityBucketBase}) ||
			slices.Contains(result, choice.AccountKey) {
			continue
		}
		result = append(result, choice.AccountKey)
	}
	return result
}
