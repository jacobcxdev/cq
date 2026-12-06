package main

import (
	"context"
	"sync"
	"time"

	"github.com/jacobcxdev/cq/internal/app"
	zaiprov "github.com/jacobcxdev/cq/internal/provider/zai"
	"github.com/jacobcxdev/cq/internal/proxy"
	"github.com/jacobcxdev/cq/internal/quota"
)

// enrichZAIResetReport reads card inventory and the local plan without
// changing quota reporting when either is unavailable.
func enrichZAIResetReport(ctx context.Context, report *app.ProviderReport, state proxy.ZAIResetScheduleState, deps zaiResetsDependencies) {
	now := deps.Now()
	accounts := make(map[string]map[quota.WindowName]app.ZAIResetWindowReport)
	for _, result := range report.Results {
		if result.AccountID != "" && zaiprov.IsCodingPlanQuota(result) {
			accounts[result.AccountID] = make(map[quota.WindowName]app.ZAIResetWindowReport, 2)
		}
	}
	if len(accounts) == 0 {
		return
	}
	plan := state.AdaptivePlan
	if state.Enabled && state.Adaptive && plan != nil && !plan.AsOf.After(now) && now.Sub(plan.AsOf) <= 2*time.Minute {
		for _, account := range plan.Accounts {
			windows := accounts[account.AccountID]
			if windows == nil {
				continue
			}
			for name, reset := range account.Windows {
				if reset.NextExpiry != nil && !reset.NextExpiry.After(now) {
					continue
				}
				windows[name] = app.ZAIResetWindowReport{
					Count: &reset.Count, NextExpiry: reset.NextExpiry, PlannedAt: reset.PlannedAt,
					AtRisk: reset.AtRisk, RecommendedPacePct: reset.RecommendedPacePct,
				}
			}
		}
	}
	missing := make(map[string]bool)
	for key, windows := range accounts {
		if windows[quota.Window5Hour].Count == nil || windows[quota.Window7Day].Count == nil {
			missing[key] = true
		}
	}
	for id, inventory := range readZAIResetInventories(ctx, missing, now, deps) {
		windows := accounts[id]
		for _, name := range []quota.WindowName{quota.Window5Hour, quota.Window7Day} {
			reset := windows[name]
			count := 0
			reset.NextExpiry = nil
			for _, card := range inventory.Credits {
				if !card.Available || card.Window != string(name) {
					continue
				}
				count++
				if card.ExpiresAt != nil && (reset.NextExpiry == nil || card.ExpiresAt.Before(*reset.NextExpiry)) {
					reset.NextExpiry = card.ExpiresAt
				}
			}
			reset.Count = &count
			windows[name] = reset
		}
	}
	if state.Enabled {
		for _, entry := range state.Entries {
			windows := accounts[entry.AccountID]
			if windows == nil || entry.Adaptive || (entry.State != "pending" && entry.State != "running") ||
				(entry.ExpiresAt != nil && !entry.ExpiresAt.After(now)) {
				continue
			}
			name := quota.WindowName(entry.Window)
			reset := windows[name]
			if reset.PinnedAt == nil || entry.At.Before(*reset.PinnedAt) {
				reset.PinnedAt = &entry.At
			}
			windows[name] = reset
		}
	}
	for id, windows := range accounts {
		if len(windows) == 0 {
			delete(accounts, id)
		}
	}
	report.ZAIResetAccounts = accounts
}

func readZAIResetInventories(ctx context.Context, missing map[string]bool, now time.Time, deps zaiResetsDependencies) map[string]zaiprov.ResetInventory {
	if len(missing) == 0 {
		return nil
	}
	accounts, err := deps.Accounts()
	if err != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	inventories := make(map[string]zaiprov.ResetInventory)
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, account := range accounts {
		if !missing[account.ID] || account.Transport == "zcode-start" {
			continue
		}
		wg.Go(func() {
			defer func() { _ = recover() }()
			inventory, err := deps.Client.ListAccount(ctx, &account, now)
			if err == nil {
				mu.Lock()
				inventories[account.ID] = inventory
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	return inventories
}
