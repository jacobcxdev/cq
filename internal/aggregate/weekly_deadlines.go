package aggregate

import (
	"cmp"
	"math"
	"slices"
	"time"

	"github.com/jacobcxdev/cq/internal/quota"
)

// A credit expires before it can be claimed at the deadline itself. For a
// credit surviving a natural refill, prefer keeping that refill when its new
// allowance can still be drained by expiry. An earlier redemption is only a
// useful opportunity while the current allowance can be drained more easily.
func weeklyCreditDeadline(state simulationState, account simulationAccount, credit simulationCredit) time.Time {
	if !credit.supported || credit.fixedAt != nil || credit.expiresAt == nil || credit.grantedAt.After(state.now) ||
		!credit.expiresAt.After(state.now) || quota.KeepCreditForAnnouncedReset(state.now, state.globalResetAt, credit.expiresAt) {
		return time.Time{}
	}
	w, ok := account.windows[quota.Window7Day]
	if !ok || !w.resetAt.After(state.now) {
		return time.Time{}
	}
	if !credit.expiresAt.After(w.resetAt) {
		return *credit.expiresAt
	}
	after := credit.expiresAt.Sub(w.resetAt)
	if after >= w.period {
		// There is still an entire free weekly cycle in which to reconsider
		// the grant. Today's burn does not establish pressure this cycle.
		return time.Time{}
	}
	full := 100 * account.multiplier
	available := weeklyAccountWorkBetween(state, account.key, w.resetAt, w.resetAt.Add(after), false)
	before := weeklyAccountWorkBetween(state, account.key, state.now, w.resetAt, false)
	// Compare the required pace on each side against the work which can
	// actually reach this account there. A change of pool can invert them.
	if available > full || w.remaining*account.multiplier*available >= full*before {
		return time.Time{}
	}
	return w.resetAt
}

func weeklyAccountWorkBetween(state simulationState, key string, from, until time.Time, exclusive bool) float64 {
	var points float64
	for mix, total := range weeklyDemandIntervals(state, from, until) {
		points += total * mix.accountShare(key, exclusive)
	}
	return points
}

type weeklyDrain struct {
	account string
	credit  string
	by      time.Time
	units   float64
}

func weeklyDrains(state simulationState) []weeklyDrain {
	var drains []weeklyDrain
	for _, c := range state.credits {
		account := state.accounts[c.accountKey]
		if by := weeklyCreditDeadline(state, account, c); !by.IsZero() {
			drains = append(drains, weeklyDrain{account: account.key, credit: c.id, by: by})
		}
	}
	slices.SortFunc(drains, func(a, b weeklyDrain) int {
		if n := quota.CompareSpendDeadlines(a.by, b.by); n != 0 {
			return n
		}
		if a.account < b.account {
			return -1
		}
		if a.account > b.account {
			return 1
		}
		return cmp.Compare(a.credit, b.credit)
	})
	counted := make(map[string]bool)
	for i, d := range drains {
		account := state.accounts[d.account]
		points := 100.0
		if !counted[d.account] {
			points = account.windows[quota.Window7Day].remaining
			counted[d.account] = true
		}
		drains[i].units = points * account.multiplier
	}
	return drains
}

// Pick a portable destination among accounts with the same deadline. Work
// exclusive to one account will reach it without borrowing portable demand.
func smallerWeeklyDrain(state simulationState, a, b simulationAccount, by time.Time) bool {
	remaining := func(account simulationAccount) (needsPortable bool, units float64) {
		units = account.windows[quota.Window7Day].remaining * account.multiplier
		exclusiveWork := weeklyAccountWorkBetween(state, account.key, state.now, by, true)
		return units >= exclusiveWork, units
	}
	needsA, aUnits := remaining(a)
	needsB, bUnits := remaining(b)
	if needsA != needsB {
		return needsA
	}
	if aUnits != bUnits {
		return aUnits < bUnits
	}
	return quota.CreditSpendTieBefore(a.key, b.key, a.systemAccount, b.systemAccount)
}

func weeklyDeadlineAdvice(state simulationState) (account string, deadline time.Time, targetPct int, shortfall float64) {
	drains := weeklyDrains(state)
	if len(drains) == 0 {
		return
	}
	targetPct, shortfall = weeklyDrainAdvice(state, drains)
	deadline = drains[0].by
	// Report the earliest deadline that actually requires the portfolio rate.
	// The next account to route can have an earlier, easier commitment.
	if targetPct != 100 && !deadline.Equal(drains[len(drains)-1].by) {
		deadline = drains[len(drains)-1].by
		for i := 1; i < len(drains); i++ {
			if drains[i].by.Equal(drains[i-1].by) {
				continue
			}
			if required, _ := weeklyDrainAdvice(state, drains[:i]); required == targetPct {
				deadline = drains[i-1].by
				break
			}
		}
	}
	for _, d := range drains {
		a := state.accounts[d.account]
		if d.by.Equal(deadline) && simulationAccountAvailable(a) &&
			(account == "" || smallerWeeklyDrain(state, a, state.accounts[account], deadline)) {
			account = a.key
		}
	}
	return
}

func weeklyDrainAdvice(state simulationState, drains []weeklyDrain) (targetPct int, shortfall float64) {
	budget := newWeeklyDrainBudget(state, drains)
	missing := budget.shortfall
	for _, a := range state.accounts {
		w := a.windows[quota.Window7Day]
		if _, short := a.windows[quota.Window5Hour]; short || w.reservePct > 0 || !w.resetAt.After(drains[len(drains)-1].by) {
			// Short windows, reserves, and neighbouring free refill priorities
			// constrain delivered work. Replay routing at the proposed pace.
			missing = func(pct int, strict bool) float64 { return gatedWeeklyShortfall(state, drains, pct, strict) }
			break
		}
	}
	shortfall = missing(100, false)
	if missing(100, true) == 0 {
		return 100, shortfall
	}
	for _, d := range drains {
		if d.units > 0 && weeklyAccountWorkBetween(state, d.account, state.now, d.by, false) <= 0 {
			return 0, shortfall
		}
	}
	lower, upper := 100, 200
	if !shortWindowsCanCoverDrains(state, drains) {
		return 0, shortfall
	}
	for missing(upper, true) > 0 {
		if upper > math.MaxInt/2 {
			return 0, shortfall
		}
		lower, upper = upper, upper*2
	}
	for upper-lower > 1 {
		mid := lower + (upper-lower)/2
		if missing(mid, true) == 0 {
			upper = mid
		} else {
			lower = mid
		}
	}
	return upper, shortfall
}

// Scaling the workload cannot increase how many weekly points fit into one
// short allowance. Count every possible refill optimistically before raising
// the pace; a shortfall even at this bound has no feasible target percentage.
func shortWindowsCanCoverDrains(state simulationState, drains []weeklyDrain) bool {
	shortRate := state.totalDemand[quota.Window5Hour]
	needed := make(map[string]float64)
	previous := make(map[string]int)
	for _, d := range drains {
		a := state.accounts[d.account]
		w, ok := a.windows[quota.Window5Hour]
		if !ok {
			continue
		}
		peak := state.totalDemand[quota.Window7Day]
		for _, phase := range state.demandPhases {
			if phase.From.Before(d.by) {
				peak = max(peak, phase.Rate)
			}
		}
		refills := previous[d.account]
		if w.resetAt.Before(d.by) {
			refills += 1 + int((d.by.Sub(w.resetAt)-time.Nanosecond)/w.period)
		}
		for _, credit := range state.credits {
			if credit.accountKey == d.account && credit.fixedAt != nil && credit.fixedAt.Before(d.by) {
				refills++
			}
		}
		shortPoints := w.remaining + 100*float64(refills)
		needed[d.account] += d.units
		// A fully depleted window cannot route anything until it refills,
		// even when its rate is unknown. Other windows need a measured ratio.
		if shortPoints == 0 && needed[d.account] > 0 || shortRate > 0 &&
			shortPoints*a.multiplier*peak/shortRate < needed[d.account]*(1-1e-12) {
			return false
		}
		previous[d.account]++
	}
	return true
}

// Replay this pace until each deadline, charging only the actual weekly work
// served to its account. A depleted weekly balance can buy the next allowance.
// Exhausting a shorter window or reaching a reserve cannot fund that purchase.
func gatedWeeklyShortfall(initial simulationState, drains []weeklyDrain, pct int, strict bool) float64 {
	s := cloneSimulationState(initial)
	pending := slices.Clone(drains)
	s.horizon = pending[len(pending)-1].by
	s.paceUntil, s.pacePercent, s.paceAfterFirst = s.horizon, pct, nil
	if strict {
		// A mathematical tie must not qualify because the event clock rounds
		// the time to exhaustion to a representable nanosecond.
		for name, rate := range s.totalDemand {
			s.totalDemand[name] = rate * (1 - 1e-10)
		}
		s.demandPhases = slices.Clone(s.demandPhases)
		for i := range s.demandPhases {
			s.demandPhases[i].Rate *= 1 - 1e-10
		}
	}
	var missing float64
	for len(pending) > 0 {
		for i := 0; i < len(pending); {
			d := pending[i]
			ref := ResetScheduleCreditRef{d.account, d.credit}
			if !s.now.Before(d.by) {
				missing += d.units
				if strict && d.units == 0 {
					// A zero balance reached exactly at expiry is too late.
					missing += 1e-9
				}
				delete(s.credits, ref)
			} else if d.units == 0 && resetCreditUseful(s, s.credits[ref]) {
				s, _, _ = applySimulationCredit(s, d.account, d.credit)
			} else {
				i++
				continue
			}
			pending = slices.Delete(pending, i, i+1)
		}
		if len(pending) == 0 {
			break
		}
		at := pending[0].by
		event, ok := nextSimulationEvent(s)
		if ok && event.at.Before(at) {
			at = event.at
		}
		advanced := advanceSimulationTo(s, at)
		advanced = finishAdaptiveExhaustions(s, advanced)
		for k, a := range s.accounts {
			spent := (a.windows[quota.Window7Day].remaining - advanced.accounts[k].windows[quota.Window7Day].remaining) * a.multiplier
			if spent <= 0 {
				continue
			}
			for i, d := range pending {
				if d.account == k {
					pending[i].units = max(0, d.units-spent)
					if pending[i].units < 1e-10*a.multiplier {
						pending[i].units = 0
					}
					break
				}
			}
		}
		s = advanced
		if !ok || !event.at.Equal(at) {
			continue
		}
		if event.kind == simulationEventConsumption {
			if next, skipped := skipFullWeeklyScheduledReset(s, event); skipped {
				s = next
			} else if next, _, applied := applySimulationCredit(s, event.accountKey, event.creditID); applied {
				s = next
			} else {
				delete(s.credits, event.creditRef())
			}
		} else {
			s = processSimulationEvent(s, event)
			if released, ok := branchAdaptiveReserveSpend(resetSearchNode{state: s}, event); ok {
				s = released.state
			}
		}
	}
	return missing
}

// A supply interval may contribute once to any eligible commitment still open
// in that interval. The small bipartite flow accounts for overlapping pools and
// earlier deadlines without treating separately feasible accounts as jointly
// feasible.
type weeklySupply struct {
	units  float64
	drains []int
}
type weeklyDrainBudget struct {
	drains []weeklyDrain
	supply []weeklySupply
}

func newWeeklyDrainBudget(state simulationState, drains []weeklyDrain) weeklyDrainBudget {
	b := weeklyDrainBudget{drains: drains}
	pooled := []ResetWorkload{{EligibleAccounts: sortedSimulationAccountKeys(state), BurnUnitsPerS: 1}}
	last := state.now
	for i, d := range drains {
		for mix, total := range weeklyDemandIntervals(state, last, d.by) {
			classes, denom := mix.workloads, mix.classifiedWeeklyDemand
			if len(classes) == 0 {
				classes, denom = pooled, 1
			}
			if denom <= 0 || total <= 0 {
				continue
			}
			for _, class := range classes {
				s := weeklySupply{units: total * (class.BurnUnitsPerS / denom)}
				for j := i; j < len(drains); j++ {
					if drains[j].units > 0 && slices.Contains(class.EligibleAccounts, drains[j].account) {
						s.drains = append(s.drains, j)
					}
				}
				if len(s.drains) > 0 && s.units > 0 {
					b.supply = append(b.supply, s)
				}
			}
		}
		last = d.by
	}
	return b
}

type drainFlowEdge struct {
	to, reverse int
	remaining   float64
}

func (b weeklyDrainBudget) shortfall(pct int, strict bool) float64 {
	sink := 1 + len(b.supply) + len(b.drains)
	graph := make([][]drainFlowEdge, sink+1)
	add := func(from, to int, units float64) {
		fwd, back := len(graph[from]), len(graph[to])
		graph[from] = append(graph[from], drainFlowEdge{to, back, units})
		graph[to] = append(graph[to], drainFlowEdge{from, fwd, 0})
	}
	const source = 0
	for i, s := range b.supply {
		units := s.units * (float64(pct) / 100)
		if strict {
			// Require a positive margin at the deadline. A tiny relative
			// tolerance also covers differences from summing parallel routes.
			units *= 1 - 1e-10
		}
		add(source, i+1, units)
		for _, j := range s.drains {
			add(i+1, 1+len(b.supply)+j, units)
		}
	}
	for i, d := range b.drains {
		add(1+len(b.supply)+i, sink, d.units)
	}
	for {
		parent := make([]int, len(graph))
		edgeIndex := make([]int, len(graph))
		for i := range parent {
			parent[i] = -1
		}
		parent[source] = source
		queue := []int{source}
		for head := 0; head < len(queue) && parent[sink] < 0; head++ {
			from := queue[head]
			for i, e := range graph[from] {
				if e.remaining <= 0 || parent[e.to] >= 0 {
					continue
				}
				parent[e.to], edgeIndex[e.to] = from, i
				queue = append(queue, e.to)
			}
		}
		if parent[sink] < 0 {
			break
		}
		units := math.Inf(1)
		for to := sink; to != source; to = parent[to] {
			units = min(units, graph[parent[to]][edgeIndex[to]].remaining)
		}
		for to := sink; to != source; to = parent[to] {
			e := &graph[parent[to]][edgeIndex[to]]
			e.remaining -= units
			graph[to][e.reverse].remaining += units
		}
	}
	var missing float64
	for _, back := range graph[sink] {
		residual := graph[back.to][back.reverse].remaining
		capacity := residual + back.remaining
		if residual > capacity*1e-12 {
			missing += residual
		}
	}
	return missing
}
