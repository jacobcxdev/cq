package main

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/jacobcxdev/cq/internal/keyring"
	codexprov "github.com/jacobcxdev/cq/internal/provider/codex"
	"github.com/jacobcxdev/cq/internal/proxy"
)

func TestWindowsStandaloneCallerUsesExactSystemCredential(t *testing.T) {
	for _, systemPresent := range []bool{true, false} {
		name := "system and broken secondary"
		if !systemPresent {
			name = "secondary cannot replace missing system"
		}
		t.Run(name, func(t *testing.T) {
			identity := codexprov.AccountIdentity{AccountID: "account-id", UserID: "user-id"}
			account := codexprov.LogicalAccount{
				Key: "account", Identity: identity, Active: systemPresent, Routable: true,
				Candidates: []codexprov.CredentialCandidate{
					{Ref: codexprov.CandidateRef{AccountKey: "account", CandidateID: "managed"}, Revision: "managed-revision", Source: codexprov.SourceManaged, Routable: true},
					{Ref: codexprov.CandidateRef{AccountKey: "account", CandidateID: "external"}, Revision: "external-revision", Source: codexprov.SourceExternal, Routable: true},
				},
			}
			if systemPresent {
				account.Candidates = append(account.Candidates, codexprov.CredentialCandidate{
					Ref: codexprov.CandidateRef{AccountKey: "account", CandidateID: "system"}, Revision: "system-revision", Source: codexprov.SourceSystem, Routable: true,
				})
			}
			inventory := codexprov.Inventory{Accounts: []codexprov.LogicalAccount{account}}
			var resolved []codexprov.CredentialSource
			resolver := runtimeSupervisorCallerResolver(func(_ context.Context, planned codexprov.PlannedCandidate) (codexprov.CredentialMaterial, error) {
				resolved = append(resolved, planned.Source)
				if planned.Source != codexprov.SourceSystem {
					return codexprov.CredentialMaterial{}, errors.New("secondary resolver unavailable")
				}
				return codexprov.CredentialMaterial{
					AccessToken: "system-bearer", AccountID: identity.AccountID, IDToken: registryCredentialJWT(identity),
				}, nil
			})
			claude := []keyring.ClaudeOAuth{{AccessToken: "claude-bearer", AccountUUID: "claude-account"}}
			credentials, err := standaloneSystemCallerCredentials(context.Background(), &proxy.Config{LocalToken: "local-bearer"}, claude, inventory,
				runtimeSupervisorCallerInventory(func(context.Context) (codexprov.Inventory, error) { return inventory, nil }), resolver)
			if err != nil {
				t.Fatal(err)
			}
			var wantSources []codexprov.CredentialSource
			want := []proxy.NormalCallerCredentialV1{
				{Domain: proxy.NormalCallerLocal, Bearer: "local-bearer", SubjectID: "local-owner"},
				{Domain: proxy.NormalCallerClaude, Bearer: "claude-bearer", SubjectID: "claude-account"},
			}
			if systemPresent {
				wantSources = append(wantSources, codexprov.SourceSystem)
				want = append(want, proxy.NormalCallerCredentialV1{Domain: proxy.NormalCallerCodex, Bearer: "system-bearer", SubjectID: "account\x00system\x00system-revision"})
			}
			if !slices.Equal(credentials, want) || !slices.Equal(resolved, wantSources) {
				t.Fatalf("listed %d caller credentials, resolved sources %v, want %d, %v", len(credentials), resolved, len(want), wantSources)
			}
			if !slices.Equal(inventory.Accounts[0].Candidates, account.Candidates) || inventory.Accounts[0].Candidates[0].Source != codexprov.SourceManaged {
				t.Fatal("caller projection changed routing inventory")
			}
		})
	}
}
