package app

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/jacobcxdev/cq/internal/aggregate"
	"github.com/jacobcxdev/cq/internal/fsutil"
	codex "github.com/jacobcxdev/cq/internal/provider/codex"
	"github.com/jacobcxdev/cq/internal/quota"
)

var errResetScheduleChanged = errors.New("reset schedule changed; preview again")
var errResetScheduleNoWork = errors.New("no due reset schedule work")

// CodexResetScheduleChange describes one user edit. Preparing never saves or consumes.
type CodexResetScheduleChange struct {
	Action     string
	Reference  string
	CreditID   string
	EntryID    string
	At         *time.Time
	FollowMode bool
	Mode       codex.ResetAutomationMode
	Replace    bool
}

type CodexResetSchedulePlan struct {
	State                codex.ResetAutomationState
	ConfirmationRequired bool
	expectedRevision     uint64
	state                codex.ResetAutomationState
}

func (a *CodexResetApp) PrepareSchedule(ctx context.Context, change CodexResetScheduleChange) (CodexResetSchedulePlan, error) {
	state, err := a.Schedule.Load()
	if err != nil {
		return CodexResetSchedulePlan{}, err
	}
	revision := state.Revision
	now := a.now()
	confirmation := false
	invalidate := false
	switch change.Action {
	case "accept":
		for _, e := range state.Entries {
			if !e.Terminal() && !e.Claimed() && !change.Replace {
				return CodexResetSchedulePlan{}, errors.New("schedule already has pending entries; use --replace")
			}
		}
		recommendation, err := a.Recommend(ctx)
		if err != nil || !recommendation.Complete {
			return CodexResetSchedulePlan{}, errors.Join(errors.New("complete fresh recommendation required"), err)
		}
		snapshot, err := a.snapshot(ctx)
		if err != nil {
			return CodexResetSchedulePlan{}, err
		}
		entries := make([]codex.ResetAutomationEntry, 0)
		for _, item := range recommendation.Items {
			if item.Status != aggregate.ResetScheduled && item.Status != aggregate.ResetDueNow {
				continue
			}
			var matches []codex.ResetAccount
			for _, account := range snapshot.Accounts {
				if item.AccountKey == string(account.AccountKey) {
					matches = append(matches, account)
				}
			}
			if len(matches) != 1 {
				return CodexResetSchedulePlan{}, errors.New("recommendation account identity changed")
			}
			account := matches[0]
			pending, err := a.Attempts.Pending(account.AccountKey)
			if err != nil {
				return CodexResetSchedulePlan{}, err
			}
			if len(pending) > 0 {
				continue
			} // Unresolved accounts cannot authorise another credit.
			busy := false
			for _, e := range state.Entries {
				if e.AccountKey == account.AccountKey && e.Claimed() {
					busy = true
				}
			}
			if busy {
				continue
			}
			inventory, err := a.listCredits(ctx, account)
			if err != nil {
				return CodexResetSchedulePlan{}, err
			}
			selection, err := codex.SelectResetCredit(now, inventory.Credits, nil, item.CreditID)
			if err != nil {
				return CodexResetSchedulePlan{}, err
			}
			if err := validateAutomationTime(&item.UseAt, selection.Credit.ExpiresAt); err != nil {
				return CodexResetSchedulePlan{}, err
			}
			entry, err := newResetAutomationEntry(account, selection.Credit.ID, selection.Credit.ExpiresAt, now)
			if err != nil {
				return CodexResetSchedulePlan{}, err
			}
			entry.At = resetTimePointer(item.UseAt)
			entry.UseBy = resetTimePointer(item.UseBy)
			entry.Source = "recommendation"
			entry.Confidence = string(item.Confidence)
			entries = append(entries, entry)
		}
		if len(entries) == 0 {
			return CodexResetSchedulePlan{}, errors.New("recommendation has no actionable unclaimed credits")
		}
		existed := state.Revision != 0 && !state.HintOnly
		for i := range state.Entries {
			e := &state.Entries[i]
			if !e.Terminal() && !e.Claimed() {
				e.State = codex.ResetAutomationCancelled
				e.UpdatedAt = now
			}
		}
		state.Entries = append(state.Entries, entries...)
		if !existed {
			state.Enabled = true
		}
		if change.Mode != "" {
			state.Mode = change.Mode
		}
		state.AutoEnrol = state.Enabled && state.Mode == codex.ResetAutomationAdaptive
		state.PlanValid = true
		state.PlanError = ""
		state.LastReplanAt = resetTimePointer(now)
		state.NextReplanAt = resetTimePointer(now.Add(5 * time.Minute))
		confirmation = true
		// Preview adaptive enrolment and timing before saving the schedule.
		invalidate = state.Mode == codex.ResetAutomationAdaptive
	case "add":
		snapshot, err := a.snapshot(ctx)
		if err != nil {
			return CodexResetSchedulePlan{}, err
		}
		account, err := snapshot.ResolveReference(change.Reference)
		if err != nil {
			return CodexResetSchedulePlan{}, err
		}
		inventory, err := a.listCredits(ctx, account)
		if err != nil {
			return CodexResetSchedulePlan{}, err
		}
		pending, err := a.Attempts.Pending(account.AccountKey)
		if err != nil {
			return CodexResetSchedulePlan{}, err
		}
		if len(pending) > 0 {
			return CodexResetSchedulePlan{}, errors.New("account has an unresolved reset attempt")
		}
		available := inventory.Credits[:0:0]
		for _, credit := range inventory.Credits {
			duplicate := false
			for _, e := range state.Entries {
				if e.AccountKey == account.AccountKey && e.CreditID == credit.ID && !e.Terminal() {
					duplicate = true
				}
			}
			if !duplicate {
				available = append(available, credit)
			}
		}
		selection, err := codex.SelectResetCredit(now, available, nil, change.CreditID)
		if err != nil {
			return CodexResetSchedulePlan{}, err
		}
		if err := validateManualAutomationTime(change.At, selection.Credit.ExpiresAt, now); err != nil {
			return CodexResetSchedulePlan{}, err
		}
		entry, err := newResetAutomationEntry(account, selection.Credit.ID, selection.Credit.ExpiresAt, now)
		if err != nil {
			return CodexResetSchedulePlan{}, err
		}
		entry.At = resetTimePointer(*change.At)
		entry.Pinned = true
		entry.Source = "manual"
		state.Entries = append(state.Entries, entry)
		confirmation = state.Enabled
		invalidate = true
	case "set":
		entry := state.Entry(change.EntryID)
		if entry == nil || entry.Terminal() || entry.Claimed() {
			return CodexResetSchedulePlan{}, errors.New("entry cannot be edited")
		}
		if (change.At == nil) == !change.FollowMode {
			return CodexResetSchedulePlan{}, errors.New("choose exactly one of --at or --follow-mode")
		}
		if change.FollowMode {
			entry.Pinned = false
			if state.Mode == codex.ResetAutomationAdaptive {
				entry.At = nil
			}
		} else {
			if err := validateManualAutomationTime(change.At, entry.ExpiresAt, now); err != nil {
				return CodexResetSchedulePlan{}, err
			}
			entry.At = resetTimePointer(*change.At)
			entry.Pinned = true
		}
		entry.State = codex.ResetAutomationPending
		entry.LastError = ""
		entry.UpdatedAt = now
		entry.NextAttemptAt = nil
		confirmation = state.Enabled
		invalidate = true
	case "mode":
		if change.Mode != codex.ResetAutomationFixed && change.Mode != codex.ResetAutomationAdaptive {
			return CodexResetSchedulePlan{}, errors.New("mode must be fixed or adaptive")
		}
		if state.Mode == codex.ResetAutomationAdaptive && change.Mode == codex.ResetAutomationFixed {
			state.PlanError = ""
			for i := range state.Entries {
				e := &state.Entries[i]
				if e.Terminal() || e.Pinned || e.Claimed() {
					continue
				}
				if !state.PlanValid {
					e.At = nil
				}
				if e.At == nil {
					e.State = codex.ResetAutomationBlocked
					e.LastError = "time_required"
				} else {
					e.State = codex.ResetAutomationPending
					e.LastError = ""
				}
			}
		}
		state.Mode = change.Mode
		state.AutoEnrol = state.Enabled && state.Mode == codex.ResetAutomationAdaptive
		confirmation = state.Enabled
		invalidate = true
	case "enable":
		state.Enabled = true
		state.AutoEnrol = state.Mode == codex.ResetAutomationAdaptive
		confirmation = true
		invalidate = true
	case "disable":
		state.Enabled = false
	case "remove", "cancel":
		found := change.Action == "cancel"
		for i := range state.Entries {
			entry := &state.Entries[i]
			if change.Action == "remove" && entry.ID != change.EntryID {
				continue
			}
			found = true
			if !entry.Terminal() && !entry.Claimed() {
				entry.State = codex.ResetAutomationCancelled
				entry.UpdatedAt = now
			}
		}
		if !found {
			return CodexResetSchedulePlan{}, errors.New("entry not found")
		}
		if change.Action == "cancel" {
			state.Enabled = false
			state.AutoEnrol = false
		}
		invalidate = true
	default:
		return CodexResetSchedulePlan{}, errors.New("unknown schedule action")
	}
	if state.Mode != codex.ResetAutomationFixed && state.Mode != codex.ResetAutomationAdaptive {
		return CodexResetSchedulePlan{}, errors.New("mode must be fixed or adaptive")
	}
	if invalidate {
		state.PlanValid = false
		state.NextReplanAt = nil
		state.NextPace = nil
	}
	if invalidate && state.Enabled && state.Mode == codex.ResetAutomationAdaptive && change.Action != "remove" && change.Action != "cancel" {
		a.replanAutomationState(ctx, &state)
	}
	state.HintOnly = false
	return CodexResetSchedulePlan{State: state, ConfirmationRequired: confirmation, expectedRevision: revision, state: state}, nil
}

func (a *CodexResetApp) ApplySchedule(ctx context.Context, plan CodexResetSchedulePlan) (codex.ResetAutomationState, error) {
	return a.Schedule.Update(ctx, func(state *codex.ResetAutomationState) error {
		if state.Revision != plan.expectedRevision {
			return errResetScheduleChanged
		}
		*state = plan.state
		return nil
	})
}

func newResetAutomationEntry(account codex.ResetAccount, creditID string, expiresAt *time.Time, now time.Time) (codex.ResetAutomationEntry, error) {
	var id [12]byte
	if _, err := rand.Read(id[:]); err != nil {
		return codex.ResetAutomationEntry{}, err
	}
	return codex.ResetAutomationEntry{ID: hex.EncodeToString(id[:]), AccountKey: account.AccountKey, AccountID: account.AccountID, Email: account.Email, CreditID: creditID, ExpiresAt: expiresAt, State: codex.ResetAutomationPending, UpdatedAt: now}, nil
}
func resetTimePointer(at time.Time) *time.Time {
	if at.IsZero() {
		return nil
	}
	at = at.UTC()
	return &at
}
func validateAutomationTime(at, expiry *time.Time) error {
	if at == nil || at.IsZero() {
		return errors.New("valid --at timestamp required")
	}
	if expiry != nil && !at.Before(*expiry) {
		return errors.New("scheduled time must precede credit expiry")
	}
	return nil
}

func validateManualAutomationTime(at, expiry *time.Time, now time.Time) error {
	if err := validateAutomationTime(at, expiry); err != nil {
		return err
	}
	if at.Before(now) {
		return errors.New("manual reset time must not be in the past")
	}
	return nil
}

// replanAutomationState discovers credits using the same inventory as the forecast.
// The caller fences persistence against the revision that supplied these inputs.
func (a *CodexResetApp) replanAutomationState(ctx context.Context, state *codex.ResetAutomationState) {
	now := a.now()
	inputs, err := a.readResetRecommendation(ctx, true, now, state)
	unresolved, attemptsErr := a.unresolvedResetAccounts(*state, inputs.portfolio.Accounts)
	var recommendation resetPlanSample
	var entries []codex.ResetAutomationEntry
	planError := "recommendation_incomplete"
	if attemptsErr != nil {
		planError = "attempts_unavailable"
	} else if err == nil && len(inputs.blockers) == 0 {
		var constraints *aggregate.ResetScheduleConstraints
		constraints, entries, err = adaptiveResetCredits(*state, inputs, unresolved)
		if err == nil {
			recommendation, err = inputs.recommend(constraints)
		}
		if err == nil && recommendation.Complete {
			planError = ""
			state.Entries = append(state.Entries, entries...)
		}
	}
	state.LastReplanAt = resetTimePointer(now)
	state.NextReplanAt = resetTimePointer(now.Add(5 * time.Minute))
	if state.DemandHint.Active(now) && state.DemandHint.Until.Before(*state.NextReplanAt) {
		state.NextReplanAt = resetTimePointer(state.DemandHint.Until)
	}
	previousPlan := state.WeeklyPlan
	state.WeeklyPlan = nil
	state.PlanValid = planError == ""
	state.PlanError = planError
	state.NextPace = nil
	if state.PlanValid {
		state.NextPace = recommendation.NextPace
		if p := recommendation.WeeklyPlan; p != nil {
			uncertain := false
			for _, key := range p.Accounts {
				if unresolved[codex.AccountKey(key)] {
					uncertain = true
					break
				}
			}
			if !uncertain {
				p.Revision = state.Revision + 1
				p.DriftPct = previousPlan.DriftAt(inputs.portfolio.Now, inputs.portfolio.GlobalResetAt, inputs.portfolio.Accounts)
				state.WeeklyPlan = p
				if len(p.PaceTargets) > 1 && p.PaceTargets[0].Until.Before(*state.NextReplanAt) {
					state.NextReplanAt = resetTimePointer(p.PaceTargets[0].Until)
				}
			}
		}
	}
	for i := range state.Entries {
		entry := &state.Entries[i]
		if unresolved[entry.AccountKey] || entry.Terminal() || entry.Pinned || entry.Claimed() {
			continue
		}
		if !state.PlanValid {
			entry.State = codex.ResetAutomationBlocked
			entry.LastError = state.PlanError
			continue
		}
		entry.At = nil
		entry.UseBy = nil
		entry.State = codex.ResetAutomationPending
		entry.LastError = "credit_unavailable"
		for _, item := range recommendation.Items {
			if item.CreditID == entry.CreditID && item.AccountKey == string(entry.AccountKey) {
				entry.LastError = "not_yet_useful"
				entry.Confidence = string(item.Confidence)
				if item.Status == aggregate.ResetScheduled || item.Status == aggregate.ResetDueNow {
					entry.At = resetTimePointer(item.UseAt)
					entry.UseBy = resetTimePointer(item.UseBy)
					entry.LastError = ""
				}
				break
			}
		}
		entry.UpdatedAt = now
	}
	if gap := adaptiveResetRunoutCheck(*state); !gap.IsZero() && gap.Before(*state.NextReplanAt) {
		state.NextReplanAt = resetTimePointer(gap)
	}
	if state.PlanValid && recommendation.NextAccountKey != "" {
		next, ok := state.WithAnnouncedReset(now, inputs.portfolio.GlobalResetAt).NextResetAccount(now)
		if !ok || string(next) != recommendation.NextAccountKey {
			state.PlanValid = false
			state.PlanError = "reserve_order_changed"
			state.WeeklyPlan = nil
			state.NextPace = nil
			for i := range state.Entries {
				entry := &state.Entries[i]
				if !entry.Terminal() && !entry.Pinned && entry.State == codex.ResetAutomationPending {
					entry.State = codex.ResetAutomationBlocked
					entry.LastError = state.PlanError
				}
			}
		}
	}
	if state.PlanValid && a.ObservePlan != nil {
		a.ObservePlan(recommendation.input, recommendation.ResetSchedule)
	}
}

func (a *CodexResetApp) unresolvedResetAccounts(state codex.ResetAutomationState, accounts []aggregate.ResetScheduleAccountInput) (map[codex.AccountKey]bool, error) {
	unresolved := make(map[codex.AccountKey]bool)
	if a.Attempts == nil {
		return unresolved, errors.New("reset attempt storage unavailable")
	}
	for _, entry := range state.Entries {
		if entry.Claimed() {
			unresolved[entry.AccountKey] = true
		}
	}
	for _, account := range accounts {
		key := codex.AccountKey(account.Key)
		if unresolved[key] {
			continue
		}
		pending, err := a.Attempts.Pending(key)
		if err != nil {
			return unresolved, err
		}
		unresolved[key] = len(pending) > 0
	}
	return unresolved, nil
}

func adaptiveResetCredits(state codex.ResetAutomationState, inputs codexResetRecommendationInputs, unresolved map[codex.AccountKey]bool) (*aggregate.ResetScheduleConstraints, []codex.ResetAutomationEntry, error) {
	now := inputs.portfolio.Now
	tracked := make(map[aggregate.ResetScheduleCreditRef]codex.ResetAutomationEntry, len(state.Entries))
	for _, entry := range state.Entries {
		ref := aggregate.ResetScheduleCreditRef{AccountKey: string(entry.AccountKey), CreditID: entry.CreditID}
		if _, exists := tracked[ref]; !exists || !entry.Terminal() {
			tracked[ref] = entry
		}
	}

	var nextAccount codex.AccountKey
	if inputs.reserve.Window != "" && state.PlanValid {
		// Refresh the previous reserve order before preserving it in this plan.
		state.LastReplanAt = resetTimePointer(now)
		state.NextReplanAt = resetTimePointer(now.Add(5 * time.Minute))
		nextAccount, _ = state.WithAnnouncedReset(now, inputs.portfolio.GlobalResetAt).NextResetAccount(now)
	}
	constraints := &aggregate.ResetScheduleConstraints{}
	var added []codex.ResetAutomationEntry
	for _, account := range inputs.portfolio.Accounts {
		key := codex.AccountKey(account.Key)
		if unresolved[key] {
			continue
		}
		for _, credit := range account.Credits {
			if credit.ID == "" || !credit.Supported || credit.GrantedAt.After(now) || (credit.ExpiresAt != nil && !credit.ExpiresAt.After(now)) {
				continue
			}
			ref := aggregate.ResetScheduleCreditRef{AccountKey: account.Key, CreditID: credit.ID}
			entry, known := tracked[ref]
			if known && entry.Terminal() {
				continue
			}
			if entry.Pinned && entry.LastError == "announced_reset" {
				continue // An overdue pin waits for fresh weekly depletion.
			}
			if !known {
				if !state.AutoEnrol {
					continue
				}
				identity := codex.ResetAccount{AccountKey: key, AccountID: account.AccountID, Email: account.Email}
				entry, err := newResetAutomationEntry(identity, credit.ID, credit.ExpiresAt, now)
				if err != nil {
					return nil, nil, err
				}
				entry.Source = "adaptive"
				added = append(added, entry)
			}
			constraints.AllowedCredits = append(constraints.AllowedCredits, ref)
			if entry.Pinned && entry.At != nil {
				constraints.FixedUses = append(constraints.FixedUses, aggregate.ResetScheduleFixedUse{AccountKey: account.Key, CreditID: credit.ID, At: *entry.At})
			}
			if key == nextAccount {
				constraints.NextAccountKey = account.Key
			}
		}
	}
	return constraints, added, nil
}

// Recheck observed quota at the projected gap if a flexible reset is dated
// later. A forecast alone cannot authorise replacing any remaining quota.
func adaptiveResetRunoutCheck(state codex.ResetAutomationState) time.Time {
	plan := state.WeeklyPlan
	if !state.PlanValid || plan == nil || !plan.FreeGapAt.After(plan.AsOf) ||
		(state.LastReplanAt != nil && !plan.FreeGapAt.After(*state.LastReplanAt)) ||
		(!plan.GlobalResetAt.IsZero() && !plan.FreeGapAt.Before(plan.GlobalResetAt)) {
		return time.Time{}
	}
	for _, entry := range state.Entries {
		if entry.State == codex.ResetAutomationPending && canAdvanceReset(entry, plan.FreeGapAt) && entry.At.After(plan.FreeGapAt) {
			return plan.FreeGapAt
		}
	}
	return time.Time{}
}

// StepSchedule performs at most one reset. Its cross-process lock also protects
// restart recovery; schedule edits use a separate short-lived store lock.
func (a *CodexResetApp) StepSchedule(ctx context.Context) error {
	if a.SharedPlanning != nil {
		var reconcileErr error
		if a.SharedReset != nil {
			// Receipt replay still runs while the coordinator policy is paused.
			reconcileErr = a.reconcileSharedPlanning(ctx)
		}
		if err := a.SharedPlanning.Refresh(ctx, a, false); err != nil && a.SharedReset != nil {
			return errors.Join(err, reconcileErr)
		}
	}
	state, err := a.Schedule.Load()
	if err != nil {
		return err
	}
	if err := a.cleanupScheduleAttempts(state); err != nil {
		return err
	}
	if !state.Enabled {
		return nil
	}
	hasWork := false
	for _, e := range state.Entries {
		if !e.Terminal() {
			hasWork = true
			break
		}
	}
	if !hasWork && (!state.AutoEnrol || (state.NextReplanAt != nil && state.NextReplanAt.After(a.now()))) {
		return nil
	}

	lock, err := a.Schedule.AcquireExecutor()
	if errors.Is(err, fsutil.ErrExclusiveLockHeld) {
		return err
	}
	if err != nil {
		return err
	}
	defer lock.Close()
	state, err = a.Schedule.Load()
	if err != nil {
		return err
	}
	if !state.Enabled {
		return nil
	}
	if err := a.cleanupScheduleAttempts(state); err != nil {
		return err
	}

	now := a.now()
	if a.SharedReset != nil && (state.SharedPlan == nil || state.SharedPlan.At(now).State != "current" || !state.PlanValid) {
		return nil
	}
	announced := a.AnnouncedResetAt(ctx, now)
	needsReplan := state.NextReplanAt == nil || !state.NextReplanAt.After(now) ||
		(state.WeeklyPlan != nil && !state.WeeklyPlan.GlobalResetAt.Equal(announced))
	if state.PlanValid {
		if gap := adaptiveResetRunoutCheck(state); !gap.IsZero() && !now.Before(gap) {
			needsReplan = true
		}
		for _, entry := range state.Entries {
			if !entry.Terminal() && !entry.Pinned && !entry.Claimed() && entry.At != nil && !entry.At.After(now) {
				needsReplan = true
			}
		}
	}
	if a.SharedReset == nil && state.Mode == codex.ResetAutomationAdaptive && needsReplan {
		revision := state.Revision
		a.replanAutomationState(ctx, &state)
		state, err = a.Schedule.Update(ctx, func(current *codex.ResetAutomationState) error {
			if current.Revision != revision || !current.Enabled || current.Mode != codex.ResetAutomationAdaptive {
				return errResetScheduleChanged
			}
			*current = state
			return nil
		})
		if errors.Is(err, errResetScheduleChanged) {
			return nil
		}
		if err != nil {
			return err
		}
	}
	now = a.now() // A fresh due-now plan was generated after the initial clock read.
	entries := append([]codex.ResetAutomationEntry(nil), state.Entries...)
	sort.SliceStable(entries, func(i, j int) bool {
		if entries[i].At == nil {
			return false
		}
		if entries[j].At == nil {
			return true
		}
		return entries[i].At.Before(*entries[j].At)
	})
	for _, entry := range entries {
		if entry.Terminal() {
			continue
		}
		retry := entry.Claimed()
		if a.Attempts == nil {
			return errors.New("reset attempt storage unavailable")
		}
		pending, err := a.Attempts.Pending(entry.AccountKey)
		if err != nil {
			return err
		}
		for _, attempt := range pending {
			if attempt.CreditID == entry.CreditID {
				retry = true
			}
		}
		if retry && a.SharedReset != nil {
			continue // The separate receipt and provider-observation paths own recovery.
		}
		if entry.NextAttemptAt != nil && entry.NextAttemptAt.After(now) {
			continue
		}
		if !retry && entry.ExpiresAt != nil && !entry.ExpiresAt.After(now) {
			return a.finishAutomationEntry(ctx, state.Revision, entry.ID, codex.ResetAutomationMissed, "credit_expired")
		}
		if !retry && (entry.At == nil || entry.At.After(now)) {
			continue
		}
		if (a.SharedReset != nil || (!retry && state.Mode == codex.ResetAutomationAdaptive && !entry.Pinned)) && !state.PlanValid {
			continue
		}
		if !retry {
			if quota.KeepCreditForAnnouncedReset(now, announced, entry.ExpiresAt) {
				if (entry.Pinned || state.Mode == codex.ResetAutomationFixed) && entry.LastError != "announced_reset" {
					// Preserve the pin and remember why it went overdue, so
					// it cannot replace fresh quota once the announcement ends.
					state, err = a.holdFixedResetForAnnouncement(ctx, state.Revision, entry.ID)
					if errors.Is(err, errResetScheduleChanged) {
						return nil
					}
					if err != nil {
						return err
					}
				}
				continue
			}
		}
		return a.executeAutomationEntry(ctx, state, entry, false)
	}
	return nil
}

func (a *CodexResetApp) holdFixedResetForAnnouncement(ctx context.Context, revision uint64, id string) (codex.ResetAutomationState, error) {
	return a.Schedule.Update(ctx, func(current *codex.ResetAutomationState) error {
		entry := current.Entry(id)
		if current.Revision != revision || entry == nil {
			return errResetScheduleChanged
		}
		entry.LastError = "announced_reset"
		return nil
	})
}

// RedeemScheduledReset advances one timed adaptive credit for an account that a
// request has exhausted. The ordinary executor owns the same durable claim.
func (a *CodexResetApp) RedeemScheduledReset(ctx context.Context, accounts []codex.AccountKey) (codex.AccountKey, error) {
	started := a.now()
	account, err := a.redeemScheduledReset(ctx, accounts)
	if account != "" || a.SharedReset == nil || ctx.Err() != nil {
		return account, err
	}
	// The local executor lock has been released. A remote winner can still
	// confirm its refill when the local schedule has no actionable entry.
	peer, peerErr := a.awaitSharedReset(ctx, accounts, started)
	if peer != "" {
		return peer, nil
	}
	return "", errors.Join(err, peerErr)
}

func (a *CodexResetApp) redeemScheduledReset(ctx context.Context, accounts []codex.AccountKey) (codex.AccountKey, error) {
	if a.SharedReset != nil && a.SharedPlanning != nil {
		if err := a.SharedPlanning.Refresh(ctx, a, true); err != nil {
			return "", err
		}
	}

	state, err := a.Schedule.Load()
	if err != nil || !state.FreshAdaptivePlan(a.now()) {
		return "", err
	}
	var candidates []codex.ResetAutomationEntry
	now := a.now()
	for _, entry := range state.Entries {
		if slices.Contains(accounts, entry.AccountKey) && canAdvanceReset(entry, now) {
			candidates = append(candidates, entry)
		}
	}
	if len(candidates) == 0 {
		return "", nil
	}
	announced := a.AnnouncedResetAt(ctx, now)
	candidates = slices.DeleteFunc(candidates, func(entry codex.ResetAutomationEntry) bool {
		return quota.KeepCreditForAnnouncedReset(now, announced, entry.ExpiresAt)
	})
	if len(candidates) == 0 {
		return "", nil
	}
	slices.SortStableFunc(candidates, func(a, b codex.ResetAutomationEntry) int { return a.At.Compare(*b.At) })

	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		lock, err := a.Schedule.AcquireExecutor()
		if err == nil {
			defer lock.Close()
			break
		}
		if !errors.Is(err, fsutil.ErrExclusiveLockHeld) {
			return "", err
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	state, err = a.Schedule.Load()
	if err != nil {
		return "", err
	}
	checked := make(map[codex.AccountKey]bool)
	for _, candidate := range candidates {
		entry := state.Entry(candidate.ID)
		if entry == nil || entry.AccountKey != candidate.AccountKey || entry.CreditID != candidate.CreditID {
			continue
		}
		if completedReset(entry) {
			return entry.AccountKey, nil // The background executor won the claim.
		}
		now = a.now()
		if checked[entry.AccountKey] || !state.FreshAdaptivePlan(now) || entry.State != codex.ResetAutomationPending || !canAdvanceReset(*entry, now) {
			continue
		}
		checked[entry.AccountKey] = true
		executeErr := a.executeAutomationEntry(ctx, state, *entry, true)
		saved, err := a.Schedule.Load()
		if err != nil {
			return "", errors.Join(executeErr, err)
		}
		if completedReset(saved.Entry(candidate.ID)) {
			return candidate.AccountKey, nil
		}
		if executeErr != nil {
			return "", executeErr
		}
		if saved.Revision != state.Revision {
			return "", nil // A claim or schedule edit needs reconciliation first.
		}
	}
	return "", nil
}

func canAdvanceReset(entry codex.ResetAutomationEntry, now time.Time) bool {
	return !entry.Pinned && entry.At != nil && entry.LastError == "" && entry.NextAttemptAt == nil &&
		(entry.ExpiresAt == nil || (entry.ExpiresAt.After(now) && entry.At.Before(*entry.ExpiresAt))) &&
		(entry.State == codex.ResetAutomationPending || entry.Claimed())
}

func completedReset(entry *codex.ResetAutomationEntry) bool {
	return entry != nil && entry.State == codex.ResetAutomationCompleted &&
		(entry.Outcome == codex.ConsumeReset || entry.Outcome == codex.ConsumeAlreadyRedeemed)
}

func (a *CodexResetApp) cleanupScheduleAttempts(state codex.ResetAutomationState) error {
	if a.Attempts == nil {
		return nil
	}
	for _, entry := range state.Entries {
		if !entry.Terminal() || entry.Outcome == "" {
			continue
		}
		pending, err := a.Attempts.Pending(entry.AccountKey)
		if err != nil {
			return err
		}
		for _, attempt := range pending {
			// The shared receipt may only be retired after its coordinator
			// acknowledges it. A local terminal entry cannot prove that.
			if attempt.Shared == nil && attempt.CreditID == entry.CreditID {
				if err := a.Attempts.Remove(entry.AccountKey, entry.CreditID); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (a *CodexResetApp) executeAutomationEntry(ctx context.Context, state codex.ResetAutomationState, entry codex.ResetAutomationEntry, early bool) error {
	originalSource, quotaRecovery := strings.CutPrefix(entry.Source, codex.ResetAutomationQuotaRecoverySourcePrefix)
	// A crash between the schedule claim and attempt creation, or an older
	// manual client, can leave a durable claim without its replay record.
	// Rebuild only that claimed credit's deterministic request; never select a replacement.
	if a.SharedReset == nil && entry.Claimed() {
		pending, err := a.Attempts.Pending(entry.AccountKey)
		if err != nil {
			return a.blockAutomationEntry(ctx, state.Revision, entry, err)
		}
		found := false
		for _, attempt := range pending {
			if attempt.CreditID == entry.CreditID {
				found = true
			}
		}
		if !found {
			if len(pending) != 0 {
				return a.blockAutomationEntry(ctx, state.Revision, entry, resetAppError("consume_indeterminate", errors.New("account has an unresolved reset attempt")))
			}
			if quotaRecovery {
				// A request-triggered claim without an attempt never reached POST.
				// Restore its planned time and require fresh depletion on the next use.
				_, err := a.Schedule.Update(ctx, func(current *codex.ResetAutomationState) error {
					e := current.Entry(entry.ID)
					if current.Revision != state.Revision || e == nil {
						return errResetScheduleNoWork
					}
					e.State, e.Source, e.LastError = codex.ResetAutomationPending, originalSource, ""
					e.NextAttemptAt = nil
					e.UpdatedAt = a.now()
					return nil
				})
				if errors.Is(err, errResetScheduleNoWork) {
					return nil
				}
				return err
			}
			if _, err := a.Attempts.Ensure(entry.AccountKey, entry.CreditID, entry.UpdatedAt); err != nil {
				return a.blockAutomationEntry(ctx, state.Revision, entry, err)
			}
		}
	}
	// Target-only preflight keeps explicit fixed authority independent of forecast failures.
	block := func(cause error) error {
		if early {
			return cause
		}
		return a.blockAutomationEntry(ctx, state.Revision, entry, cause)
	}
	plan, err := a.prepareUse(ctx, string(entry.AccountKey), entry.CreditID, false)
	plan.sharedPinned, plan.sharedRecovery = entry.Pinned, early
	if err != nil {
		return block(err)
	}
	if plan.account.AccountKey != entry.AccountKey || plan.AccountID != entry.AccountID {
		return block(errors.New("account_identity_changed"))
	}
	if early && plan.selection.Resume {
		return nil // Leave unresolved attempts to their existing executor.
	}
	if len(plan.CurrentWindows) == 0 {
		return block(errors.New("usage_windows_invalid"))
	}
	if !plan.selection.Resume {
		now := a.now()
		if quota.KeepCreditForAnnouncedReset(now, a.AnnouncedResetAt(ctx, now), plan.Credit.ExpiresAt) {
			if !early && (entry.Pinned || state.Mode == codex.ResetAutomationFixed) && entry.LastError != "announced_reset" {
				_, err := a.holdFixedResetForAnnouncement(ctx, state.Revision, entry.ID)
				if !errors.Is(err, errResetScheduleChanged) {
					return err
				}
			}
			return nil
		}
		weekly, hasWeekly := plan.CurrentWindows[quota.Window7Day]
		if !hasWeekly {
			if early {
				return nil
			}
			reason := "weekly_quota_unavailable"
			if entry.LastError == "announced_reset" {
				reason = entry.LastError
			}
			return a.finishAutomationEntry(ctx, state.Revision, entry.ID, codex.ResetAutomationBlocked, reason)
		}
		remaining := float64(weekly.RemainingPct)
		if weekly.RemainingPctExact != nil {
			remaining = *weekly.RemainingPctExact
		}
		if !time.Unix(weekly.ResetAtUnix, 0).After(a.now()) || !finiteResetRemaining(remaining) {
			return block(errors.New("usage_windows_invalid"))
		}
		if entry.LastError == "announced_reset" && remaining > 0 {
			return a.finishAutomationEntry(ctx, state.Revision, entry.ID, codex.ResetAutomationBlocked, "announced_reset")
		}
		if state.Mode == codex.ResetAutomationAdaptive && !entry.Pinned {
			if remaining > 0 {
				if early {
					return nil
				}
				_, err := a.Schedule.Update(ctx, func(current *codex.ResetAutomationState) error {
					e := current.Entry(entry.ID)
					if current.Revision != state.Revision || e == nil {
						return errResetScheduleChanged
					}
					e.At = nil
					e.UseBy = nil
					e.LastError = "quota_remaining"
					current.PlanValid = false
					current.NextPace = nil
					current.NextReplanAt = resetTimePointer(a.now().Add(5 * time.Minute))
					return nil
				})
				if errors.Is(err, errResetScheduleChanged) {
					return nil
				}
				return err
			}
		} else if remaining == 100 {
			return a.finishAutomationEntry(ctx, state.Revision, entry.ID, codex.ResetAutomationSkipped, "nothing_to_reset")
		}
	}
	// The claim and durable attempt precede the POST. Cancellation before this
	// lock wins; later edits cannot revoke a request already sent upstream.
	claim := func() error {
		_, err := a.Schedule.Update(ctx, func(current *codex.ResetAutomationState) error {
			e := current.Entry(entry.ID)
			if !current.Enabled || current.Revision != state.Revision || e == nil || e.Terminal() ||
				(early && !current.FreshAdaptivePlan(a.now())) {
				return errResetScheduleNoWork
			}
			if !plan.selection.Resume && plan.Credit.ExpiresAt != nil && !plan.Credit.ExpiresAt.After(a.now()) {
				return errResetScheduleNoWork
			}
			e.State = codex.ResetAutomationRunning
			e.LastError = ""
			e.UpdatedAt = a.now()
			if early || quotaRecovery {
				// A legacy worker must wait for the original date and recheck
				// quota if a crash leaves this claim without a durable attempt.
				e.State = codex.ResetAutomationBlocked
			}
			if early {
				e.Source = codex.ResetAutomationQuotaRecoverySourcePrefix + e.Source
			}
			return nil
		})
		return err
	}
	if a.ScheduleClaim != nil {
		err = a.ScheduleClaim(ctx, claim)
	} else {
		err = claim()
	}
	if errors.Is(err, errResetScheduleNoWork) {
		return nil
	}
	if err != nil {
		return err
	}
	result, consumeErr := a.executeUse(ctx, plan, true)
	unstarted := false
	if early && consumeErr != nil {
		pending, err := a.Attempts.Pending(entry.AccountKey)
		unstarted = err == nil && len(pending) == 0
	}
	// Completion merges into current state; it never restores old mode/enabled flags.
	_, saveErr := a.Schedule.Update(context.WithoutCancel(ctx), func(current *codex.ResetAutomationState) error {
		e := current.Entry(entry.ID)
		if e == nil {
			return errors.New("claimed reset entry missing")
		}
		e.UpdatedAt = a.now()
		e.NextAttemptAt = nil
		if consumeErr != nil {
			if unstarted {
				e.State, e.Source, e.LastError = codex.ResetAutomationPending, originalSource, ""
				return nil
			}
			e.State = codex.ResetAutomationRetrying
			if early || quotaRecovery {
				e.State = codex.ResetAutomationBlocked
			}
			e.LastError = resetAutomationErrorCode(consumeErr)
			e.NextAttemptAt = resetTimePointer(a.now().Add(time.Minute))
			return nil
		}
		e.Source = originalSource
		applyAutomationUseResult(current, e, result, a.now())
		if (early || quotaRecovery) && completedReset(e) {
			// Keep the trigger in the existing v1 source field for retained readers.
			e.Source = codex.ResetAutomationQuotaRecoverySourcePrefix + originalSource
		}
		return nil
	})
	if consumeErr == nil && saveErr == nil {
		if err := a.Attempts.Remove(entry.AccountKey, entry.CreditID); err != nil {
			_, warningErr := a.Schedule.Update(context.WithoutCancel(ctx), func(current *codex.ResetAutomationState) error {
				if e := current.Entry(entry.ID); e != nil {
					e.Warnings = append(e.Warnings, "attempt_cleanup_failed")
				}
				return nil
			})
			return errors.Join(err, warningErr)
		}
	}
	return errors.Join(consumeErr, saveErr)
}

func (a *CodexResetApp) reconcileManualAutomationUse(ctx context.Context, plan CodexResetUsePlan, result CodexResetUseResult) error {
	_, err := a.Schedule.Update(ctx, func(state *codex.ResetAutomationState) error {
		for i := range state.Entries {
			entry := &state.Entries[i]
			if entry.AccountKey == plan.account.AccountKey && entry.CreditID == plan.Credit.ID && !entry.Terminal() {
				applyAutomationUseResult(state, entry, result, a.now())
				return nil
			}
		}
		return errResetScheduleNoWork
	})
	if errors.Is(err, errResetScheduleNoWork) {
		return nil
	}
	return err
}

func applyAutomationUseResult(state *codex.ResetAutomationState, entry *codex.ResetAutomationEntry, result CodexResetUseResult, now time.Time) {
	entry.UpdatedAt = now
	entry.NextAttemptAt = nil
	entry.Outcome = result.Outcome
	entry.LastError = ""
	entry.Warnings = nil
	for _, warning := range result.Warnings {
		entry.Warnings = append(entry.Warnings, warning.Code)
	}
	switch result.Outcome {
	case codex.ConsumeReset, codex.ConsumeAlreadyRedeemed:
		entry.State = codex.ResetAutomationCompleted
	case codex.ConsumeNothingToReset:
		entry.State = codex.ResetAutomationSkipped
	default:
		entry.State = codex.ResetAutomationMissed
		entry.LastError = "no_credit"
	}
	state.PlanValid = false
	state.NextReplanAt = nil
	// Keep an active phase as a hint for the fresh plan. An invalid plan
	// remains hidden until new balances and inventory confirm the guidance.
	if phase := state.NextPace; phase != nil &&
		(result.Outcome != codex.ConsumeReset || now.Before(phase.From) || !now.Before(phase.Until)) {
		state.NextPace = nil
	}
}

func finiteResetRemaining(value float64) bool { return value >= 0 && value <= 100 }

func resetAutomationErrorCode(err error) string {
	var typed *CodexResetError
	if errors.As(err, &typed) {
		return typed.Code
	}
	return "preflight_failed"
}
func (a *CodexResetApp) blockAutomationEntry(ctx context.Context, revision uint64, entry codex.ResetAutomationEntry, cause error) error {
	_, err := a.Schedule.Update(ctx, func(state *codex.ResetAutomationState) error {
		if state.Revision != revision {
			return errResetScheduleChanged
		}
		e := state.Entry(entry.ID)
		if e == nil || e.Terminal() {
			return nil
		}
		if !e.Claimed() {
			e.State = codex.ResetAutomationBlocked
		}
		if e.LastError != "announced_reset" {
			e.LastError = resetAutomationErrorCode(cause)
		}
		e.NextAttemptAt = resetTimePointer(a.now().Add(time.Minute))
		e.UpdatedAt = a.now()
		return nil
	})
	if errors.Is(err, errResetScheduleChanged) {
		return nil
	}
	return errors.Join(cause, err)
}
func (a *CodexResetApp) finishAutomationEntry(ctx context.Context, revision uint64, id string, status codex.ResetAutomationEntryState, reason string) error {
	_, err := a.Schedule.Update(ctx, func(state *codex.ResetAutomationState) error {
		if state.Revision != revision {
			return errResetScheduleChanged
		}
		e := state.Entry(id)
		if e == nil || e.Terminal() {
			return nil
		}
		e.State = status
		e.LastError = reason
		e.UpdatedAt = a.now()
		if status == codex.ResetAutomationBlocked {
			e.NextAttemptAt = resetTimePointer(e.UpdatedAt.Add(5 * time.Minute))
		}
		state.PlanValid = false
		state.NextReplanAt = nil
		state.NextPace = nil
		return nil
	})
	if errors.Is(err, errResetScheduleChanged) {
		return nil
	}
	return err
}
