package resetcoord

import (
	"bytes"
	"testing"

	"github.com/jacobcxdev/cq/internal/provider/codex"
)

func logicalAccount(key, workspace, user, email string) codex.LogicalAccount {
	return codex.LogicalAccount{
		Key:      codex.AccountKey(key),
		Identity: codex.AccountIdentity{AccountID: workspace, UserID: user, Email: email},
	}
}

func TestIdentityMapMatchesPhysicalAccountAcrossDevices(t *testing.T) {
	secret := bytes.Repeat([]byte{7}, 32)
	mac, err := NewIdentityMap(secret, []codex.LogicalAccount{
		logicalAccount("mac-managed", "workspace-A", "user-A", "first@example.net"),
		logicalAccount("mac-other", "workspace-A", "user-B", "first@example.net"),
		logicalAccount("weak", "workspace-A", "", "first@example.net"),
	})
	if err != nil {
		t.Fatal(err)
	}
	pc, err := NewIdentityMap(secret, []codex.LogicalAccount{
		{Key: "pc-external", Unstable: true, Identity: codex.AccountIdentity{AccountID: "workspace-A", UserID: "user-A", Email: "renamed@example.net"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	a, ok := mac.Account("mac-managed")
	b, pcOK := pc.Account("pc-external")
	other, _ := mac.Account("mac-other")
	if !ok || !pcOK || a != b || len(a) != 64 || a == other {
		t.Fatalf("expected two aliases for one strong physical account, got %q %q %q", a, b, other)
	}
	if key, ok := pc.LocalAccount(a); !ok || key != "pc-external" {
		t.Fatalf("reverse lookup = %q, %v", key, ok)
	}
	if _, ok := mac.Account("weak"); ok {
		t.Fatal("workspace-only identity must not participate in redemption")
	}
	if !pc.MatchesRoster([]string{a}) || pc.MatchesRoster([]string{a, other}) || pc.MatchesRoster([]string{other}) ||
		mac.MatchesRoster([]string{a, other}) {
		t.Fatal("roster check must require exactly the verified physical accounts and reject unverified local accounts")
	}
	firstGrant, err := mac.Grant("mac-managed", "campaign")
	secondGrant, pcErr := pc.Grant("pc-external", "campaign")
	otherGrant, otherErr := mac.Grant("mac-other", "campaign")
	if err != nil || pcErr != nil || otherErr != nil || firstGrant != secondGrant || firstGrant == otherGrant || firstGrant == a {
		t.Fatalf("unstable or unscoped grant identities %q %q %q, errors %v %v %v", firstGrant, secondGrant, otherGrant, err, pcErr, otherErr)
	}
}

func TestIdentityMapRejectsCollisionsAndAbsence(t *testing.T) {
	secret := bytes.Repeat([]byte{4}, 32)
	a := logicalAccount("a", "workspace", "user", "first@example.net")
	b := logicalAccount("b", "workspace", "user", "renamed@example.net")
	if _, err := NewIdentityMap(secret, []codex.LogicalAccount{a, b}); err == nil {
		t.Fatal("ambiguous local aliases for the same physical account")
	}
	b = logicalAccount("a", "other-workspace", "user", "first@example.net")
	if _, err := NewIdentityMap(secret, []codex.LogicalAccount{a, b}); err == nil {
		t.Fatal("local key must not resolve to two physical accounts")
	}
	if _, err := NewIdentityMap(secret[:16], []codex.LogicalAccount{a}); err == nil {
		t.Fatal("short portfolio key accepted")
	}
	if _, err := NewIdentityMap(secret, []codex.LogicalAccount{{Key: "weak"}}); err == nil {
		t.Fatal("no usable identities")
	}
}

func TestReducedRosterRequiresCompleteInventory(t *testing.T) {
	secret := bytes.Repeat([]byte{7}, 32)
	wanted := logicalAccount("kept", "workspace", "kept-user", "")
	removed := logicalAccount("removed", "workspace", "removed-user", "")
	full, err := NewIdentityMap(secret, []codex.LogicalAccount{wanted, removed})
	if err != nil {
		t.Fatal(err)
	}
	kept, _ := full.Account(wanted.Key)
	old, _ := full.Account(removed.Key)
	for _, tc := range []struct {
		name        string
		status      codex.ExternalSourceStatus
		wantReduced bool
	}{
		{"healthy", codex.ExternalSourceStatus{}, true},
		{"optional absent", codex.ExternalSourceStatus{ErrorCode: "external_not_available", OptionalAbsent: true}, true},
		{"degraded", codex.ExternalSourceStatus{ErrorCode: "fetch_error"}, false},
		{"broken topology", codex.ExternalSourceStatus{TopologyInvalid: true}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, err := NewInventoryIdentityMap(secret, codex.Inventory{Accounts: []codex.LogicalAccount{wanted}, ExternalSources: []codex.ExternalSourceStatus{tc.status}})
			if err != nil {
				t.Fatal(err)
			}
			if !m.MatchesRoster([]string{kept}) {
				t.Fatal("an existing exact roster must still work")
			}
			got := m.ReducedRoster([]string{kept, old})
			if got != nil && (len(got) != 1 || got[0] != kept) || (got != nil) != tc.wantReduced {
				t.Fatalf("reduced roster = %v, want attestation: %t", got, tc.wantReduced)
			}
		})
	}
}
