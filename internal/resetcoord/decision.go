package resetcoord

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/jacobcxdev/cq/internal/provider/codex"
	"github.com/jacobcxdev/cq/internal/quota"
)

// EncodeDecision translates a local planner result into the shared wire view.
func (m *IdentityMap) EncodeDecision(p *quota.WeeklyPlan) (json.RawMessage, error) {
	mapped, err := remapDecision(p, func(account string) (string, bool) {
		return m.Account(codex.AccountKey(account))
	}, func(account, grant string) (string, error) {
		return m.Grant(codex.AccountKey(account), grant)
	})
	if err != nil {
		return nil, err
	}
	return EncodeCanonicalDecision(mapped)
}

// EncodeCanonicalDecision publishes a planner result already expressed in
// shared IDs. Private observations and per-account trajectories stay local.
func EncodeCanonicalDecision(p *quota.WeeklyPlan) (json.RawMessage, error) {
	if err := checkCanonicalDecision(p); err != nil {
		return nil, err
	}
	public := *p
	public.ScopeInputs, public.Expected = nil, nil
	return json.Marshal(&public)
}

// DecodeDecision restores local names for available accounts and grant IDs.
// Absent grant inventory leaves dates visible without inventing any raw grant
// identity. An unmatched physical account limits the scope and routing advice.
func (m *IdentityMap) DecodeDecision(raw json.RawMessage, grants map[codex.AccountKey][]string) (*quota.WeeklyPlan, error) {
	var p quota.WeeklyPlan
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, errors.New("invalid shared weekly decision")
	}
	if err := checkCanonicalDecision(&p); err != nil {
		return nil, err
	}
	missing := false
	mapped, err := remapDecision(&p, func(account string) (string, bool) {
		local, found := m.LocalAccount(account)
		if !found {
			missing = true
			// Retain portfolio membership so a local subset cannot impersonate
			// the full scope. This value cannot match a local route key.
			return "shared:" + account, true
		}
		return string(local), true
	}, func(account, grant string) (string, error) {
		local, found := m.LocalAccount(account)
		if !found {
			return "", nil
		}
		id, _ := m.LocalGrant(local, grant, grants[local])
		return id, nil
	})
	if err != nil {
		return nil, err
	}
	if strings.HasPrefix(mapped.CreditAccount, "shared:") {
		mapped.CreditAccount, mapped.CreditAt, mapped.CreditExpiry = "", time.Time{}, time.Time{}
		mapped.CreditPaceTargets, mapped.NextPace = nil, nil
	}
	if strings.HasPrefix(mapped.PinnedCreditAccount, "shared:") {
		mapped.PinnedCreditAccount, mapped.PinnedCreditAt = "", time.Time{}
	}
	if missing {
		mapped.LimitedScope = true
		if strings.HasPrefix(mapped.PriorityAccount, "shared:") {
			mapped.PriorityAccount, mapped.PriorityUntil, mapped.PriorityResetAt, mapped.PriorityNatural = "", time.Time{}, time.Time{}, false
		}
		mapped.RoutePriorities = slices.DeleteFunc(mapped.RoutePriorities, func(route quota.WeeklyRouteTarget) bool {
			return strings.HasPrefix(route.Account, "shared:")
		})
	}
	return mapped, nil
}

func checkCanonicalDecision(p *quota.WeeklyPlan) error {
	_, err := remapDecision(p, func(account string) (string, bool) {
		return account, isCanonicalID(account)
	}, func(_, grant string) (string, error) {
		if !isCanonicalID(grant) {
			return "", errors.New("published reset grant has an invalid shared ID")
		}
		return grant, nil
	})
	return err
}

func remapDecision(p *quota.WeeklyPlan, mapAccount func(string) (string, bool), mapGrant func(string, string) (string, error)) (*quota.WeeklyPlan, error) {
	if p == nil || len(p.Accounts) == 0 || p.AsOf.IsZero() || !p.Until.After(p.AsOf) {
		return nil, errors.New("shared weekly decision lacks accounts or a valid interval")
	}
	translated := *p
	translated.ScopeInputs, translated.Expected = nil, nil
	translated.Accounts = make([]string, 0, len(p.Accounts))
	translated.ResetAt = make(map[string]time.Time, len(p.Accounts))
	accounts := make(map[string]string, len(p.Accounts))
	seen := make(map[string]bool, len(p.Accounts))
	for _, account := range p.Accounts {
		key, ok := mapAccount(account)
		resetAt := p.ResetAt[account]
		if !ok || key == "" || seen[key] || resetAt.IsZero() {
			return nil, errors.New("shared weekly decision has an unmapped or duplicate account or lacks an epoch")
		}
		accounts[account], seen[key] = key, true
		translated.Accounts = append(translated.Accounts, key)
		translated.ResetAt[key] = resetAt
	}
	translate := func(account string) (string, error) {
		if account != "" && accounts[account] == "" {
			return "", errors.New("shared weekly decision references an account outside its scope")
		}
		return accounts[account], nil
	}
	var err error
	if translated.PriorityAccount, err = translate(p.PriorityAccount); err != nil {
		return nil, err
	}
	if translated.CreditAccount, err = translate(p.CreditAccount); err != nil {
		return nil, err
	}
	if translated.PinnedCreditAccount, err = translate(p.PinnedCreditAccount); err != nil {
		return nil, err
	}
	for _, grant := range []struct {
		account, id string
		to          *string
	}{
		{p.CreditAccount, p.CreditID, &translated.CreditID},
		{p.PinnedCreditAccount, p.PinnedCreditID, &translated.PinnedCreditID},
	} {
		if grant.id == "" {
			continue
		}
		if grant.account == "" {
			return nil, errors.New("shared weekly decision has a credit without its account")
		}
		if *grant.to, err = mapGrant(grant.account, grant.id); err != nil {
			return nil, err
		}
	}
	translated.RoutePriorities = nil
	for _, route := range p.RoutePriorities {
		if route.Account == "" {
			return nil, errors.New("shared route priority lacks an account")
		}
		if route.Account, err = translate(route.Account); err != nil {
			return nil, err
		}
		translated.RoutePriorities = append(translated.RoutePriorities, route)
	}
	return &translated, nil
}

func isCanonicalID(id string) bool {
	if len(id) != 64 {
		return false
	}
	for _, c := range id {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
