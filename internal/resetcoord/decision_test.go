package resetcoord

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/provider/codex"
	"github.com/jacobcxdev/cq/internal/quota"
)

func TestSharedDecisionRewritesIdentitiesWithoutDisclosingPrivateEvidence(t *testing.T) {
	secret := bytes.Repeat([]byte{9}, 32)
	a := logicalAccount("mac-route-a", "workspace-a", "member-a", "private@example.net")
	b := logicalAccount("mac-route-b", "workspace-b", "member-b", "private@example.net")
	mac, err := NewIdentityMap(secret, []codex.LogicalAccount{a, b})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1770000000, 0).UTC()
	next := now.Add(12 * time.Hour)
	claimAt := now.Add(3 * time.Hour)
	original := &quota.WeeklyPlan{
		AsOf: now, Until: next, Revision: 25,
		Accounts: []string{string(a.Key), string(b.Key)}, ResetAt: map[string]time.Time{string(a.Key): next, string(b.Key): next},
		CreditAccount: string(a.Key), CreditID: "personal-credit", CreditAt: claimAt,
		PinnedCreditAccount: string(b.Key), PinnedCreditID: "pinned-grant", PinnedCreditAt: claimAt,
		PriorityAccount: string(a.Key), RoutePriorities: []quota.WeeklyRouteTarget{
			{Account: string(a.Key), Until: claimAt, ResetAt: next},
			{Account: string(b.Key), Until: claimAt, ResetAt: next},
		},
		Expected:    map[string][]quota.WeeklyBalancePoint{string(a.Key): {{At: now, Remaining: 45.009}}},
		ScopeInputs: &quota.WeeklyScopeInputs{Accounts: []quota.ResetScheduleAccountInput{{Key: string(a.Key), Email: a.Identity.Email, AccountID: a.Identity.AccountID}}},
	}
	wire, err := mac.EncodeDecision(original)
	if err != nil {
		t.Fatal(err)
	}
	for _, private := range []string{string(a.Key), string(b.Key), a.Identity.Email, a.Identity.AccountID, a.Identity.UserID, original.CreditID, original.PinnedCreditID, "45.009", `"expected"`, `"scope_inputs"`} {
		if strings.Contains(string(wire), private) {
			t.Errorf("wire decision disclosed %q", private)
		}
	}
	if original.RoutePriorities[0].Account != string(a.Key) || len(original.Expected) != 1 || original.ScopeInputs == nil {
		t.Fatal("encoding mutated private local state")
	}
	a.Key, b.Key = "pc-a", "pc-b"
	pc, err := NewIdentityMap(secret, []codex.LogicalAccount{a, b})
	if err != nil {
		t.Fatal(err)
	}
	recovered, err := pc.DecodeDecision(wire, map[codex.AccountKey][]string{a.Key: {"personal-credit"}})
	if err != nil {
		t.Fatal(err)
	}
	if recovered.CreditAccount != string(a.Key) || recovered.CreditID != "personal-credit" || !recovered.CreditAt.Equal(claimAt) ||
		recovered.PinnedCreditAccount != string(b.Key) || recovered.PinnedCreditID != "" || !recovered.PinnedCreditAt.Equal(claimAt) ||
		recovered.PriorityAccount != string(a.Key) || recovered.RoutePriorities[0].Account != string(a.Key) ||
		!recovered.ResetAt[string(b.Key)].Equal(next) {
		t.Fatalf("physical account remapping failed: %+v", recovered)
	}
	if recovered.ScopeInputs != nil || recovered.Expected != nil || recovered.LimitedScope {
		t.Fatalf("unexpected scope evidence %+v", recovered)
	}

	pc, err = NewIdentityMap(secret, []codex.LogicalAccount{a})
	if err != nil {
		t.Fatal(err)
	}
	partial, err := pc.DecodeDecision(wire, nil)
	if err != nil || !partial.LimitedScope || len(partial.Accounts) != 2 || partial.PinnedCreditAccount != "" || !partial.PinnedCreditAt.IsZero() ||
		partial.PriorityAccount != string(a.Key) || len(partial.RoutePriorities) != 1 || partial.RoutePriorities[0].Account != string(a.Key) {
		t.Fatalf("partial mirror did not keep exactly the local routing target: %+v (%v)", partial, err)
	}
}

func TestSharedDecisionRejectsReferencesOutsideItsScope(t *testing.T) {
	m, err := NewIdentityMap(bytes.Repeat([]byte{3}, 32), []codex.LogicalAccount{
		logicalAccount("a", "workspace", "member", ""), logicalAccount("outside", "elsewhere", "member", ""),
	})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1770000000, 0).UTC()
	next := now.Add(time.Hour)
	p := &quota.WeeklyPlan{AsOf: now, Until: next, Accounts: []string{"a"}, ResetAt: map[string]time.Time{"a": next}, RoutePriorities: []quota.WeeklyRouteTarget{{Account: "outside"}}}
	if _, err := m.EncodeDecision(p); err == nil {
		t.Fatal("route for an account outside published scope accepted")
	}
	p.RoutePriorities = nil
	p.CreditID = "orphan"
	if _, err := m.EncodeDecision(p); err == nil {
		t.Fatal("credit without its physical account accepted")
	}
	if _, err := m.DecodeDecision(json.RawMessage(`{"accounts":["raw provider ID"]}`), nil); err == nil {
		t.Fatal("malformed published account accepted")
	}
}
