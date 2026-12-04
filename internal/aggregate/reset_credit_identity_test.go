package aggregate

import (
	"testing"
	"time"
)

func TestResetPlanScopesGrantToPhysicalAccount(t *testing.T) {
	in := constrainedResetInput()
	accountA := in.Accounts[0]
	accountA.Credits = accountA.Credits[:1]
	accountB := accountA
	accountB.Key = "b"
	accountB.AccountID = "id-b"
	accountB.Email = "b@example.com"
	in.Accounts = []ResetScheduleAccountInput{accountA, accountB}
	id := accountA.Credits[0].ID
	first, second := in.Now.Add(time.Hour), in.Now.Add(2*time.Hour)
	in.Constraints = &ResetScheduleConstraints{
		AllowedCredits: []ResetScheduleCreditRef{{accountA.Key, id}, {accountB.Key, id}},
		FixedUses:      []ResetScheduleFixedUse{{accountA.Key, id, first}, {accountB.Key, id, second}},
	}
	check := func(expected map[string]time.Time) {
		t.Helper()
		got := RecommendResetSchedule(in)
		if !got.Complete || len(got.Items) != len(expected) {
			t.Fatalf("want %d independently scheduled grants, got %+v", len(expected), got)
		}
		for _, item := range got.Items {
			if at, ok := expected[item.AccountID]; !ok || !item.UseAt.Equal(at) || item.CreditID != id {
				t.Fatalf("grant or date crossed accounts: %+v", item)
			}
			delete(expected, item.AccountID)
		}
	}
	check(map[string]time.Time{accountA.AccountID: first, accountB.AccountID: second})
	in.Constraints.AllowedCredits = in.Constraints.AllowedCredits[1:]
	in.Constraints.FixedUses = in.Constraints.FixedUses[1:]
	check(map[string]time.Time{accountB.AccountID: second})
}

func TestResetPlanRejectsRepeatedGrantWithinAccount(t *testing.T) {
	in := constrainedResetInput()
	in.Accounts[0].Credits = append(in.Accounts[0].Credits, in.Accounts[0].Credits[0])
	got := RecommendResetSchedule(in)
	if got.Complete || len(got.Blockers) == 0 || got.Blockers[0].Code != "duplicate_credit_id" {
		t.Fatalf("expected duplicate within account to block: %+v", got)
	}
}
