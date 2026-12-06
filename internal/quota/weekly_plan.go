package quota

import "time"

// WeeklyPlan describes the observed portfolio, a recommended demand interval,
// and the consequence of continuing at the observed rate. A projected credit
// is conditional on the executor's independent weekly quota and policy checks.
type WeeklyPlan struct {
	RoutePriorities       []WeeklyRouteTarget             `json:"route_priorities,omitempty"`
	ScopeInputs           *WeeklyScopeInputs              `json:"-"`
	CreditPaceTargets     []WeeklyPaceTarget              `json:"conditional_credit_pace_targets,omitempty"`
	ResetAt               map[string]time.Time            `json:"reset_at"`
	AsOf                  time.Time                       `json:"as_of"`
	Revision              uint64                          `json:"revision,omitempty"`
	Accounts              []string                        `json:"accounts"`
	GlobalResetAt         time.Time                       `json:"global_reset_at,omitzero"`
	Until                 time.Time                       `json:"until"`
	Event                 string                          `json:"event"`
	Advice                PaceAdvice                      `json:"advice,omitempty"`
	CreditPaceFeasibility CreditPaceFeasibility           `json:"credit_pace_feasibility,omitempty"`
	PaceTargets           []WeeklyPaceTarget              `json:"pace_targets,omitempty"`
	TargetPct             *int                            `json:"target_pct,omitempty"`
	ObservedRate          float64                         `json:"observed_weighted_points_per_second"`
	RateKnown             bool                            `json:"rate_known"`
	LimitedScope          bool                            `json:"limited_scope,omitempty"`
	FreeGapAt             time.Time                       `json:"free_gap_at,omitzero"`
	FreeGapDuration       time.Duration                   `json:"free_gap_duration_ns,omitempty"`
	CreditAccount         string                          `json:"credit_account,omitempty"`
	CreditID              string                          `json:"credit_id,omitempty"`
	CreditAt              time.Time                       `json:"credit_at,omitzero"`
	CreditExpiry          time.Time                       `json:"credit_expiry,omitzero"`
	PinnedCreditAccount   string                          `json:"pinned_credit_account,omitempty"`
	PinnedCreditID        string                          `json:"pinned_credit_id,omitempty"`
	PinnedCreditAt        time.Time                       `json:"pinned_credit_at,omitzero"`
	PriorityAccount       string                          `json:"priority_account,omitempty"`
	PriorityNatural       bool                            `json:"priority_natural,omitempty"`
	PriorityUntil         time.Time                       `json:"priority_until,omitzero"`
	PriorityResetAt       time.Time                       `json:"priority_reset_at,omitzero"`
	Shortfall             float64                         `json:"shortfall_weighted_points,omitempty"`
	ShortfallBy           time.Time                       `json:"shortfall_by,omitzero"`
	RemainingAtRefill     float64                         `json:"remaining_at_refill_pct"`
	RefillWaste           *WeeklyRefillWaste              `json:"-"`
	NextPace              *ResetPacePhase                 `json:"next_pace,omitempty"`
	Expected              map[string][]WeeklyBalancePoint `json:"expected,omitempty"`
	DriftPct              *int                            `json:"drift_pct,omitempty"`
	SustainedGapAt        time.Time                       `json:"sustained_current_burn_gap_at,omitzero"`
	WorkloadUntil         time.Time                       `json:"workload_until,omitzero"`
	HintUntil             time.Time                       `json:"hint_until,omitzero"`
}

// WeeklyRefillWaste reports the quota projected to be discarded on accounts
// refilling at At. It measures the unadjusted workload forecast.
type WeeklyRefillWaste struct {
	At      time.Time `json:"at"`
	Percent int       `json:"percent"`
}

// CreditPaceFeasibility qualifies a deadline when measured throughput cannot
// establish the required rate, or a short allowance puts it out of reach.
type CreditPaceFeasibility string

const (
	CreditPaceUnverified    CreditPaceFeasibility = "unverified"
	CreditPaceWindowLimited CreditPaceFeasibility = "window_limited"
)

// WeeklyRouteTarget orders urgent allowances within the accounts which can
// serve a particular request. A refill invalidates the saved reset epoch.
type WeeklyRouteTarget struct {
	Account string    `json:"account"`
	Until   time.Time `json:"until"`
	ResetAt time.Time `json:"reset_at"`
	Natural bool      `json:"natural,omitempty"`
}

type WeeklyBalancePoint struct {
	At        time.Time `json:"at"`
	Remaining float64   `json:"remaining_pct"`
}

// WeeklyPaceTarget gives a rate for a single workload interval. Percent is
// relative to the portfolio burn observed at AsOf. A missing denominator
// still permits an absolute forecast in weighted weekly points per second.
type WeeklyPaceTarget struct {
	From    time.Time `json:"from"`
	Until   time.Time `json:"until"`
	Rate    float64   `json:"weighted_points_per_second"`
	Percent *int      `json:"percent_of_current_burn,omitempty"`
}

// PreCreditPace returns the active target used to project a future credit's
// redemption, independently of the free-only runway.
func (p *WeeklyPlan) PreCreditPace(now int64) *WeeklyPaceTarget {
	if p.LimitedScope || p.CreditPaceFeasibility == CreditPaceWindowLimited || p.CreditAt.Unix() <= now ||
		len(p.CreditPaceTargets) == 0 || !p.CreditPaceTargets[0].From.Equal(p.AsOf) {
		return nil
	}
	for i := range p.CreditPaceTargets {
		phase := &p.CreditPaceTargets[i]
		if phase.From.Unix() <= now && now < phase.Until.Unix() {
			return phase
		}
	}
	return nil
}

// PaceAdviceAt prefers an active pace assumption from the accepted credit
// plan. The free-only forecast still supplies the unadjusted runout.
func (p *WeeklyPlan) PaceAdviceAt(now int64) (PaceAdvice, *int) {
	phase := p.PreCreditPace(now)
	if phase == nil {
		return p.Advice, p.TargetPct
	}
	switch {
	case phase.Percent == nil:
		return "", nil
	case *phase.Percent < 100:
		return PaceSlowDown, phase.Percent
	case *phase.Percent > 100:
		return PaceBurnHarder, phase.Percent
	default:
		return PaceKeep, phase.Percent
	}
}
