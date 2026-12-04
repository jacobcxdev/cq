package quota

import (
	"maps"
	"math"
	"slices"
	"time"
)

// DemandHint is a temporary expectation for the Codex portfolio.
// Rates are weighted weekly percentage points per second. AccountRates
// preserves the observed mix at the time of capture.
type DemandHint struct {
	Workloads            []DemandHintWorkload `json:"workloads,omitempty"`
	Start                time.Time            `json:"start"`
	Until                time.Time            `json:"until"`
	Multiplier           float64              `json:"multiplier"`
	ReferenceRate        float64              `json:"reference_rate"`
	OrdinaryRate         float64              `json:"ordinary_rate,omitempty"`
	OrdinaryKnown        bool                 `json:"ordinary_known,omitempty"`
	AccountRates         map[string]float64   `json:"account_rates,omitempty"`
	OrdinaryAccountRates map[string]float64   `json:"ordinary_account_rates,omitempty"`
}

// DemandHintWorkload records a measured rate once at its physical origin,
// alongside the accounts the historical workload was able to use.
type DemandHintWorkload struct {
	AccountKey       string   `json:"account,omitempty"`
	EligibleAccounts []string `json:"eligible_accounts"`
	BurnUnitsPerS    float64  `json:"burn_units_per_s"`
}

func (h *DemandHint) Valid() bool {
	if h == nil || h.Start.IsZero() || !h.Until.After(h.Start) || h.Multiplier <= 0 ||
		!validDemandRate(h.Multiplier) || !validDemandRate(h.ReferenceRate) ||
		!validDemandRate(h.Multiplier*h.ReferenceRate) || !validDemandRate(h.OrdinaryRate) {
		return false
	}
	for _, rates := range []map[string]float64{h.AccountRates, h.OrdinaryAccountRates} {
		for key, rate := range rates {
			if key == "" || !validDemandRate(rate) {
				return false
			}
		}
	}
	var classified float64
	for _, work := range h.Workloads {
		if !validDemandRate(work.BurnUnitsPerS) || len(work.EligibleAccounts) == 0 {
			return false
		}
		if work.AccountKey != "" && !slices.Contains(work.EligibleAccounts, work.AccountKey) {
			return false
		}
		for _, key := range work.EligibleAccounts {
			if _, ok := h.AccountRates[key]; !ok {
				return false
			}
		}
		classified += work.BurnUnitsPerS
	}
	return len(h.Workloads) == 0 || math.Abs(classified-h.ReferenceRate) <= 1e-9*max(h.ReferenceRate, 1e-10)
}

func validDemandRate(rate float64) bool {
	return rate >= 0 && !math.IsInf(rate, 0) && !math.IsNaN(rate)
}

func (h *DemandHint) Active(now time.Time) bool {
	return h.Valid() && !now.Before(h.Start) && now.Before(h.Until)
}

// ForAccounts scopes a captured portfolio to the physical accounts in a report.
// Each view receives only its share of the original batch and ordinary demand.
func (h *DemandHint) ForAccounts(keys []string) *DemandHint {
	if h == nil || len(keys) == 0 {
		return nil
	}
	if len(h.AccountRates) == 0 {
		return h
	}
	seen := make(map[string]bool, len(keys))
	scoped := *h
	scoped.ReferenceRate, scoped.OrdinaryRate = 0, 0
	for _, key := range keys {
		rate, ok := h.AccountRates[key]
		if !ok || seen[key] {
			return nil
		}
		seen[key] = true
		scoped.ReferenceRate += rate
		ordinary, ok := h.OrdinaryAccountRates[key]
		if !ok {
			scoped.OrdinaryKnown = false
		}
		scoped.OrdinaryRate += ordinary
	}
	if len(keys) == len(h.AccountRates) {
		return h
	}
	if !scoped.OrdinaryKnown {
		scoped.OrdinaryRate = 0
	}
	scoped.AccountRates, scoped.OrdinaryAccountRates = maps.Clone(h.AccountRates), maps.Clone(h.OrdinaryAccountRates)
	maps.DeleteFunc(scoped.AccountRates, func(key string, _ float64) bool { return !seen[key] })
	maps.DeleteFunc(scoped.OrdinaryAccountRates, func(key string, _ float64) bool { return !seen[key] })
	scoped.Workloads = nil
	for _, work := range h.Workloads {
		if work.AccountKey == "" {
			scoped.Workloads = nil
			break
		}
		if seen[work.AccountKey] {
			work.EligibleAccounts = slices.DeleteFunc(slices.Clone(work.EligibleAccounts), func(key string) bool { return !seen[key] })
			scoped.Workloads = append(scoped.Workloads, work)
		}
	}
	return &scoped
}

// Public describes the forecast without exposing private account-routing keys.
func (h DemandHint) Public() DemandHint {
	h.AccountRates, h.OrdinaryAccountRates, h.Workloads = nil, nil, nil
	return h
}
