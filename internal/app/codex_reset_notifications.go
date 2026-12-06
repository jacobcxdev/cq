package app

import (
	"context"
	"errors"

	"github.com/jacobcxdev/cq/internal/desktopnotify"
	"github.com/jacobcxdev/cq/internal/provider/codex"
)

// ObserveResetCredits checks available credits without planning or redeeming
// any. The background service can call it independently of scheduler policy.
func (a *CodexResetApp) ObserveResetCredits(ctx context.Context) error {
	if a.Notify == nil {
		return nil
	}
	snapshot, err := a.snapshot(ctx)
	if err != nil {
		return err
	}
	var combined error
	for _, result := range a.readCredits(ctx, snapshot.Accounts) {
		combined = errors.Join(combined, result.err)
	}
	return combined
}

func (a *CodexResetApp) listCredits(ctx context.Context, account codex.ResetAccount) (codex.ResetCreditInventory, error) {
	inventory, err := a.Backend.ListCredits(ctx, account)
	if err != nil || a.Notify == nil || account.AccountKey == "" {
		return inventory, err
	}
	now := a.now()
	for _, credit := range inventory.Credits {
		if credit.ID == "" || credit.ResetType != codex.ResetTypeCodexRateLimits || credit.Status != codex.ResetCreditAvailable ||
			(credit.ExpiresAt != nil && !credit.ExpiresAt.After(now)) {
			continue
		}
		a.publishResetNotification(ctx, desktopnotify.Event{
			Kind: desktopnotify.ResetAvailable, Key: codex.ResetIdempotencyKey(account.AccountKey, credit.ID),
			Title: "Codex reset credit available", Body: resetNotificationAccount(account),
		})
	}
	return inventory, nil
}

func (a *CodexResetApp) notifyResetApplied(ctx context.Context, account codex.ResetAccount, requestID string) {
	if a.Notify == nil || requestID == "" {
		return
	}
	a.publishResetNotification(context.WithoutCancel(ctx), desktopnotify.Event{
		Kind: desktopnotify.CreditApplied, Key: requestID,
		Title: "Codex reset credit applied", Body: resetNotificationAccount(account),
	})
}

func (a *CodexResetApp) publishResetNotification(ctx context.Context, event desktopnotify.Event) {
	defer func() { _ = recover() }()
	a.Notify(ctx, event)
}

func resetNotificationAccount(account codex.ResetAccount) string {
	if account.Email != "" {
		return account.Email
	}
	if account.AccountID != "" {
		return account.AccountID
	}
	return "Codex account"
}
