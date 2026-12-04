package proxy

import (
	"time"

	codex "github.com/jacobcxdev/cq/internal/provider/codex"
)

type codexOverloadedRoute struct {
	lane    LaneKey
	account codex.AccountKey
	model   string
}

func (l *CodexCapacityLedger) observeRouteOverload(lane LaneKey, choice RouteChoice, deadline time.Time) {
	if l == nil || lane.validate() != nil || choice.AccountKey == "" || choice.EffectiveModel == "" {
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
	key := codexOverloadedRoute{lane, choice.AccountKey, ParseModel(choice.EffectiveModel)}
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

func (l *CodexCapacityLedger) preferRouteWithoutOverload(lane LaneKey, plan *CodexRoutePlan, candidates []CodexRoutePolicyCandidate, now time.Time) {
	if l == nil || lane == (LaneKey{}) || len(plan.choices) < 2 {
		return
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	first := plan.choices[0]
	model := ParseModel(first.EffectiveModel)
	if !l.overloadedRoutes[codexOverloadedRoute{lane, first.AccountKey, model}].After(now) {
		return
	}
	for index, choice := range plan.choices[1:] {
		if l.overloadedRoutes[codexOverloadedRoute{lane, choice.AccountKey, model}].After(now) {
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
			return
		}
	}
}
