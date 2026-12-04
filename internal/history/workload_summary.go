package history

import (
	"cmp"
	"slices"
	"time"

	"github.com/jacobcxdev/cq/internal/quota"
)

// WorkloadSummary describes recent work seen by this proxy and measured
// account-level depletion for which it cannot establish workload attribution.
type WorkloadSummary struct {
	From                     time.Time             `json:"from"`
	AsOf                     time.Time             `json:"as_of,omitzero"`
	Coverage                 string                `json:"coverage"`
	ActiveTurns              int                   `json:"active_turns"`
	ActiveSessions           int                   `json:"active_sessions"`
	Classes                  []WorkloadClassBucket `json:"classes,omitempty"`
	UnattributedWeeklyPoints map[string]float64    `json:"unattributed_weekly_points,omitempty"`
}

func (s *Store) ReadWorkloadSummary(at time.Time) (*WorkloadSummary, error) {
	snap, err := s.ReadWorkload(at)
	if err != nil {
		return nil, err
	}
	start := at.UTC().Truncate(workloadInterval).Add(-30 * time.Minute)
	out := &WorkloadSummary{From: start, AsOf: snap.AsOf, Coverage: snap.Coverage, ActiveTurns: snap.ActiveTurns, ActiveSessions: snap.ActiveSessions}
	classes := make(map[WorkloadClass]WorkloadClassBucket)
	for _, b := range snap.Buckets {
		for _, entry := range b.Classes {
			v := classes[entry.WorkloadClass]
			v.WorkloadClass = entry.WorkloadClass
			v.ActiveMS += entry.ActiveMS
			v.Demand += entry.Demand
			v.Served += entry.Served
			v.Blocked += entry.Blocked
			v.Failed += entry.Failed
			classes[entry.WorkloadClass] = v
		}
	}
	for _, entry := range classes {
		out.Classes = append(out.Classes, entry)
	}
	slices.SortFunc(out.Classes, func(a, b WorkloadClassBucket) int {
		return cmp.Or(cmp.Compare(a.Provider, b.Provider), cmp.Compare(a.Model, b.Model), cmp.Compare(a.Account, b.Account), cmp.Compare(a.Pool, b.Pool), cmp.Compare(a.Effort, b.Effort), cmp.Compare(a.Speed, b.Speed), cmp.Compare(a.ConfirmedSpeed, b.ConfirmedSpeed), cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.Eligibility, b.Eligibility))
	})
	state, err := s.load()
	if err != nil {
		return nil, err
	}
	for _, a := range state.Accounts {
		if a == nil || a.ProviderID != "codex" {
			continue
		}
		w := a.Windows[string(quota.Window7Day)]
		if w == nil || w.Workload == nil {
			continue
		}
		for _, v := range w.Workload.Samples {
			if v.Start.Before(start) || v.End.After(at) || v.Covered || v.StartRemaining <= v.EndRemaining {
				continue
			}
			if out.UnattributedWeeklyPoints == nil {
				out.UnattributedWeeklyPoints = make(map[string]float64)
			}
			out.UnattributedWeeklyPoints[a.AccountKey] += v.StartRemaining - v.EndRemaining
		}
	}
	if snap.AsOf.IsZero() && len(out.UnattributedWeeklyPoints) == 0 {
		return nil, nil
	}
	return out, nil
}
