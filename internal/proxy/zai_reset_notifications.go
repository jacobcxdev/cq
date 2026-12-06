package proxy

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/jacobcxdev/cq/internal/desktopnotify"
	zaiprov "github.com/jacobcxdev/cq/internal/provider/zai"
	"github.com/jacobcxdev/cq/internal/provider/zai/zcode"
)

// ZAIResetAvailabilityEvents observes card inventory independently of schedule
// enablement. Notification delivery and deduplication belong to the caller.
func ZAIResetAvailabilityEvents(ctx context.Context, readAccounts func() ([]zaiprov.Account, error), client zaiprov.ResetClient, now time.Time) ([]desktopnotify.Event, error) {
	accounts, err := readAccounts()
	if err != nil {
		return nil, err
	}
	var events []desktopnotify.Event
	var failures []error
	for _, account := range accounts {
		if err := ctx.Err(); err != nil {
			return events, err
		}
		inventory, err := client.ListAccount(ctx, &account, now)
		if err != nil {
			failures = append(failures, err)
			inventory = zaiprov.ResetInventory{}
		}
		available := make(map[string]bool, 2)
		for _, credit := range inventory.Credits {
			if !credit.Available || credit.ID == "" {
				continue
			}
			available[credit.Window] = true
			events = append(events, zaiResetAvailableEvent(account, credit.Window, credit.ID))
		}
		if account.OAuth == nil || available["5h"] && available["7d"] {
			continue
		}
		zcodeClient := zcode.Client{HTTP: client.HTTP, Version: zcode.ClientVersion, DeviceMid: account.OAuth.DeviceMid}
		status, err := zcodeClient.ResetStatus(ctx, account.OAuth.AsSession())
		if err != nil {
			failures = append(failures, err)
			continue
		}
		for _, group := range []struct {
			window string
			cards  []zcode.ResetOpportunity
		}{{"5h", status.AvailableFiveHourResets}, {"7d", status.AvailableWeekResets}} {
			if available[group.window] {
				continue
			}
			for _, card := range group.cards {
				expires, err := card.ExpireAt.Int64()
				if err != nil || expires <= now.UnixMilli() {
					continue
				}
				// This endpoint exposes an expiry but no card identifier.
				key := "zcode:" + group.window + ":" + strconv.FormatInt(expires, 10)
				events = append(events, zaiResetAvailableEvent(account, group.window, key))
			}
		}
	}
	return events, errors.Join(failures...)
}

func zaiResetAvailableEvent(account zaiprov.Account, window, key string) desktopnotify.Event {
	return desktopnotify.Event{
		Kind:  desktopnotify.ResetAvailable,
		Key:   "zai:" + account.ID + ":" + key,
		Title: "Z.ai reset card available",
		Body:  fmt.Sprintf("%s has a %s reset card available.", zaiResetAccountName(account), window),
	}
}

// ZAIResetCreditAppliedEvent identifies a confirmed reset by exact card, or
// by the durable request ID when the ZCode endpoint selects the card.
func ZAIResetCreditAppliedEvent(account zaiprov.Account, window, key string) desktopnotify.Event {
	return desktopnotify.Event{
		Kind:  desktopnotify.CreditApplied,
		Key:   "zai:" + account.ID + ":" + key,
		Title: "Z.ai reset card applied",
		Body:  fmt.Sprintf("%s's %s quota was reset.", zaiResetAccountName(account), window),
	}
}

func zaiResetAccountName(account zaiprov.Account) string {
	if account.Label != "" {
		return account.Label
	}
	return account.ID
}
