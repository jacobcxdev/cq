package app

import (
	"context"
	"errors"
	"time"

	codex "github.com/jacobcxdev/cq/internal/provider/codex"
	"github.com/jacobcxdev/cq/internal/quota"
)

// CodexSharedResetAuthority coordinates claims while CQ keeps provider credentials local.
type CodexSharedResetAuthority interface {
	Reserve(context.Context, CodexSharedResetRequest) (CodexSharedResetReservation, error)
	Arm(context.Context, CodexSharedResetReservation, CodexSharedResetRequest) error
	Complete(context.Context, CodexSharedResetReservation, CodexSharedResetOutcome) error
}

type CodexSharedResetRequest struct {
	AccountKey                codex.AccountKey
	AccountID, CreditID       string
	GrantedAt                 time.Time
	ExpiresAt                 *time.Time
	ObservedAt, WeeklyResetAt time.Time
	WeeklyRemaining           float64
	Manual, Pinned, Recovery  bool
}

type CodexSharedResetReservation struct {
	ClaimID, RequestID, AuthorityID string
}

type CodexSharedResetOutcome struct {
	Outcome       codex.ConsumeResetOutcome
	WindowsReset  int64
	WeeklyResetAt time.Time
}

// An absent claim must come from a fresh read of its original coordinator.
// An unresolved armed claim remains active until reconciled.
type CodexSharedResetClaimStatus struct {
	Active        bool
	Outcome       codex.ConsumeResetOutcome
	WeeklyResetAt time.Time
}

type codexSharedResetInspector interface {
	Inspect(context.Context, CodexSharedResetReservation) (CodexSharedResetClaimStatus, error)
}

type codexSharedResetJournal interface {
	BeginShared(codex.AccountKey, string, time.Time, codex.ResetSharedAttempt) (codex.ResetAttempt, error)
	RecordSharedResult(codex.AccountKey, string, string, codex.ConsumeResetResult, time.Time) (codex.ResetAttempt, error)
}

func (a *CodexResetApp) consumeSharedReset(ctx context.Context, plan CodexResetUsePlan, account codex.ResetAccount, selection codex.ResetCreditSelection) (codex.ConsumeResetResult, *codex.ResetAttempt, error) {
	fail := func(code string, err error) (codex.ConsumeResetResult, *codex.ResetAttempt, error) {
		return codex.ConsumeResetResult{}, nil, resetAppError(code, err)
	}
	journal, ok := a.Attempts.(codexSharedResetJournal)
	if !ok {
		return fail("consume_failed", errors.New("shared reset journal unavailable"))
	}
	if selection.Resume {
		if prior := selection.Attempt; prior != nil && prior.Shared != nil && prior.Shared.Receipt != nil {
			return *prior.Shared.Receipt, prior, nil
		}
		return fail("consume_indeterminate", errors.New("reconcile the pending reset attempt before retrying"))
	}
	request := CodexSharedResetRequest{
		AccountID: account.AccountID, AccountKey: account.AccountKey, CreditID: selection.Credit.ID, GrantedAt: selection.Credit.GrantedAt, ExpiresAt: selection.Credit.ExpiresAt,
		Manual: plan.sharedManual, Pinned: plan.sharedPinned, Recovery: plan.sharedRecovery,
	}
	if request.AccountID == "" {
		return fail("account_reference_invalid", errors.New("shared resets require a physical provider account identity"))
	}
	readQuota := func() error {
		at := a.now()
		usage, err := callResetUsage(ctx, a.Usage, at)
		if err != nil {
			return err
		}
		row, matchCode := matchResetUsage(account, usage)
		weekly, found := row.Windows[quota.Window7Day]
		remaining := float64(weekly.RemainingPct)
		if weekly.RemainingPctExact != nil {
			remaining = *weekly.RemainingPctExact
		}
		resetAt := time.Unix(weekly.ResetAtUnix, 0).UTC()
		if matchCode != "" || !found || row.CacheAge != 0 || !finiteResetRemaining(remaining) || !resetAt.After(a.now()) {
			return errors.New("fresh weekly quota unavailable")
		}
		if !request.WeeklyResetAt.IsZero() && !request.WeeklyResetAt.Equal(resetAt) {
			return errors.New("weekly quota epoch changed before dispatch")
		}
		request.ObservedAt, request.WeeklyResetAt, request.WeeklyRemaining = at, resetAt, remaining
		if !request.Pinned && !request.Manual && remaining > 0 {
			return errors.New("weekly quota remains")
		}
		if request.ExpiresAt != nil && !request.ExpiresAt.After(a.now()) {
			return errors.New("reset credit expired")
		}
		if quota.KeepCreditForAnnouncedReset(a.now(), a.AnnouncedResetAt(ctx, a.now()), request.ExpiresAt) {
			return errors.New("reset credit held for announced refill")
		}
		return nil
	}
	if err := readQuota(); err != nil {
		return fail("preflight_failed", err)
	}
	reservation, err := a.SharedReset.Reserve(ctx, request)
	if err != nil || reservation.ClaimID == "" || reservation.RequestID == "" || reservation.AuthorityID == "" {
		return fail("shared_claim_unavailable", err)
	}
	if err := readQuota(); err != nil {
		return fail("preflight_failed", err)
	}
	current, err := a.listCredits(ctx, account)
	if err != nil {
		return fail("preflight_failed", err)
	}
	fresh, err := codex.SelectResetCredit(a.now(), current.Credits, nil, request.CreditID)
	if err != nil || fresh.Credit.ID != request.CreditID || !fresh.Credit.GrantedAt.Equal(request.GrantedAt) {
		return fail("preflight_failed", errors.New("reserved reset credit is unavailable"))
	}
	attempt, err := journal.BeginShared(account.AccountKey, request.CreditID, a.now(), codex.ResetSharedAttempt{
		ClaimID: reservation.ClaimID, RequestID: reservation.RequestID, AuthorityID: reservation.AuthorityID, BeforeResetAt: request.WeeklyResetAt,
	})
	if err != nil {
		return fail("consume_failed", err)
	}
	if err := a.SharedReset.Arm(ctx, reservation, request); err != nil {
		return fail("consume_indeterminate", err)
	}
	if err := ctx.Err(); err != nil {
		return fail("consume_indeterminate", err)
	}
	if fresh.Credit.ExpiresAt != nil && !fresh.Credit.ExpiresAt.After(a.now()) {
		return fail("consume_indeterminate", errors.New("credit expired before provider dispatch"))
	}
	consumed, err := callResetConsume(ctx, a.Backend, account, request.CreditID, reservation.RequestID)
	if err != nil {
		// The durable armed claim still fences competitors if this update
		// cannot reach the coordinator.
		report, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		_ = a.SharedReset.Complete(report, reservation, CodexSharedResetOutcome{})
		cancel()
		return fail("consume_indeterminate", err)
	}
	attempt, err = journal.RecordSharedResult(account.AccountKey, request.CreditID, reservation.ClaimID, consumed, time.Time{})
	if err != nil {
		return fail("consume_indeterminate", err)
	}
	return consumed, &attempt, nil
}

func (a *CodexResetApp) completeSharedReset(ctx context.Context, attempt codex.ResetAttempt, result CodexResetUseResult) error {
	pending := attempt.Shared
	weeklyResetAt := pending.WeeklyResetAt
	if weeklyResetAt.IsZero() && (result.Outcome == codex.ConsumeReset || result.Outcome == codex.ConsumeAlreadyRedeemed) {
		if change, found := result.ChangedWindows[quota.Window7Day]; found && change.After.ResetAtUnix > 0 {
			weeklyResetAt = time.Unix(change.After.ResetAtUnix, 0).UTC()
		}
		if weeklyResetAt.Equal(pending.BeforeResetAt) || !weeklyResetAt.After(attempt.StartedAt) {
			return resetAppError("shared_completion_pending", errors.New("waiting for provider weekly refill"))
		}
		journal := a.Attempts.(codexSharedResetJournal)
		if _, err := journal.RecordSharedResult(attempt.AccountKey, attempt.CreditID, pending.ClaimID, *pending.Receipt, weeklyResetAt); err != nil {
			return resetAppError("shared_completion_pending", err)
		}
	}
	complete, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := a.SharedReset.Complete(complete, CodexSharedResetReservation{pending.ClaimID, pending.RequestID, pending.AuthorityID}, CodexSharedResetOutcome{
		Outcome: result.Outcome, WindowsReset: result.WindowsReset, WeeklyResetAt: weeklyResetAt,
	}); err != nil {
		return resetAppError("shared_completion_pending", err)
	}
	return nil
}

// ReconcileSharedResetAttempts reports durable outcomes again without making a
// provider POST. Callers that have a schedule must hold its executor lock.
func (a *CodexResetApp) ReconcileSharedResetAttempts(ctx context.Context) error {
	if a.SharedReset == nil || a.Attempts == nil {
		return nil
	}
	snapshot, err := a.snapshot(ctx)
	if err != nil {
		return err
	}
	var combined error
	for _, account := range snapshot.Accounts {
		attempts, err := a.Attempts.Pending(account.AccountKey)
		if err != nil {
			combined = errors.Join(combined, err)
			continue
		}
		for _, attempt := range attempts {
			if attempt.Shared == nil {
				continue
			}
			result := CodexResetUseResult{AccountID: account.AccountID, CreditID: attempt.CreditID}
			if receipt := attempt.Shared.Receipt; receipt != nil {
				result.Outcome, result.WindowsReset = receipt.Outcome, receipt.WindowsReset
				if attempt.Shared.WeeklyResetAt.IsZero() && (result.Outcome == codex.ConsumeReset || result.Outcome == codex.ConsumeAlreadyRedeemed) {
					before := map[quota.WindowName]quota.Window{quota.Window7Day: {ResetAtUnix: attempt.Shared.BeforeResetAt.Unix()}}
					a.refreshAfterReset(ctx, &result, account, before)
				}
				if err := a.completeSharedReset(ctx, attempt, result); err != nil {
					combined = errors.Join(combined, err)
					continue
				}
			} else {
				inspector, ok := a.SharedReset.(codexSharedResetInspector)
				if !ok {
					continue
				}
				status, err := inspector.Inspect(ctx, CodexSharedResetReservation{attempt.Shared.ClaimID, attempt.Shared.RequestID, attempt.Shared.AuthorityID})
				if err != nil || status.Active {
					combined = errors.Join(combined, err)
					continue
				}
				result.Outcome = status.Outcome
			}
			if a.Schedule != nil && result.Outcome != "" {
				plan := CodexResetUsePlan{account: account, Credit: codex.ResetCredit{ID: attempt.CreditID}}
				if err := a.reconcileManualAutomationUse(ctx, plan, result); err != nil {
					combined = errors.Join(combined, err)
					continue
				}
			}
			if result.Outcome == codex.ConsumeReset || result.Outcome == codex.ConsumeAlreadyRedeemed {
				if a.AfterReset != nil {
					_ = callResetRouting(ctx, a.AfterReset, account.AccountKey, attempt.Shared.RequestID)
				}
				a.notifyResetApplied(ctx, account, attempt.Shared.RequestID)
			}
			combined = errors.Join(combined, a.Attempts.Remove(attempt.AccountKey, attempt.CreditID))
		}
	}
	return combined
}

// CodexSharedResetPeerClaim describes an in-flight or recently completed
// redemption on a physical account this proxy can serve.
type CodexSharedResetPeerClaim struct {
	AccountKey                   codex.AccountKey
	RequestID                    string
	Active                       bool
	BeforeResetAt, WeeklyResetAt time.Time
}

type codexSharedResetRecoveryObserver interface {
	ObserveRecovery(context.Context, []codex.AccountKey, time.Time) ([]CodexSharedResetPeerClaim, error)
}

func (a *CodexResetApp) awaitSharedReset(ctx context.Context, accounts []codex.AccountKey, started time.Time) (codex.AccountKey, error) {
	observer, ok := a.SharedReset.(codexSharedResetRecoveryObserver)
	if !ok || len(accounts) == 0 {
		return "", nil
	}
	ctx, cancel := context.WithTimeout(ctx, 2500*time.Millisecond)
	defer cancel()
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		claims, err := observer.ObserveRecovery(ctx, accounts, started.Add(-2*time.Second))
		if err != nil {
			return "", err
		}
		pending := false
		for _, key := range accounts {
			for _, claim := range claims {
				if claim.AccountKey != key || claim.RequestID == "" || claim.BeforeResetAt.IsZero() {
					continue
				}
				if claim.Active {
					pending = true
					continue
				}
				if !claim.WeeklyResetAt.After(a.now()) || claim.WeeklyResetAt.Equal(claim.BeforeResetAt) {
					continue
				}
				account, remaining, resetAt, err := a.sharedResetPeerUsage(ctx, key)
				if err != nil {
					return "", err
				}
				if resetAt.Equal(claim.WeeklyResetAt) && remaining > 0 {
					if a.Cache != nil {
						_ = a.Cache.Delete(ctx, "codex")
					}
					if a.AfterReset != nil {
						_ = callResetRouting(ctx, a.AfterReset, key, claim.RequestID)
					}
					a.notifyResetApplied(ctx, account, claim.RequestID)
					return key, nil
				}
				pending = pending || resetAt.Equal(claim.BeforeResetAt)
			}
		}
		if !pending {
			return "", nil
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-ticker.C:
		}
	}
}

func (a *CodexResetApp) sharedResetPeerUsage(ctx context.Context, key codex.AccountKey) (codex.ResetAccount, float64, time.Time, error) {
	snapshot, err := a.snapshot(ctx)
	if err != nil {
		return codex.ResetAccount{}, 0, time.Time{}, err
	}
	account, err := snapshot.ResolveReference(string(key))
	if err != nil || account.AccountKey != key || account.AccountID == "" {
		return codex.ResetAccount{}, 0, time.Time{}, errors.New("shared refill account is unavailable")
	}
	usage, err := callResetUsage(ctx, a.Usage, a.now())
	if err != nil {
		return codex.ResetAccount{}, 0, time.Time{}, err
	}
	result, code := matchResetUsage(account, usage)
	window, ok := result.Windows[quota.Window7Day]
	if code != "" || !ok {
		return codex.ResetAccount{}, 0, time.Time{}, errors.New("fresh weekly quota unavailable after shared refill")
	}
	remaining := float64(window.RemainingPct)
	if window.RemainingPctExact != nil {
		remaining = *window.RemainingPctExact
	}
	if !finiteResetRemaining(remaining) || window.ResetAtUnix <= 0 {
		return codex.ResetAccount{}, 0, time.Time{}, errors.New("invalid weekly quota after shared refill")
	}
	return account, remaining, time.Unix(window.ResetAtUnix, 0).UTC(), nil
}
