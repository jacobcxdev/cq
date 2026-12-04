package app

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/provider/codex"
)

func TestAdaptiveScheduleEnrolsAndRedeemsSameGrantOnTwoAccounts(t *testing.T) {
	a, backend, _, _ := automationFixture(t)
	delete(backend.credits, "account-c")
	now := a.now()
	for _, key := range []codex.AccountKey{"account-a", "account-b"} {
		backend.credits[key] = codex.ResetCreditInventory{Credits: []codex.ResetCredit{resetAppCredit("campaign", now.Add(24*time.Hour))}}
	}
	requests := &automationRequestBackend{recordingResetBackend: backend}
	a.Backend = requests
	automationChange(t, a, CodexResetScheduleChange{Action: "mode", Mode: codex.ResetAutomationAdaptive})
	state := automationChange(t, a, CodexResetScheduleChange{Action: "enable"})
	if !state.PlanValid || len(state.Entries) != 2 {
		t.Fatalf("expected two valid grants, got %+v", state)
	}
	for index, entry := range state.Entries {
		when := now.Add(time.Duration(index+1) * time.Minute)
		automationChange(t, a, CodexResetScheduleChange{Action: "set", EntryID: entry.ID, At: &when})
	}
	for _, entry := range state.Entries {
		saved, err := a.Schedule.Load()
		if err != nil {
			t.Fatal(err)
		}
		pin := saved.Entry(entry.ID)
		if pin == nil || pin.At == nil {
			t.Fatalf("missing pin for %+v", entry)
		}
		a.Clock = resetTestClock{*pin.At}
		if err := a.StepSchedule(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	wantKeys := []string{codex.ResetIdempotencyKey(state.Entries[0].AccountKey, "campaign"), codex.ResetIdempotencyKey(state.Entries[1].AccountKey, "campaign")}
	if wantKeys[0] == wantKeys[1] || !slices.Equal(requests.keys, wantKeys) || !slices.Equal(requests.creditIDs, []string{"campaign", "campaign"}) {
		t.Fatalf("wrong account, grant, or replay identity: %+v, %+v", requests.keys, requests.creditIDs)
	}
}
