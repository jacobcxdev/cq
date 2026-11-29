package proxy

import (
	"context"
	"slices"
	"time"

	codex "github.com/jacobcxdev/cq/internal/provider/codex"
)

// Track only accounts that definitely rejected this request for quota. Ordinary
// failover can succeed before we need to ask the scheduler to advance a reset.
type codexScheduledQuotaRetry struct {
	recover   func(context.Context, []codex.AccountKey) bool
	rejected  []codex.AccountKey
	attempted bool
	restored  bool
}

func newCodexScheduledQuotaRetry(planner CodexNativeHTTPRequestPlanner) *codexScheduledQuotaRetry {
	if factory, ok := planner.(*CodexHTTPRequestPlanFactory); ok && factory.RecoverScheduledQuota != nil {
		return &codexScheduledQuotaRetry{recover: factory.RecoverScheduledQuota}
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

func (retry *codexScheduledQuotaRetry) try(ctx context.Context) bool {
	if retry == nil || retry.attempted || len(retry.rejected) == 0 || ctx.Err() != nil {
		return false
	}
	retry.attempted = true
	bounded, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if !retry.recover(bounded, retry.rejected) || ctx.Err() != nil {
		return false
	}
	retry.restored = true
	emitCodexTrace(ctx, CodexTraceEvent{Phase: "failover", Outcome: "replan", Reason: "scheduled_quota_refill", Retry: true})
	return true
}
