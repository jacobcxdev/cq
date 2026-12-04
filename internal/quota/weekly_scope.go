package quota

import "time"

// WeeklyScopeInputs retains the observations, eligible workload and accepted
// actions needed to project a physical subset of a committed weekly plan.
type WeeklyScopeInputs struct {
	Accounts       []ResetScheduleAccountInput
	Workloads      []DemandHintWorkload
	Actions        []WeeklyCreditAction
	NextAccount    string
	Hint           *DemandHint
	UnscopedPhases bool
}

type WeeklyCreditAction struct {
	AccountKey, CreditID string
	At                   time.Time
	Fixed                bool
	ExpiresAt            *time.Time
	AvoidedGapSec        int64
}

type ResetRateSource string

type ResetScheduleAccountInput struct {
	Key           string
	Email         string
	AccountID     string
	Multiplier    int
	SystemAccount bool
	Windows       map[WindowName]ResetScheduleWindowInput
	Credits       []ResetScheduleCreditInput
}

type ResetScheduleWindowInput struct {
	RemainingPct float64
	// ReservePct remains part of observed quota; release lasts until refill.
	ReservePct       float64
	ReserveReleased  bool
	WorkloadForecast *WorkloadForecast
	EligibleAccounts []string
	ResetAt          time.Time
	Period           time.Duration
	BurnPctPerS      float64
	RateSource       ResetRateSource
	Samples          int
}

type ResetScheduleCreditInput struct {
	ID        string
	GrantedAt time.Time
	ExpiresAt *time.Time
	Supported bool
}
