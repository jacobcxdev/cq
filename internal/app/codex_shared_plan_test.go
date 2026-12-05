package app

import (
	"bytes"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	codex "github.com/jacobcxdev/cq/internal/provider/codex"
	"github.com/jacobcxdev/cq/internal/quota"
	"github.com/jacobcxdev/cq/internal/resetcoord"
)

func TestSharedProjectionReplacesLocalAuthorityAndKeepsClaim(t *testing.T) {
	now := time.Unix(10_000, 0).UTC()
	expiry := now.Add(time.Hour)
	local := codex.ResetAutomationState{Revision: 42, Enabled: true, Mode: codex.ResetAutomationAdaptive, Entries: []codex.ResetAutomationEntry{
		{ID: "old", AccountKey: "a", CreditID: "old", State: codex.ResetAutomationPending},
		{ID: "pending", AccountKey: "b", CreditID: "ambiguous", State: codex.ResetAutomationRunning},
	}}
	view := sharedProjection{
		revision: 17, owner: "mac", enabled: true, valid: true, expires: expiry,
		plan: &quota.WeeklyPlan{AsOf: now, Until: expiry, Accounts: []string{"a"}},
		entries: []codex.ResetAutomationEntry{
			{ID: "grant", AccountKey: "a", CreditID: "x", State: codex.ResetAutomationPending},
		},
	}
	applySharedProjection(&local, view)
	if !local.Enabled || local.AutoEnrol || local.SharedPlan == nil || local.SharedPlan.Revision != 17 || local.SharedPlan.Owner != "mac" {
		t.Fatalf("local authority leaked or shared revision lost: %+v", local)
	}
	if local.Entry("old") != nil || local.Entry("pending") == nil || local.Entry("grant") == nil {
		t.Fatalf("only shared actions and durable local claims expected: %+v", local.Entries)
	}
	if local.WeeklyPlan == nil || local.WeeklyPlan.Revision != 43 || !local.NextReplanAt.Equal(expiry) {
		t.Fatalf("publication did not align with next local revision: %+v", local)
	}
	if view.plan.Revision != 0 {
		t.Fatal("projection mutated the authenticated input")
	}
}

func TestSharedProjectionDropsOldActionsWhenDisabled(t *testing.T) {
	now := time.Unix(10_000, 0).UTC()
	local := codex.ResetAutomationState{Revision: 7, Enabled: true, PlanValid: true, WeeklyPlan: &quota.WeeklyPlan{AsOf: now}, Entries: []codex.ResetAutomationEntry{
		{ID: "old", AccountKey: "a", CreditID: "old", State: codex.ResetAutomationPending},
	}}
	applySharedProjection(&local, sharedProjection{revision: 18, expires: now})
	if local.Enabled || local.PlanValid || local.WeeklyPlan != nil || len(local.Entries) != 0 {
		t.Fatalf("disabled shared portfolio still authorises work: %+v", local)
	}
}

func TestSharedPlanningUsesRosterAndConfirmedGrantIdentity(t *testing.T) {
	now := time.Unix(10_000, 0).UTC()
	refill := now.Add(72 * time.Hour)
	expiry := now.Add(6 * time.Hour)
	state := resetcoord.State{
		Policy: resetcoord.Policy{Enabled: true, AutoEnrol: true},
		Observations: []resetcoord.Observation{{
			Account: "a", ObservedAt: now.Unix(), ResetAt: refill.Unix(), Remaining: 0,
			Grants: []resetcoord.Grant{{Grant: "x", ExpiresAt: expiry.Unix()}},
		}},
		Claims: []resetcoord.Claim{{Account: "a", Grant: "x", Outcome: resetcoord.Applied}},
	}
	plan, actions, err := planSharedCredits(state, now)
	if err != nil || plan == nil || len(actions) != 0 {
		t.Fatalf("completed grant cannot reappear as an actionable credit: %+v %+v %v", plan, actions, err)
	}
	state.Observations[0].ObservedAt = now.Add(-6 * time.Minute).Unix()
	if _, _, err := planSharedCredits(state, now); err == nil {
		t.Fatal("stale physical quota produced an actionable plan")
	}
}

func TestSharedPlanBecomesStaleAfterPeerDispatchAndRefill(t *testing.T) {
	now := time.Unix(10000, 0).UTC()
	epoch := now.Add(time.Hour).Unix()
	state := resetcoord.State{
		Policy:       resetcoord.Policy{Enabled: true, Revision: 5},
		Observations: []resetcoord.Observation{{Account: "a", ResetAt: epoch}},
		Plan: &resetcoord.Plan{Revision: 10, PublishRequest: resetcoord.PublishRequest{
			PolicyRevision: 5, ExpiresAt: now.Add(time.Minute).Unix(),
			Decision: json.RawMessage(fmt.Sprintf(`{"reset_at":{"a":%q}}`, time.Unix(epoch, 0).UTC().Format(time.RFC3339))),
			Actions:  []resetcoord.Action{{GrantRef: resetcoord.GrantRef{Account: "a", Grant: "g"}, ResetAt: epoch}},
		}},
	}
	if !sharedPlanCurrent(state, now) {
		t.Fatal("still-current plan was discarded")
	}
	state.Claims = []resetcoord.Claim{{Account: "a", Grant: "g", State: resetcoord.Armed}}
	if sharedPlanCurrent(state, now) {
		t.Fatal("armed peer credit remained presented as future action")
	}
	state.Claims[0].State, state.Claims[0].Outcome = resetcoord.Completed, resetcoord.Applied
	state.Observations = nil
	if sharedPlanCurrent(state, now) {
		t.Fatal("old refill epoch remained current after a completed peer claim")
	}
	state.Claims = nil
	state.Observations = []resetcoord.Observation{{Account: "a", ResetAt: epoch + 7*86400}}
	if sharedPlanCurrent(state, now) {
		t.Fatal("published plan remained current after its physical epoch changed")
	}
}

func TestSharedProjectionUsesCommittedBalanceAndRetainsReceiptAgainstStalePlan(t *testing.T) {
	now := time.Unix(10_000, 0).UTC()
	refill := now.Add(time.Hour)
	ids, err := resetcoord.NewIdentityMap(bytes.Repeat([]byte{2}, 32), []codex.LogicalAccount{{
		Key: "local", Identity: codex.AccountIdentity{AccountID: "workspace", UserID: "user"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	account, _ := ids.Account("local")
	grant, err := ids.Grant("local", "credit")
	if err != nil {
		t.Fatal(err)
	}
	decision, err := resetcoord.EncodeCanonicalDecision(&quota.WeeklyPlan{
		AsOf: now, Until: refill, Accounts: []string{account},
		ResetAt:       map[string]time.Time{account: refill},
		CreditAccount: account, CreditID: grant, CreditAt: now.Add(time.Minute),
	})
	if err != nil {
		t.Fatal(err)
	}
	state := resetcoord.State{
		Policy: resetcoord.Policy{Enabled: true, Revision: 5}, ObservationGeneration: 13,
		Observations: []resetcoord.Observation{{Account: account, ResetAt: refill.Unix(), Remaining: 12}},
		Plan: &resetcoord.Plan{Revision: 8, Device: "mac", Balances: map[string]float64{account: 30}, PublishRequest: resetcoord.PublishRequest{
			Decision: decision, PolicyRevision: 5, ExpiresAt: refill.Unix(), ObservationGeneration: 12,
			Actions: []resetcoord.Action{{GrantRef: resetcoord.GrantRef{Account: account, Grant: grant}, ResetAt: refill.Unix()}},
		}},
	}
	previous := codex.ResetAutomationState{Entries: []codex.ResetAutomationEntry{{ID: grant, AccountKey: "local", CreditID: "credit"}}}
	view, err := decodeSharedProjection(state, ids, nil, previous, now)
	if err != nil || view.plan == nil || len(view.plan.Expected["local"]) != 1 || view.plan.Expected["local"][0].Remaining != 30 {
		t.Fatalf("fresh usage rewrote committed evidence: %+v, %v", view.plan, err)
	}
	state.Claims = []resetcoord.Claim{{Account: account, Grant: grant, Outcome: resetcoord.Applied, CompletedAt: now.Unix()}}
	view, err = decodeSharedProjection(state, ids, nil, previous, now)
	if err != nil || view.valid || len(view.entries) != 1 || view.entries[0].Outcome != codex.ConsumeReset || view.entries[0].CreditID != "credit" {
		t.Fatalf("stale plan lost exact terminal receipt: %+v, %v", view, err)
	}
}
