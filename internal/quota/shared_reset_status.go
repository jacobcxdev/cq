package quota

import "time"

// SharedResetPlanStatus describes the last coordinator decision and its
// display freshness. It carries no authority to claim a reset.
type SharedResetPlanStatus struct {
	Preview   bool      `json:"preview,omitempty"`
	Revision  uint64    `json:"revision,omitempty"`
	Owner     string    `json:"owner,omitempty"`
	AsOf      time.Time `json:"as_of,omitzero"`
	ExpiresAt time.Time `json:"expires_at,omitzero"`
	State     string    `json:"state,omitempty"`
}

func (s SharedResetPlanStatus) At(now time.Time) SharedResetPlanStatus {
	switch {
	case s.State == "roster_mismatch":
		return s
	case s.Revision == 0:
		s.State = "waiting"
	case s.AsOf.IsZero() || now.Before(s.AsOf) || !now.Before(s.ExpiresAt):
		s.State = "stale"
	default:
		s.State = "current"
	}
	return s
}
