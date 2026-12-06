package quota

import "time"

// SharedResetPlanStatus describes the last coordinator decision and its
// display freshness. It carries no authority to claim a reset.
type SharedResetPlanStatus struct {
	Shadow           bool      `json:"shadow,omitempty"`
	Preview          bool      `json:"preview,omitempty"`
	Revision         uint64    `json:"revision,omitempty"`
	Owner            string    `json:"owner,omitempty"`
	AsOf             time.Time `json:"as_of,omitzero"`
	ExpiresAt        time.Time `json:"expires_at,omitzero"`
	State            string    `json:"state,omitempty"`
	BankedCredits    *int      `json:"banked_credits,omitempty"`
	NextCreditExpiry time.Time `json:"next_credit_expiry,omitzero"`
	// AccountCreditInventory uses private local routing identities and belongs
	// to the local mirror, never to public status JSON.
	AccountCreditInventory map[string]ResetCreditInventorySummary `json:"-"`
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
	if len(s.AccountCreditInventory) != 0 {
		var next time.Time
		for _, inventory := range s.AccountCreditInventory {
			if !inventory.Fresh(now) {
				s.BankedCredits = nil
				continue
			}
			at := inventory.NextExpiry
			if !at.IsZero() && (next.IsZero() || at.Before(next)) {
				next = at
			}
		}
		s.NextCreditExpiry = next
	}
	return s
}
