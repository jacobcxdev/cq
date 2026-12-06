package app

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/desktopnotify"
	"github.com/jacobcxdev/cq/internal/provider/codex"
)

func TestCodexObserveResetCreditsPublishesOnlyAvailableCredits(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	service, backend, _, _ := completeResetApp(now)
	available := resetAppCredit("available", now.Add(time.Hour))
	redeemed := resetAppCredit("redeemed", now.Add(time.Hour))
	redeemed.Status = codex.ResetCreditRedeemed
	unrelated := resetAppCredit("unrelated", now.Add(time.Hour))
	unrelated.ResetType = "not_a_codex_reset"
	backend.credits = map[codex.AccountKey]codex.ResetCreditInventory{
		"account-a": {Credits: []codex.ResetCredit{available, redeemed, unrelated, resetAppCredit("expired", now)}},
		"account-c": {Credits: []codex.ResetCredit{resetAppCredit("stale", now.Add(time.Hour))}},
	}
	backend.creditErrors = map[codex.AccountKey]error{"account-c": errors.New("credit source unavailable")}
	var mu sync.Mutex
	var events []desktopnotify.Event
	service.Notify = func(_ context.Context, event desktopnotify.Event) {
		mu.Lock()
		defer mu.Unlock()
		events = append(events, event)
	}
	if err := service.ObserveResetCredits(t.Context()); !errors.Is(err, backend.creditErrors["account-c"]) {
		t.Fatalf("expected isolated inventory error, got %v", err)
	}
	if len(events) != 1 || events[0].Kind != desktopnotify.ResetAvailable ||
		events[0].Key != codex.ResetIdempotencyKey("account-a", available.ID) || events[0].Body != "a@example.com" {
		t.Fatalf("notifications = %+v", events)
	}
	if backend.consumeCalls != 0 {
		t.Fatal("observing credits performed a consumption")
	}
}

func TestCodexExecuteNotifiesOfConfirmedCreditApplication(t *testing.T) {
	for _, outcome := range []codex.ConsumeResetOutcome{codex.ConsumeReset, codex.ConsumeAlreadyRedeemed, codex.ConsumeNothingToReset, codex.ConsumeNoCredit} {
		t.Run(string(outcome), func(t *testing.T) {
			now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
			service, backend, _, _ := completeResetApp(now)
			plan, err := service.prepareUse(t.Context(), "a@example.com", "credit-account-a", false)
			if err != nil {
				t.Fatal(err)
			}
			backend.consume = codex.ConsumeResetResult{Outcome: outcome}
			var applied []desktopnotify.Event
			service.Notify = func(_ context.Context, event desktopnotify.Event) {
				if event.Kind == desktopnotify.CreditApplied {
					applied = append(applied, event)
				}
			}
			if _, err := service.ExecuteUse(t.Context(), plan); err != nil {
				t.Fatal(err)
			}
			if outcome == codex.ConsumeReset || outcome == codex.ConsumeAlreadyRedeemed {
				if len(applied) != 1 || applied[0].Key != backend.consumeKey || applied[0].Body != "a@example.com" {
					t.Fatalf("notifications = %+v", applied)
				}
			} else if len(applied) != 0 {
				t.Fatalf("non-application sent notifications = %+v", applied)
			}
		})
	}
}
