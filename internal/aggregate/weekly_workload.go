package aggregate

import (
	"maps"
	"math"
	"slices"

	"github.com/jacobcxdev/cq/internal/quota"
)

// ResetWorkload is one class of demand in weighted weekly percentage points
// per second. Eligibility is explicit: an empty set cannot be served.
type ResetWorkload = quota.DemandHintWorkload

type resetWorkloadMix struct {
	workloads              []ResetWorkload
	classifiedWeeklyDemand float64
}

func setResetWorkloads(state *simulationState, workloads []ResetWorkload) bool {
	mix, ok := normaliseResetWorkloads(state.accounts, workloads)
	if ok && len(workloads) > 0 {
		state.resetWorkloadMix = mix
		state.totalDemand[quota.Window7Day] = mix.classifiedWeeklyDemand
	}
	return ok
}

func normaliseResetWorkloads(accounts map[string]simulationAccount, workloads []ResetWorkload) (resetWorkloadMix, bool) {
	if len(workloads) == 0 {
		return resetWorkloadMix{}, true
	}
	var total float64
	classes := make([]ResetWorkload, 0, len(workloads))
	for _, class := range workloads {
		if !finiteInRange(class.BurnUnitsPerS, 0, math.MaxFloat64) {
			return resetWorkloadMix{}, false
		}
		keys := slices.Clone(class.EligibleAccounts)
		slices.Sort(keys)
		keys = slices.Compact(keys)
		for _, key := range keys {
			account, ok := accounts[key]
			if !ok {
				return resetWorkloadMix{}, false
			}
			if _, ok := account.windows[quota.Window7Day]; !ok {
				return resetWorkloadMix{}, false
			}
		}
		class.EligibleAccounts = keys
		classes = append(classes, class)
		total += class.BurnUnitsPerS
	}
	if !finiteInRange(total, 0, math.MaxFloat64) {
		return resetWorkloadMix{}, false
	}
	return resetWorkloadMix{workloads: classes, classifiedWeeklyDemand: total}, true
}

func (mix resetWorkloadMix) accountShare(key string, exclusive bool) float64 {
	if len(mix.workloads) == 0 {
		if exclusive {
			return 0
		}
		return 1
	}
	if mix.classifiedWeeklyDemand == 0 {
		return 0
	}
	var demand float64
	for _, class := range mix.workloads {
		if (!exclusive || len(class.EligibleAccounts) == 1) && slices.Contains(class.EligibleAccounts, key) {
			demand += class.BurnUnitsPerS
		}
	}
	return demand / mix.classifiedWeeklyDemand
}

type simulationAllocation struct {
	preferred       string
	multiplier      float64
	classFraction   map[string]float64
	blockedFraction float64
}

// Assign each class once. A portable turn follows the preferred route when
// eligible. Otherwise it shares eligible capacity according to account weight.
func allocateResetDemand(state simulationState) simulationAllocation {
	targets := simulationSpendPriorities(state)
	result := simulationAllocation{}
	if len(targets) > 0 {
		result.preferred = targets[0].Account
		result.multiplier = state.accounts[result.preferred].multiplier
	} else {
		result.multiplier = simulationActiveMultiplier(state)
	}
	if len(state.workloads) == 0 {
		if result.multiplier == 0 {
			result.blockedFraction = 1
		}
		return result
	}
	result.classFraction = make(map[string]float64)
	if state.classifiedWeeklyDemand == 0 {
		result.blockedFraction = blockedResetDemandShare(state)
		return result
	}
classes:
	for _, class := range state.workloads {
		share := class.BurnUnitsPerS / state.classifiedWeeklyDemand
		for _, target := range targets {
			if slices.Contains(class.EligibleAccounts, target.Account) {
				result.classFraction[target.Account] += share
				continue classes
			}
		}
		capacity := activeWorkloadMultiplier(state, class)
		if capacity == 0 {
			result.blockedFraction += share
			continue
		}
		for _, key := range class.EligibleAccounts {
			account := state.accounts[key]
			if simulationAccountAvailable(account) {
				result.classFraction[key] += share * account.multiplier / capacity
			}
		}
	}
	return result
}

func (a simulationAllocation) burnRate(state simulationState, account simulationAccount, window quota.WindowName) float64 {
	if a.classFraction != nil {
		return resetSimulationDemand(state, window) * a.classFraction[account.key] / account.multiplier
	}
	if a.multiplier == 0 || (a.preferred != "" && a.preferred != account.key) || !simulationAccountAvailable(account) {
		return 0
	}
	return resetSimulationDemand(state, window) / a.multiplier
}

// A workload is blocked if all its eligible accounts are gated. Other
// workloads in the same physical portfolio can continue to run.
func activeWorkloadMultiplier(state simulationState, class ResetWorkload) float64 {
	var capacity float64
	for _, key := range class.EligibleAccounts {
		account := state.accounts[key]
		if simulationAccountAvailable(account) {
			capacity += account.multiplier
		}
	}
	return capacity
}

func blockedResetDemandShare(state simulationState) float64 {
	if len(state.workloads) == 0 {
		if simulationActiveMultiplier(state) == 0 {
			return 1
		}
		return 0
	}
	if state.classifiedWeeklyDemand == 0 {
		// A later phase can have positive demand without an observed class mix.
		if state.totalDemand[quota.Window7Day] > 0 {
			return 1
		}
		return 0
	}
	var blocked float64
	for _, class := range state.workloads {
		if activeWorkloadMultiplier(state, class) == 0 {
			blocked += class.BurnUnitsPerS
		}
	}
	return blocked / state.classifiedWeeklyDemand
}

func creditsForBlockedDemand(state simulationState, credits []simulationCredit) []simulationCredit {
	if len(state.workloads) == 0 {
		return credits
	}
	return slices.DeleteFunc(credits, func(c simulationCredit) bool {
		for _, class := range state.workloads {
			if class.BurnUnitsPerS > 0 && slices.Contains(class.EligibleAccounts, c.accountKey) && activeWorkloadMultiplier(state, class) == 0 {
				return false
			}
		}
		return true
	})
}

func releasedReserveBurnRate(state simulationState, account simulationAccount, name quota.WindowName) float64 {
	released := cloneSimulationAccount(account)
	w := released.windows[name]
	w.reserveReleased = true
	released.windows[name] = w
	if !simulationAccountAvailable(released) {
		return 0
	}
	if len(state.workloads) > 0 {
		state.accounts = maps.Clone(state.accounts)
		state.accounts[account.key] = released
		return allocateResetDemand(state).burnRate(state, released, name)
	}
	multiplier := simulationActiveMultiplier(state)
	if !simulationAccountAvailable(account) {
		multiplier += account.multiplier
	}
	return resetSimulationDemand(state, name) / multiplier
}
