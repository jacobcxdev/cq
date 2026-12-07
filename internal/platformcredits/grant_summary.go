package platformcredits

import (
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"math/big"
	"regexp"
	"strings"
	"time"
)

const (
	maxDashboardGrants = 200
	maxGrantEpoch      = 253_402_300_799
	microsPerDollar    = 1_000_000
)

var grantDecimal = regexp.MustCompile(`^-?[0-9]{1,15}(?:\.[0-9]{1,35})?(?:[eE][+-]?[0-9]{1,3})?$`)

type dashboardGrantSummary struct {
	Object    string         `json:"object"`
	HasMore   jsontext.Value `json:"has_more"`
	Available jsontext.Value `json:"total_available"`
	Granted   jsontext.Value `json:"total_granted"`
	Used      jsontext.Value `json:"total_used"`
	Grants    struct {
		Object  string           `json:"object"`
		HasMore jsontext.Value   `json:"has_more"`
		Data    []dashboardGrant `json:"data"`
	} `json:"grants"`
}

type dashboardGrant struct {
	Object    string         `json:"object"`
	ID        string         `json:"id"`
	Amount    jsontext.Value `json:"grant_amount"`
	Used      jsontext.Value `json:"used_amount"`
	Effective jsontext.Value `json:"effective_at"`
	Expires   jsontext.Value `json:"expires_at"`
	Scheduled *bool          `json:"is_scheduled"`
	Held      *bool          `json:"is_held_for_prepaid_transition"`
}

func parseGrantSummary(body []byte, org string, observedAt time.Time) (Reading, error) {
	if len(body) > dashboardBalanceLimit || !organizationIDPattern.MatchString(org) || observedAt.IsZero() {
		return Reading{}, ErrBalanceUnavailable
	}
	var summary dashboardGrantSummary
	if json.Unmarshal(body, &summary) != nil || summary.Object != "credit_summary" ||
		summary.Grants.Object != "list" || summary.Grants.Data == nil || len(summary.Grants.Data) > maxDashboardGrants ||
		!unpaginatedGrantSummary(summary.HasMore) || !unpaginatedGrantSummary(summary.Grants.HasMore) {
		return Reading{}, ErrBalanceUnavailable
	}

	available := grantMoney(summary.Available)
	granted := grantMoney(summary.Granted)
	used := grantMoney(summary.Used)
	if available == nil || granted == nil || granted.Sign() < 0 || used == nil || used.Sign() < 0 {
		return Reading{}, ErrBalanceUnavailable
	}
	// The dashboard summary and itemisation can differ by up to one cent.
	// Check against exact amounts and use the lower independently backed value.
	tolerance := big.NewRat(1, 100)
	discrepancy := new(big.Rat).Sub(granted, used)
	discrepancy.Sub(discrepancy, available).Abs(discrepancy)
	if discrepancy.Cmp(tolerance) > 0 {
		return Reading{}, ErrBalanceUnavailable
	}

	active := new(big.Rat)
	activeGranted := new(big.Rat)
	var expiry time.Time
	seen := make(map[string]struct{}, len(summary.Grants.Data))
	for _, grant := range summary.Grants.Data {
		if _, duplicate := seen[grant.ID]; duplicate {
			return Reading{}, ErrBalanceUnavailable
		}
		seen[grant.ID] = struct{}{}
		amount, remaining, expires, ok := activeGrant(grant, observedAt)
		if !ok {
			return Reading{}, ErrBalanceUnavailable
		}
		if amount == nil {
			continue
		}
		activeGranted.Add(activeGranted, amount)
		active.Add(active, remaining)
		if remaining.Sign() > 0 && !expires.IsZero() && (expiry.IsZero() || expires.Before(expiry)) {
			expiry = expires
		}
	}

	// The face-value sum is bounded by maxDashboardGrants * maxBalance in microdollars.
	reading := Reading{Organization: org, ObservedAt: observedAt.UTC(), ExpiresAt: expiry,
		GrantedMicros: grantFloor(activeGranted.Mul(activeGranted, big.NewRat(microsPerDollar, 1)))}
	if available.Sign() <= 0 {
		return reading, nil
	}
	if active.Sign() == 0 || discrepancy.Sub(available, active).Cmp(tolerance) > 0 {
		return Reading{}, ErrBalanceUnavailable
	}
	if active.Cmp(available) < 0 {
		available = active
	}
	reading.AvailableMicros = grantFloor(available.Mul(available, big.NewRat(microsPerDollar, 1)))
	return reading, nil
}

func unpaginatedGrantSummary(value jsontext.Value) bool {
	return len(value) == 0 || string(value) == "false"
}

func activeGrant(grant dashboardGrant, observedAt time.Time) (amount, remaining *big.Rat, expires time.Time, valid bool) {
	if grant.Object != "credit_summary" || len(grant.ID) > 256 || strings.TrimSpace(grant.ID) == "" ||
		grant.Scheduled == nil || grant.Held == nil {
		return nil, nil, time.Time{}, false
	}
	amount, used := grantMoney(grant.Amount), grantMoney(grant.Used)
	effective := grantEpoch(grant.Effective)
	if amount == nil || used == nil || used.Sign() < 0 || amount.Cmp(used) < 0 || effective == nil {
		return nil, nil, time.Time{}, false
	}

	if string(grant.Expires) != "null" {
		expiry := grantEpoch(grant.Expires)
		if expiry == nil || expiry.Cmp(effective) <= 0 {
			return nil, nil, time.Time{}, false
		}
		expires = time.Unix(grantFloor(expiry), 0).UTC()
	}
	effectiveSecond := grantFloor(effective)
	if !effective.IsInt() {
		effectiveSecond++
	}
	starts := time.Unix(effectiveSecond, 0)
	if *grant.Scheduled || *grant.Held || starts.After(observedAt) ||
		(!expires.IsZero() && !expires.After(observedAt)) {
		return nil, nil, time.Time{}, true
	}
	return amount, new(big.Rat).Sub(amount, used), expires, true
}

func grantMoney(raw jsontext.Value) *big.Rat {
	value := boundedGrantDecimal(raw)
	limit := big.NewRat(maxBalance, microsPerDollar)
	if value == nil || value.Cmp(limit) > 0 || value.Cmp(limit.Neg(limit)) < 0 {
		return nil
	}
	return value
}

func grantEpoch(raw jsontext.Value) *big.Rat {
	value := boundedGrantDecimal(raw)
	if value == nil || value.Sign() < 0 || value.Cmp(big.NewRat(maxGrantEpoch, 1)) > 0 {
		return nil
	}
	return value
}

func boundedGrantDecimal(raw jsontext.Value) *big.Rat {
	if !grantDecimal.Match(raw) {
		return nil
	}
	value, _ := new(big.Rat).SetString(string(raw))
	return value
}

func grantFloor(value *big.Rat) int64 {
	return new(big.Int).Quo(value.Num(), value.Denom()).Int64()
}
