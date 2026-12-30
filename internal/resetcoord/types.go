// Package resetcoord implements the private CQ reset coordinator protocol.
// Timestamps in the protocol are Unix seconds in UTC, with zero meaning absent.
package resetcoord

import (
	"encoding/json"

	"github.com/jacobcxdev/cq/internal/quota"
)

type State struct {
	Hint                  *quota.DemandHint `json:"hint"`
	RosterMismatch        bool              `json:"roster_mismatch,omitempty"`
	Retired               bool              `json:"retired"`
	InstanceID            string            `json:"instance_id"`
	Now                   int64             `json:"now"`
	Device                string            `json:"device"`
	Accounts              []string          `json:"accounts"`
	Devices               []Device          `json:"devices"`
	Policy                Policy            `json:"policy"`
	Lease                 *Lease            `json:"lease"`
	ObservationGeneration uint64            `json:"observation_generation"`
	Observations          []Observation     `json:"observations"`
	Plan                  *Plan             `json:"plan"`
	Claims                []Claim           `json:"claims"`
}

type Device struct {
	Active         bool     `json:"active"`
	RosterMismatch bool     `json:"roster_mismatch,omitempty"`
	CanEditPolicy  bool     `json:"can_edit_policy,omitempty"`
	ID             string   `json:"id"`
	Accounts       []string `json:"accounts"`
	Preferred      bool     `json:"preferred"`
	LastSeen       int64    `json:"last_seen"`
	Revoked        bool     `json:"revoked"`
}

type HintRequest struct {
	PolicyRevision uint64            `json:"policy_revision"`
	Hint           *quota.DemandHint `json:"hint"`
}

type Snapshot struct {
	State       State
	ETag        string
	NotModified bool
}

type GrantRef struct {
	Account string `json:"account"`
	Grant   string `json:"grant"`
}

type Pin struct {
	GrantRef
	At int64 `json:"at"`
}

type Policy struct {
	Revision      uint64     `json:"revision"`
	Enabled       bool       `json:"enabled"`
	AutoEnrol     bool       `json:"auto_enrol"`
	AllowedGrants []GrantRef `json:"allowed_grants"`
	Holds         []GrantRef `json:"holds"`
	Pins          []Pin      `json:"pins"`
	GlobalResetAt int64      `json:"global_reset_at"`
}

type Lease struct {
	Device    string `json:"device"`
	Term      uint64 `json:"term"`
	ExpiresAt int64  `json:"expires_at"`
}

type Observation struct {
	Account          string                    `json:"account"`
	ObservedAt       int64                     `json:"observed_at"`
	ResetAt          int64                     `json:"reset_at"`
	Remaining        float64                   `json:"remaining"`
	Grants           []Grant                   `json:"grants"`
	RedeemedGrants   []string                  `json:"redeemed_grants,omitempty"`
	Multiplier       int                       `json:"multiplier,omitempty"`
	SystemAccount    bool                      `json:"system_account,omitempty"`
	AnnouncedResetAt int64                     `json:"announced_reset_at,omitempty"`
	Windows          map[string]ObservedWindow `json:"windows,omitempty"`
}

type ObservedWindow struct {
	WorkloadActive           *bool    `json:"workload_active,omitempty"`
	RecentPctPerSecond       *float64 `json:"recent_pct_per_second,omitempty"`
	OrdinaryPctPerSecond     *float64 `json:"ordinary_pct_per_second,omitempty"`
	ForecastRatePctPerSecond *float64 `json:"forecast_rate_pct_per_second,omitempty"`
	ForecastUntil            int64    `json:"forecast_until,omitempty"`
	Remaining                float64  `json:"remaining"`
	ResetAt                  int64    `json:"reset_at"`
	BurnPctPerSecond         float64  `json:"burn_pct_per_second,omitempty"`
	RateSource               string   `json:"rate_source,omitempty"`
	Samples                  int      `json:"samples,omitempty"`
	ReservePct               float64  `json:"reserve_pct,omitempty"`
	ReserveReleased          bool     `json:"reserve_released,omitempty"`
	EligibleAccounts         []string `json:"eligible_accounts,omitempty"`
}

type Grant struct {
	Grant     string `json:"grant"`
	GrantedAt int64  `json:"granted_at,omitempty"`
	ExpiresAt int64  `json:"expires_at"`
}

type ObserveRequest struct {
	Sequence       uint64        `json:"sequence"`
	Accounts       []Observation `json:"accounts"`
	RosterStatus   string        `json:"roster_status,omitempty"`
	RosterAccounts []string      `json:"roster_accounts,omitempty"`
}

type Action struct {
	GrantRef
	At        int64 `json:"at"`
	ResetAt   int64 `json:"reset_at"`
	ExpiresAt int64 `json:"expires_at"`
	Pinned    bool  `json:"pinned"`
}

type PublishRequest struct {
	Term                  uint64                `json:"term"`
	PolicyRevision        uint64                `json:"policy_revision"`
	ObservationGeneration uint64                `json:"observation_generation"`
	ExpiresAt             int64                 `json:"expires_at"`
	Decision              json.RawMessage       `json:"decision"`
	Actions               []Action              `json:"actions"`
	NextPace              *quota.ResetPacePhase `json:"next_pace,omitempty"`
	ContinuePace          bool                  `json:"continue_pace,omitempty"`
	ReserveNextAccount    string                `json:"reserve_next_account,omitempty"`
}

type Plan struct {
	PublishRequest
	Balances map[string]float64 `json:"balances,omitempty"`
	Revision uint64             `json:"revision"`
	Device   string             `json:"device"`
}

type ClaimState string

const (
	Reserved           ClaimState = "reserved"
	Armed              ClaimState = "armed"
	ClaimIndeterminate ClaimState = "indeterminate"
	Completed          ClaimState = "completed"
)

type Outcome string

const (
	Applied       Outcome = "applied"
	NotApplied    Outcome = "not_applied"
	Indeterminate Outcome = "indeterminate"
)

type Claim struct {
	ID             string     `json:"id"`
	Account        string     `json:"account"`
	Grant          string     `json:"grant"`
	Device         string     `json:"device"`
	Revision       uint64     `json:"revision"`
	PolicyRevision uint64     `json:"policy_revision"`
	ArmedAt        int64      `json:"armed_at,omitempty"`
	CompletedAt    int64      `json:"completed_at,omitempty"`
	State          ClaimState `json:"state"`
	RequestID      string     `json:"request_id"`
	ExpiresAt      int64      `json:"expires_at"`
	ResetAt        int64      `json:"reset_at"`
	Outcome        Outcome    `json:"outcome,omitempty"`
	ResultResetAt  int64      `json:"result_reset_at,omitempty"`
}

type ReserveRequest struct {
	Revision  uint64 `json:"revision"`
	Account   string `json:"account"`
	Grant     string `json:"grant"`
	GrantedAt int64  `json:"granted_at,omitempty"`
	RequestID string `json:"request_id"`
}

type ArmRequest struct {
	ClaimID    string  `json:"claim_id"`
	ResetAt    int64   `json:"reset_at"`
	Remaining  float64 `json:"remaining"`
	ObservedAt int64   `json:"observed_at"`
}

type CompleteRequest struct {
	Reconciled bool    `json:"reconciled,omitempty"`
	ClaimID    string  `json:"claim_id"`
	Outcome    Outcome `json:"outcome"`
	ResetAt    int64   `json:"reset_at,omitempty"`
}

type InviteRequest struct {
	CanEditPolicy bool     `json:"can_edit_policy,omitempty"`
	Device        string   `json:"device"`
	Accounts      []string `json:"accounts"`
	Preferred     bool     `json:"preferred"`
}

type InviteCode struct {
	Code      string `json:"code"`
	ExpiresAt int64  `json:"expires_at"`
}

type EnrolRequest struct {
	Code  string `json:"code"`
	Token string `json:"token"`
}

type Enrolment struct {
	InstanceID string `json:"instance_id"`
	Device     string `json:"device"`
}
