package proxy

import (
	"slices"
	"time"

	codex "github.com/jacobcxdev/cq/internal/provider/codex"
)

type codexOverloadedRoute struct {
	account codex.AccountKey
	model   string
}

func (l *CodexCapacityLedger) routeIsOverloaded(account codex.AccountKey, model string) bool {
	now := l.now()
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.overloadedRoutes[codexOverloadedRoute{account: account, model: ParseModel(model)}].After(now)
}

func (l *CodexCapacityLedger) hasOverloadRecoveryQuota(account codex.AccountKey, choice RouteChoice) bool {
	if l == nil || len(choice.RequiredBuckets) == 0 || l.routeIsOverloaded(account, choice.EffectiveModel) {
		return false
	}
	for _, bucket := range choice.RequiredBuckets {
		if l.IncludedCapacity(account, bucket).State != CapacityPositive {
			return false
		}
	}
	return true
}

func (l *CodexCapacityLedger) observeRouteOverload(choice RouteChoice, deadline time.Time) {
	if l == nil || choice.AccountKey == "" || choice.EffectiveModel == "" {
		return
	}
	now := l.now()
	if deadline.IsZero() {
		deadline = now.Add(30 * time.Second)
	}
	if deadline.After(now.Add(10 * time.Minute)) {
		deadline = now.Add(10 * time.Minute)
	}
	if !deadline.After(now) {
		return
	}
	key := codexOverloadedRoute{account: choice.AccountKey, model: ParseModel(choice.EffectiveModel)}
	l.mu.Lock()
	defer l.mu.Unlock()
	for route, until := range l.overloadedRoutes {
		if !until.After(now) {
			delete(l.overloadedRoutes, route)
		}
	}
	if l.overloadedRoutes == nil {
		l.overloadedRoutes = make(map[codexOverloadedRoute]time.Time)
	}
	const maxOverloadedRoutes = 1024
	if existing, ok := l.overloadedRoutes[key]; ok {
		if !deadline.After(existing) {
			return
		}
	} else if len(l.overloadedRoutes) >= maxOverloadedRoutes {
		return
	}
	l.overloadedRoutes[key] = deadline
}

func (l *CodexCapacityLedger) preferRouteWithoutOverload(plan *CodexRoutePlan, candidates, allCandidates []CodexRoutePolicyCandidate, probeAccounts []codex.AccountKey, now time.Time) CodexRoutePolicyCandidate {
	if l == nil || len(plan.choices) == 0 {
		return CodexRoutePolicyCandidate{}
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	first := plan.choices[0]
	model := ParseModel(first.EffectiveModel)
	if !l.overloadedRoutes[codexOverloadedRoute{account: first.AccountKey, model: model}].After(now) {
		return CodexRoutePolicyCandidate{}
	}
	for index, choice := range plan.choices[1:] {
		if l.overloadedRoutes[codexOverloadedRoute{account: choice.AccountKey, model: model}].After(now) {
			continue
		}
		for _, candidate := range candidates {
			if candidate.Choice.AccountKey != choice.AccountKey || !codexFrozenDispatchPolicyCandidateEligible(candidate) ||
				!codexFrozenDispatchHasConfirmedQuota(candidate) || !codexRoutePolicyCompatibleWithFrozen(candidate.Choice, first) {
				continue
			}
			// All choices already share the frozen model and request requirements.
			copy(plan.choices[1:index+2], plan.choices[:index+1])
			plan.choices[0] = choice
			return CodexRoutePolicyCandidate{}
		}
	}
	// A past hard limit can outlive the reset when another account looks available.
	// Allow a fresh probe only with confirmed included quota for this exact route.
	var recovered CodexRoutePolicyCandidate
	for _, candidate := range allCandidates {
		account := candidate.Choice.AccountKey
		if !slices.Contains(probeAccounts, account) ||
			!codexFrozenDispatchPolicyCandidateEligible(candidate) ||
			!codexFrozenDispatchHasConfirmedQuota(candidate) ||
			slices.ContainsFunc(candidate.RequiredCapacity, func(view CapacityView) bool { return !view.Exact }) ||
			!codexRoutePolicyCompatibleWithFrozen(candidate.Choice, first) ||
			l.overloadedRoutes[codexOverloadedRoute{account: account, model: model}].After(now) {
			continue
		}
		if recovered.Choice.AccountKey == "" || codexRoutePolicyCandidateLess(candidate, recovered, "", "") {
			recovered = candidate
		}
	}
	return recovered
}
