package codex

import (
	"encoding/json"
	"errors"
	"time"

	"github.com/jacobcxdev/cq/internal/fsutil"
	"github.com/jacobcxdev/cq/internal/quota"
)

// Older executables validate both the core schedule and its metadata with
// DisallowUnknownFields. Preserve those wire formats for rolling upgrades.
type weeklyPublication struct {
	Scope                 *quota.WeeklyScopeInputs                     `json:"scope,omitempty"`
	RefillWaste           *quota.WeeklyRefillWaste                     `json:"refill_waste,omitempty"`
	Revision              uint64                                       `json:"revision"`
	DocumentHash          string                                       `json:"document_sha256"`
	Plan                  *quota.WeeklyPlan                            `json:"plan,omitempty"`
	SharedPlan            *quota.SharedResetPlanStatus                 `json:"shared_plan,omitempty"`
	SharedCreditInventory map[string]quota.ResetCreditInventorySummary `json:"shared_credit_inventory,omitempty"`
	Hint                  *quota.DemandHint                            `json:"hint,omitempty"`
	HintOnly              bool                                         `json:"hint_only,omitempty"`
}

const maxWeeklyPublicationBytes = 1 << 20

func (s *ResetAutomationStore) loadWeeklyPublication(revision uint64, hash string) weeklyPublication {
	data, err := fsutil.ReadSecureFile(s.FS, s.Path+".weekly", maxWeeklyPublicationBytes)
	if err != nil {
		return weeklyPublication{}
	}
	var records []weeklyPublication
	if err := json.Unmarshal(data, &records); err != nil || len(records) > 2 {
		return weeklyPublication{}
	}
	var result weeklyPublication
	for _, r := range records {
		if r.Revision != revision || r.DocumentHash != hash {
			continue
		}
		if result.DocumentHash != "" {
			return weeklyPublication{}
		}
		result = r
	}
	if result.Hint != nil && !result.Hint.Valid() {
		return weeklyPublication{}
	}
	if result.Plan != nil && result.Plan.Revision != revision {
		result.Plan = nil
	}
	if result.Plan != nil {
		result.Plan.ScopeInputs = result.Scope
		result.Plan.RefillWaste = result.RefillWaste
	}
	if result.SharedPlan != nil {
		result.SharedPlan.AccountCreditInventory = result.SharedCreditInventory
	}
	return result
}

func weeklyRecord(s ResetAutomationState, hash string) weeklyPublication {
	r := weeklyPublication{Revision: s.Revision, DocumentHash: hash, Plan: s.WeeklyPlan, SharedPlan: s.SharedPlan, Hint: s.DemandHint, HintOnly: s.HintOnly}
	if r.Plan != nil {
		r.Scope = r.Plan.ScopeInputs
		r.RefillWaste = r.Plan.RefillWaste
	}
	if r.SharedPlan != nil {
		r.SharedCreditInventory = r.SharedPlan.AccountCreditInventory
	}
	return r
}

func (s *ResetAutomationStore) saveWeeklyPublication(previous json.RawMessage, next weeklyPublication) error {
	// Core rename is the commit point. Both possible committed schedules
	// retain their weekly data if a write fails after preparing the sidecar.
	current, err := json.Marshal(next)
	if err != nil {
		return err
	}
	// Keep both committed identities and their actionable data. Prefer dropping
	// drift trajectories, then the evidence for a detailed subset projection.
	records := [2]json.RawMessage{previous, current}
	oversize := func() bool { return len(records[0])+len(records[1])+len("[,]") > maxWeeklyPublicationBytes }
	if oversize() {
		var prior weeklyPublication
		if err := json.Unmarshal(previous, &prior); err != nil {
			return err
		}
		publications := [2]weeklyPublication{prior, next}
		for i, p := range publications {
			if !oversize() || len(p.SharedCreditInventory) == 0 {
				continue
			}
			publications[i].SharedCreditInventory = nil
			records[i], err = json.Marshal(publications[i])
			if err != nil {
				return err
			}
		}
		for i, p := range publications {
			if !oversize() || p.Plan == nil || len(p.Plan.Expected) == 0 {
				continue
			}
			plan := *p.Plan
			plan.Expected = nil
			publications[i].Plan = &plan
			records[i], err = json.Marshal(publications[i])
			if err != nil {
				return err
			}
		}
		for i, p := range publications {
			if !oversize() || p.Scope == nil {
				continue
			}
			p.Scope = nil
			records[i], err = json.Marshal(p)
			if err != nil {
				return err
			}
		}
	}
	if oversize() {
		return errors.New("weekly reset decision exceeds size limit")
	}
	data, err := json.Marshal(records)
	if err != nil {
		return err
	}
	return fsutil.SecureAtomicWrite(s.FS, s.Path+".weekly", data)
}

// FreshWeeklyPlan returns a decision only while its original observations,
// authority, and announced free refill still match the consuming runtime.
func (s ResetAutomationState) FreshWeeklyPlan(now, announced time.Time) *quota.WeeklyPlan {
	if !quota.UpcomingAnnouncedReset(now, announced) {
		announced = time.Time{}
	}
	p := s.WeeklyPlan
	if !s.FreshAdaptivePlan(now) || p == nil || p.Revision != s.Revision || !p.AsOf.Equal(*s.LastReplanAt) ||
		len(p.Accounts) == 0 || !p.Until.After(now) || !p.GlobalResetAt.Equal(announced) {
		return nil
	}
	for _, entry := range s.Entries {
		if entry.Claimed() || (entry.State == ResetAutomationBlocked && entry.LastError == "consume_indeterminate") {
			return nil
		}
	}
	return p
}
