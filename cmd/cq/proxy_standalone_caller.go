package main

import (
	"context"

	"github.com/jacobcxdev/cq/internal/keyring"
	codexprov "github.com/jacobcxdev/cq/internal/provider/codex"
	"github.com/jacobcxdev/cq/internal/proxy"
)

func standaloneSystemCallerCredentials(ctx context.Context, cfg *proxy.Config, claudeAccounts []keyring.ClaudeOAuth, inventory codexprov.Inventory, source codexprov.CredentialInventory, secrets codexprov.ExactSecretResolver) ([]proxy.NormalCallerCredentialV1, error) {
	// The installed Windows client authenticates with its system credential.
	// Managed and external credentials belong to upstream dispatch, even when
	// they share the system credential's logical account.
	var systemAccounts []codexprov.LogicalAccount
	for _, account := range inventory.Accounts {
		var systemCandidates []codexprov.CredentialCandidate
		for _, candidate := range account.Candidates {
			if candidate.Source == codexprov.SourceSystem && candidate.Routable && !candidate.DispatchBlocked {
				systemCandidates = append(systemCandidates, candidate)
			}
		}
		if len(systemCandidates) != 0 {
			account.Candidates = systemCandidates
			systemAccounts = append(systemAccounts, account)
		}
	}
	inventory.Accounts = systemAccounts
	return normalCallerCredentialsFromInventory(ctx, cfg, claudeAccounts, inventory, source, secrets)
}
