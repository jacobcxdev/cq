package proxy

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/provider/codex"
	"github.com/jacobcxdev/cq/internal/quota"
)

func TestCodexSelector_DoesNotPreferSystemActive(t *testing.T) {
	sel := NewCodexSelector(func() []codex.CodexAccount {
		return []codex.CodexAccount{
			{Email: "inactive@test.com", AccessToken: "tok-1", IsActive: false},
			{Email: "active@test.com", AccessToken: "tok-2", IsActive: true, AccountID: "acct-2"},
		}
	}, nil)

	acct, err := sel.Select(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if acct.Email != "inactive@test.com" {
		t.Errorf("email = %q, want inactive@test.com", acct.Email)
	}
	if acct.AccessToken != "tok-1" {
		t.Errorf("token = %q, want tok-1", acct.AccessToken)
	}
}

func TestCodexSelectorPreservesSystemAccount(t *testing.T) {
	for _, inventoryBacked := range []bool{false, true} {
		for _, test := range []struct {
			name         string
			remaining    int
			advisoryZero bool
			unroutable   bool
			excluded     bool
			want         codex.AccountKey
		}{
			{name: "positive ordinary", remaining: 1, want: "ordinary"},
			{name: "unknown ordinary yields to positive system", remaining: -1, want: "system"},
			{name: "advisory zero yields to positive system", advisoryZero: true, want: "system"},
			{name: "exhausted ordinary", want: "system"},
			{name: "unroutable ordinary", remaining: 1, unroutable: true, want: "system"},
			{name: "excluded ordinary", remaining: 1, excluded: true, want: "system"},
		} {
			t.Run(fmt.Sprintf("inventory=%t/%s", inventoryBacked, test.name), func(t *testing.T) {
				now := time.Unix(1_700_000_000, 0)
				capacity := NewCodexCapacityLedger(func() time.Time { return now }, time.Hour)
				frozenDispatchObserveCapacity(t, capacity, "system", CapacityBucketBase, 99, now)
				if test.advisoryZero {
					capacity.ObserveQuotaSnapshot("ordinary", QuotaSnapshot{
						FetchedAt: now,
						Result: quota.Result{Status: quota.StatusExhausted, Windows: map[quota.WindowName]quota.Window{
							quota.Window7Day: {RemainingPct: 0, ResetAtUnix: now.Add(time.Hour).Unix()},
						}},
					})
				} else if test.remaining >= 0 {
					frozenDispatchObserveCapacity(t, capacity, "ordinary", CapacityBucketBase, test.remaining, now)
				}
				accounts := []codex.CodexAccount{
					{AccountKey: "system", AccessToken: "system-token", IsActive: true},
					{AccountKey: "ordinary", AccessToken: "ordinary-token"},
				}
				if test.unroutable {
					accounts[1].AccessToken = ""
				}
				selector := NewCodexSelector(func() []codex.CodexAccount { return accounts }, nil).(*codexSelector)
				if inventoryBacked {
					var inventory codex.Inventory
					for _, account := range accounts {
						logical := frozenDispatchTestLogicalAccount(account.AccountKey,
							frozenDispatchCandidate(account.AccountKey, "candidate", "revision", codex.SourceExternal, false, now.Add(time.Hour)))
						logical.Active = account.IsActive
						logical.Routable = account.AccessToken != ""
						inventory.Accounts = append(inventory.Accounts, logical)
					}
					selector = NewCodexInventorySelector(staticCredentialInventory{inventory: inventory}, nil).(*codexSelector)
				}
				selector.capacity = capacity
				var excluded []codex.SelectionExclusion
				if test.excluded {
					excluded = append(excluded, codex.SelectionExclusion{AccountKey: "ordinary"})
				}
				choice, err := selector.Choose(context.Background(), CodexRouteRequirements{RequestedModel: "gpt-5"}, excluded...)
				if err != nil {
					t.Fatal(err)
				}
				if choice.AccountKey != test.want {
					t.Fatalf("selected account = %q, want %q", choice.AccountKey, test.want)
				}
			})
		}
	}
}

func TestCodexSelectorPrioritisesExpiringWeeklyQuota(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	capacity := NewCodexCapacityLedger(func() time.Time { return now }, time.Hour)
	selector := newCodexSelectorWithCapacity(func() []codex.CodexAccount {
		return []codex.CodexAccount{
			{AccountKey: "later", AccessToken: "later-token"},
			{AccountKey: "next", AccessToken: "next-token", IsActive: true},
		}
	}, nil, capacity)
	for _, entry := range []struct {
		account   codex.AccountKey
		resetAt   time.Time
		remaining int
	}{
		{account: "later", resetAt: now.Add(6 * 24 * time.Hour), remaining: 89},
		{account: "next", resetAt: now.Add(3 * time.Hour), remaining: 28},
	} {
		capacity.ObserveQuotaSnapshot(entry.account, QuotaSnapshot{
			FetchedAt: now,
			Result: quota.Result{Windows: map[quota.WindowName]quota.Window{
				quota.Window7Day: {RemainingPct: entry.remaining, ResetAtUnix: entry.resetAt.Unix()},
			}},
		})
	}
	choice, err := selector.Choose(context.Background(), CodexRouteRequirements{RequestedModel: "gpt-5"})
	if err != nil {
		t.Fatal(err)
	}
	if choice.AccountKey != "next" {
		t.Fatalf("selected account = %q, want next", choice.AccountKey)
	}
}

func TestCodexSelector_FallsBackToFirstWithToken(t *testing.T) {
	sel := NewCodexSelector(func() []codex.CodexAccount {
		return []codex.CodexAccount{
			{Email: "a@test.com", AccessToken: "", IsActive: false},
			{Email: "b@test.com", AccessToken: "tok-b", IsActive: false},
		}
	}, nil)

	acct, err := sel.Select(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if acct.Email != "b@test.com" {
		t.Errorf("email = %q, want b@test.com", acct.Email)
	}
}

func TestCodexSelector_NoAccounts(t *testing.T) {
	sel := NewCodexSelector(func() []codex.CodexAccount {
		return nil
	}, nil)

	_, err := sel.Select(context.Background())
	if err == nil {
		t.Fatal("expected error for no accounts")
	}
}

func TestCodexInventorySelectorDoesNotReceiveCredentialMaterial(t *testing.T) {
	accountKey := codex.AccountKey("logical-account")
	inventory := staticCredentialInventory{inventory: codex.Inventory{Accounts: []codex.LogicalAccount{{
		Key:      accountKey,
		Identity: codex.AccountIdentity{AccountID: "account", UserID: "user", Email: "user@test.com", PlanType: "pro"},
		Routable: true,
		Candidates: []codex.CredentialCandidate{{
			Ref:        codex.CandidateRef{AccountKey: accountKey, CandidateID: "candidate"},
			Credential: codex.CodexAccount{AccessToken: "must-not-cross-boundary"},
			Routable:   true,
		}},
	}}}}
	chooser := NewCodexInventorySelector(inventory, nil)
	choice, err := chooser.Choose(context.Background(), CodexRouteRequirements{RequestedModel: "gpt-5.4"})
	if err != nil {
		t.Fatal(err)
	}
	if choice.AccountKey != accountKey {
		t.Fatalf("choice = %+v", choice)
	}
	routeAccounts, err := chooser.(*codexSelector).routeAccounts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(routeAccounts) != 1 || routeAccounts[0].accountID != "account" {
		t.Fatalf("route inventory received credential material: %+v", routeAccounts)
	}
}

func TestCodexInventorySelectorSkipsIncompleteStrongIdentity(t *testing.T) {
	weakKey := codex.AccountKey("weak-account")
	strongKey := codex.AccountKey("strong-account")
	inventory := staticCredentialInventory{inventory: codex.Inventory{Accounts: []codex.LogicalAccount{
		{
			Key: weakKey, Identity: codex.AccountIdentity{AccountID: "weak"}, Routable: true,
			Candidates: []codex.CredentialCandidate{{
				Ref: codex.CandidateRef{AccountKey: weakKey, CandidateID: "weak-candidate"}, Routable: true,
			}},
		},
		{
			Key: strongKey, Identity: codex.AccountIdentity{AccountID: "strong", UserID: "user"}, Routable: true,
			Candidates: []codex.CredentialCandidate{{
				Ref: codex.CandidateRef{AccountKey: strongKey, CandidateID: "strong-candidate"}, Routable: true,
			}},
		},
	}}}
	chooser := NewCodexInventorySelector(inventory, nil)
	choice, err := chooser.Choose(context.Background(), CodexRouteRequirements{RequestedModel: "gpt-5.4"})
	if err != nil {
		t.Fatal(err)
	}
	if choice.AccountKey != strongKey {
		t.Fatalf("selected account = %q, want complete strong identity %q", choice.AccountKey, strongKey)
	}
}

func TestCodexInventorySelectorSkipsUnroutableCandidate(t *testing.T) {
	accountKey := codex.AccountKey("logical-account")
	inventory := staticCredentialInventory{inventory: codex.Inventory{Accounts: []codex.LogicalAccount{{
		Key: accountKey, Identity: codex.AccountIdentity{AccountID: "account", UserID: "user"}, Routable: true,
		Candidates: []codex.CredentialCandidate{
			{Ref: codex.CandidateRef{AccountKey: accountKey, CandidateID: "unroutable"}},
			{Ref: codex.CandidateRef{AccountKey: accountKey, CandidateID: "ready"}, Routable: true},
		},
	}}}}
	chooser := NewCodexInventorySelector(inventory, nil)
	accounts, err := chooser.(*codexSelector).routeAccounts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(accounts) != 1 || accounts[0].candidateID != "ready" {
		t.Fatalf("route accounts = %+v", accounts)
	}
}

func TestCodexSelector_NoValidTokens(t *testing.T) {
	sel := NewCodexSelector(func() []codex.CodexAccount {
		return []codex.CodexAccount{
			{Email: "a@test.com", AccessToken: "", IsActive: true},
		}
	}, nil)

	_, err := sel.Select(context.Background())
	if err == nil {
		t.Fatal("expected error for no valid tokens")
	}
}

func TestCodexSelector_ReturnsCopy(t *testing.T) {
	accounts := []codex.CodexAccount{
		{Email: "a@test.com", AccessToken: "tok", IsActive: true},
	}
	sel := NewCodexSelector(func() []codex.CodexAccount {
		return accounts
	}, nil)

	acct, err := sel.Select(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	// Mutate returned account — should not affect source.
	acct.AccessToken = "mutated"
	if accounts[0].AccessToken == "mutated" {
		t.Error("selector returned reference instead of copy")
	}
}

func TestCodexSelector_ExcludeByAccountKey(t *testing.T) {
	sel := NewCodexSelector(func() []codex.CodexAccount {
		return []codex.CodexAccount{
			{AccountKey: "account-a", Email: "a@test.com", AccessToken: "tok-a", IsActive: true},
			{AccountKey: "account-b", Email: "b@test.com", AccessToken: "tok-b", IsActive: false},
		}
	}, nil)

	acct, err := sel.Select(context.Background(), codex.SelectionExclusion{AccountKey: "account-a"})
	if err != nil {
		t.Fatal(err)
	}
	if acct.Email != "b@test.com" {
		t.Errorf("email = %q, want b@test.com", acct.Email)
	}
}

func TestCodexSelector_ExcludeByCandidateID(t *testing.T) {
	sel := NewCodexSelector(func() []codex.CodexAccount {
		return []codex.CodexAccount{
			{AccountKey: "account-a", CandidateID: "candidate-a", Email: "a@test.com", AccessToken: "tok-a", AccountID: "acct-1", IsActive: true},
			{AccountKey: "account-b", CandidateID: "candidate-b", Email: "b@test.com", AccessToken: "tok-b", AccountID: "acct-2", IsActive: false},
		}
	}, nil)

	acct, err := sel.Select(context.Background(), codex.SelectionExclusion{CandidateID: "candidate-a"})
	if err != nil {
		t.Fatal(err)
	}
	if acct.Email != "b@test.com" {
		t.Errorf("email = %q, want b@test.com", acct.Email)
	}
}

func TestCodexSelector_ExclusionDoesNotUseEmailAlias(t *testing.T) {
	sel := NewCodexSelector(func() []codex.CodexAccount {
		return []codex.CodexAccount{
			{AccountKey: "account-a", Email: "same@test.com", AccessToken: "tok-a", IsActive: true},
			{AccountKey: "account-b", Email: "same@test.com", AccessToken: "tok-b", IsActive: false},
		}
	}, nil)

	acct, err := sel.Select(context.Background(), codex.SelectionExclusion{AccountKey: "account-a"})
	if err != nil {
		t.Fatal(err)
	}
	if acct.AccountKey != "account-b" {
		t.Errorf("account key = %q, want account-b", acct.AccountKey)
	}
}

func TestCodexSelector_ExcludeAll(t *testing.T) {
	sel := NewCodexSelector(func() []codex.CodexAccount {
		return []codex.CodexAccount{
			{AccountKey: "account-a", Email: "a@test.com", AccessToken: "tok-a", IsActive: true},
		}
	}, nil)

	_, err := sel.Select(context.Background(), codex.SelectionExclusion{AccountKey: "account-a"})
	if err == nil {
		t.Fatal("expected error when all accounts are excluded")
	}
}

func TestCodexSelector_PrefersPositiveOverAdvisoryZero(t *testing.T) {
	now := time.Now()
	quotaReader := stubQuotaReader{
		"dead": {Result: quota.Result{Windows: map[quota.WindowName]quota.Window{quota.Window5Hour: {RemainingPct: 0}}}, FetchedAt: now},
		"live": {Result: quota.Result{Windows: map[quota.WindowName]quota.Window{quota.Window5Hour: {RemainingPct: 42}}}, FetchedAt: now},
	}
	sel := NewCodexSelector(func() []codex.CodexAccount {
		return []codex.CodexAccount{
			{AccountID: "dead", Email: "dead@test.com", AccessToken: "t1", IsActive: true},
			{AccountID: "live", Email: "live@test.com", AccessToken: "t2"},
		}
	}, quotaReader)

	acct, err := sel.Select(context.Background())
	if err != nil {
		t.Fatalf("Select error: %v", err)
	}
	if acct == nil || acct.Email != "live@test.com" {
		t.Fatalf("got %+v, want live@test.com", acct)
	}
}

func TestCodexSelector_PrefersHigherQuotaOverActiveLowQuota(t *testing.T) {
	now := time.Now()
	quotaReader := stubQuotaReader{
		"low":  {Result: quota.Result{Windows: map[quota.WindowName]quota.Window{quota.Window5Hour: {RemainingPct: 5}}}, FetchedAt: now},
		"high": {Result: quota.Result{Windows: map[quota.WindowName]quota.Window{quota.Window5Hour: {RemainingPct: 80}}}, FetchedAt: now},
	}
	sel := NewCodexSelector(func() []codex.CodexAccount {
		return []codex.CodexAccount{
			{AccountID: "low", Email: "low@test.com", AccessToken: "t1", IsActive: true},
			{AccountID: "high", Email: "high@test.com", AccessToken: "t2", IsActive: false},
		}
	}, quotaReader)

	acct, err := sel.Select(context.Background())
	if err != nil {
		t.Fatalf("Select error: %v", err)
	}
	if acct == nil || acct.Email != "high@test.com" {
		t.Fatalf("got %+v, want high@test.com", acct)
	}
}

func TestCodexSelector_KeepsAdvisoryZeroAccountsEligible(t *testing.T) {
	now := time.Now()
	quotaReader := stubQuotaReader{
		"dead-a": {Result: quota.Result{Windows: map[quota.WindowName]quota.Window{quota.Window5Hour: {RemainingPct: 0}}}, FetchedAt: now},
		"dead-b": {Result: quota.Result{Windows: map[quota.WindowName]quota.Window{quota.Window5Hour: {RemainingPct: 0}}}, FetchedAt: now},
	}
	sel := NewCodexSelector(func() []codex.CodexAccount {
		return []codex.CodexAccount{
			{AccountID: "dead-a", Email: "a@test.com", AccessToken: "t1"},
			{AccountID: "dead-b", Email: "b@test.com", AccessToken: "t2"},
		}
	}, quotaReader)

	acct, err := sel.Select(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if acct == nil || acct.Email != "a@test.com" {
		t.Fatalf("account = %+v, want stable first advisory account", acct)
	}
}

func TestCodexAccountIdentityNeverFallsBackToAccessToken(t *testing.T) {
	acct := &codex.CodexAccount{AccessToken: "synthetic-secret-token"}
	if got := codexAcctIdentifier(acct); got != "" {
		t.Fatalf("codexAcctIdentifier = %q, want empty", got)
	}
	if got := codexAccountHint(acct); got != "" {
		t.Fatalf("codexAccountHint = %q, want empty", got)
	}
}

func TestCodexSelector_SelectsAccountWithNoWindowData(t *testing.T) {
	// An account whose quota snapshot has no windows returns MinRemainingPct()==-1.
	// This means "no data yet", not "exhausted". The selector must treat it as
	// eligible, not skip it.
	quotaReader := stubQuotaReader{
		"acct": {Result: quota.Result{Windows: nil}},
	}
	sel := NewCodexSelector(func() []codex.CodexAccount {
		return []codex.CodexAccount{
			{AccountID: "acct", Email: "a@test.com", AccessToken: "tok", IsActive: true},
		}
	}, quotaReader)

	acct, err := sel.Select(context.Background())
	if err != nil {
		t.Fatalf("Select error: %v (account with no window data should be eligible)", err)
	}
	if acct == nil || acct.Email != "a@test.com" {
		t.Fatalf("got %+v, want a@test.com", acct)
	}
}

// TestCodexSelector_StaleZeroPercentSnapshotIsEligible verifies that a stale
// zero-percent quota snapshot is NOT treated as confirmed-exhausted: the account
// must still be eligible for selection because the data is too old to trust.
func TestCodexSelector_StaleZeroPercentSnapshotIsEligible(t *testing.T) {
	// Snapshot with 0% remaining, but FetchedAt is 10 minutes ago (stale).
	staleTime := time.Now().Add(-10 * time.Minute)
	quotaReader := stubQuotaReader{
		"acct": {
			Result:    quota.Result{Windows: map[quota.WindowName]quota.Window{quota.Window5Hour: {RemainingPct: 0}}},
			FetchedAt: staleTime,
		},
	}
	sel := NewCodexSelector(func() []codex.CodexAccount {
		return []codex.CodexAccount{
			{AccountID: "acct", Email: "a@test.com", AccessToken: "tok", IsActive: true},
		}
	}, quotaReader)

	acct, err := sel.Select(context.Background())
	if err != nil {
		t.Fatalf("Select error: %v (stale zero-pct snapshot should be treated as eligible)", err)
	}
	if acct == nil || acct.Email != "a@test.com" {
		t.Fatalf("got %+v, want a@test.com", acct)
	}
}

func TestCodexSelector_PrefersProAccountForSparkModel(t *testing.T) {
	sel := NewCodexSelector(func() []codex.CodexAccount {
		return []codex.CodexAccount{
			{Email: "plus@test.com", AccessToken: "tok-plus", PlanType: "plus", IsActive: true},
			{Email: "pro@test.com", AccessToken: "tok-pro", PlanType: "pro", IsActive: false},
		}
	}, nil)

	acct, err := sel.Select(context.WithValue(context.Background(), codexModelContextKey{}, "gpt-5.3-codex-spark"))
	if err != nil {
		t.Fatal(err)
	}
	if acct.Email != "pro@test.com" {
		t.Fatalf("email = %q, want pro@test.com", acct.Email)
	}
}

func TestCodexSelector_PrefersProAccountForSparkVariant(t *testing.T) {
	sel := NewCodexSelector(func() []codex.CodexAccount {
		return []codex.CodexAccount{
			{Email: "plus@test.com", AccessToken: "tok-plus", PlanType: "plus", IsActive: true},
			{Email: "pro@test.com", AccessToken: "tok-pro", PlanType: "pro", IsActive: false},
		}
	}, nil)

	acct, err := sel.Select(context.WithValue(context.Background(), codexModelContextKey{}, "gpt-5.3-codex-spark-high"))
	if err != nil {
		t.Fatal(err)
	}
	if acct.Email != "pro@test.com" {
		t.Fatalf("email = %q, want pro@test.com", acct.Email)
	}
}

func TestCodexSelector_PrefersProAccountForSparkWithOneMSuffix(t *testing.T) {
	sel := NewCodexSelector(func() []codex.CodexAccount {
		return []codex.CodexAccount{
			{Email: "plus@test.com", AccessToken: "tok-plus", PlanType: "plus", IsActive: true},
			{Email: "pro@test.com", AccessToken: "tok-pro", PlanType: "pro", IsActive: false},
		}
	}, nil)

	acct, err := sel.Select(context.WithValue(context.Background(), codexModelContextKey{}, "gpt-5.3-codex-spark[1m]"))
	if err != nil {
		t.Fatal(err)
	}
	if acct.Email != "pro@test.com" {
		t.Fatalf("email = %q, want pro@test.com", acct.Email)
	}
}

func TestCodexSelector_UsesNonProAccountForNonSparkModel(t *testing.T) {
	sel := NewCodexSelector(func() []codex.CodexAccount {
		return []codex.CodexAccount{
			{Email: "plus@test.com", AccessToken: "tok-plus", PlanType: "plus", IsActive: false},
			{Email: "pro@test.com", AccessToken: "tok-pro", PlanType: "pro", IsActive: false},
		}
	}, nil)

	acct, err := sel.Select(context.WithValue(context.Background(), codexModelContextKey{}, "gpt-5.3-codex"))
	if err != nil {
		t.Fatal(err)
	}
	if acct.Email != "plus@test.com" {
		t.Fatalf("email = %q, want plus@test.com", acct.Email)
	}
}

func TestCodexSelector_PrefersNativeProForSparkModel(t *testing.T) {
	sel := NewCodexSelector(func() []codex.CodexAccount {
		return []codex.CodexAccount{
			{Email: "pro@test.com", AccessToken: "tok-pro", PlanType: "pro", IsActive: false},
			{Email: "plus@test.com", AccessToken: "tok-plus", PlanType: "plus", IsActive: false},
		}
	}, nil)

	acct, err := sel.Select(context.WithValue(context.Background(), codexModelContextKey{}, "gpt-5.3-codex-spark"))
	if err != nil {
		t.Fatal(err)
	}
	if acct.Email != "pro@test.com" {
		t.Fatalf("email = %q, want pro@test.com", acct.Email)
	}
}

func TestCodexSelector_FallsBackToNonProWhenNoProAvailableForSparkModel(t *testing.T) {
	sel := NewCodexSelector(func() []codex.CodexAccount {
		return []codex.CodexAccount{
			{Email: "plus@test.com", AccessToken: "tok-plus", PlanType: "plus", IsActive: true},
		}
	}, nil)

	acct, err := sel.Select(context.WithValue(context.Background(), codexModelContextKey{}, "gpt-5.3-codex-spark"))
	if err != nil {
		t.Fatal(err)
	}
	if acct.Email != "plus@test.com" {
		t.Fatalf("email = %q, want plus@test.com", acct.Email)
	}
}

func TestCodexSelector_PrefersPositiveNonProOverAdvisoryZeroPro(t *testing.T) {
	now := time.Now()
	quotaReader := stubQuotaReader{
		"plus": {Result: quota.Result{Windows: map[quota.WindowName]quota.Window{quota.Window5Hour: {RemainingPct: 42}}}, FetchedAt: now},
		"pro":  {Result: quota.Result{Windows: map[quota.WindowName]quota.Window{quota.Window5Hour: {RemainingPct: 0}}}, FetchedAt: now},
	}
	sel := NewCodexSelector(func() []codex.CodexAccount {
		return []codex.CodexAccount{
			{AccountID: "plus", Email: "plus@test.com", AccessToken: "tok-plus", PlanType: "plus", IsActive: false},
			{AccountID: "pro", Email: "pro@test.com", AccessToken: "tok-pro", PlanType: "pro", IsActive: false},
		}
	}, quotaReader)

	acct, err := sel.Select(context.WithValue(context.Background(), codexModelContextKey{}, "gpt-5.3-codex-spark"))
	if err != nil {
		t.Fatal(err)
	}
	if acct.Email != "plus@test.com" {
		t.Fatalf("email = %q, want plus@test.com", acct.Email)
	}
}
