package history

import (
	"encoding/json"
	"slices"
	"strings"
	"time"
)

// Keep routing sets comparable in the bucket key and readable as JSON arrays
// on disk. A missing set is expected for older samples and unobserved routes.
type workloadEligibility string

func newWorkloadEligibility(accounts []string) workloadEligibility {
	keys := slices.Clone(accounts)
	for _, key := range keys {
		if key == "" || strings.ContainsRune(key, 0) || workloadField(key) == "" {
			return ""
		}
	}
	slices.Sort(keys)
	return workloadEligibility(strings.Join(slices.Compact(keys), "\x00"))
}

func (e workloadEligibility) MarshalJSON() ([]byte, error) {
	return json.Marshal(strings.Split(string(e), "\x00"))
}

func (e *workloadEligibility) UnmarshalJSON(data []byte) error {
	var keys []string
	if err := json.Unmarshal(data, &keys); err != nil {
		return err
	}
	*e = newWorkloadEligibility(keys)
	return nil
}

// CodexEligibleAccounts describes recent work only when every observed turn
// on this physical account had the same eligible set. Counts and durations
// alone cannot split a measured quota rate between overlapping pools.
func (s WorkloadSnapshot) CodexEligibleAccounts(account string, now time.Time) []string {
	keys, _ := s.codexWorkloadScope(account, now)
	return keys
}

// Only continuous local observation can distinguish an idle proxy from
// one that served a mixture of routes on the same physical account.
func (s WorkloadSnapshot) codexWorkloadScope(account string, now time.Time) ([]string, *bool) {
	from := s.AsOf.Add(-workloadInterval)
	if account == "" || s.Coverage != "local_proxy" || s.AsOf.After(now) || now.Sub(s.AsOf) > workloadFreshness || !s.coversInterval(from, s.AsOf) {
		return nil, nil
	}
	var set workloadEligibility
	for _, b := range s.Buckets {
		if !b.Through.After(from) || !b.ObservedFrom.Before(s.AsOf) {
			continue
		}
		for _, c := range b.Classes {
			if c.Account != account || c.Provider != "codex" || (c.ActiveMS <= 0 && c.Served == 0) {
				continue
			}
			if c.Eligibility == "" || (set != "" && c.Eligibility != set) {
				return nil, new(true)
			}
			set = c.Eligibility
		}
	}
	if set == "" {
		return nil, new(false)
	}
	keys := strings.Split(string(set), "\x00")
	if !slices.Contains(keys, account) {
		return nil, new(true)
	}
	return keys, new(true)
}
