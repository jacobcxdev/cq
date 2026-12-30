package app

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"math"
	"reflect"
	"slices"
	"sync"
	"time"

	"github.com/jacobcxdev/cq/internal/aggregate"
	"github.com/jacobcxdev/cq/internal/history"
	"github.com/jacobcxdev/cq/internal/provider"
	codex "github.com/jacobcxdev/cq/internal/provider/codex"
	"github.com/jacobcxdev/cq/internal/quota"
	"github.com/jacobcxdev/cq/internal/resetcoord"
)

type sharedProjection struct {
	revision               uint64
	owner                  string
	enabled                bool
	valid                  bool
	expires                time.Time
	plan                   *quota.WeeklyPlan
	nextPace               *quota.ResetPacePhase
	hint                   *quota.DemandHint
	planError              string
	entries                []codex.ResetAutomationEntry
	bankedCredits          *int
	nextCreditExpiry       time.Time
	accountCreditInventory map[string]quota.ResetCreditInventorySummary
}

func applySharedProjection(state *codex.ResetAutomationState, view sharedProjection) {
	entries := slices.DeleteFunc(state.Entries, func(entry codex.ResetAutomationEntry) bool {
		return !entry.Terminal() && !entry.Claimed()
	})
	for _, entry := range view.entries {
		i := slices.IndexFunc(entries, func(existing codex.ResetAutomationEntry) bool { return existing.ID == entry.ID })
		if i < 0 {
			entries = append(entries, entry)
		} else if entry.Terminal() && !entries[i].Terminal() {
			entries[i] = entry
		}
	}
	state.Enabled = view.enabled
	state.Mode = codex.ResetAutomationAdaptive
	state.AutoEnrol = false // Authority for auto-enrolment belongs to the coordinator.
	state.Entries = entries
	state.DemandHint = view.hint
	state.PlanValid = view.enabled && view.valid && view.plan != nil
	state.PlanError = view.planError
	state.WeeklyPlan, state.NextPace = nil, nil
	state.LastReplanAt = nil
	state.NextReplanAt = resetTimePointer(view.expires)
	state.SharedPlan = &quota.SharedResetPlanStatus{Revision: view.revision, Owner: view.owner, ExpiresAt: view.expires, Preview: !view.enabled,
		BankedCredits: view.bankedCredits, NextCreditExpiry: view.nextCreditExpiry, AccountCreditInventory: view.accountCreditInventory}
	if view.planError == "account_roster_mismatch" {
		state.SharedPlan.State = "roster_mismatch"
	}
	if view.plan == nil {
		return
	}
	plan := *view.plan
	plan.Revision = state.Revision + 1
	state.AnnouncedResetAt = plan.GlobalResetAt
	state.WeeklyPlan = &plan
	state.NextPace = view.nextPace
	state.LastReplanAt = resetTimePointer(plan.AsOf)
	state.SharedPlan.AsOf = plan.AsOf
}

const sharedObservationLifetime = 5 * time.Minute

var errSharedRosterMismatch = errors.New("shared reset planning requires identical accounts on every device")

type sharedCreditPlan struct {
	sample      resetPlanSample
	plan        *quota.WeeklyPlan
	actions     []resetcoord.Action
	nextPace    *quota.ResetPacePhase
	predecessor sharedPlanningContext
}

type sharedPlanningContext struct {
	continuePace       bool
	reserveNextAccount string
}

// buildSharedCredits uses one observation per physical account. Duplicate
// observations cannot add supply.
func buildSharedCredits(state resetcoord.State, now time.Time, replay *sharedPlanningContext) (sharedCreditPlan, error) {
	if state.RosterMismatch {
		return sharedCreditPlan{}, errSharedRosterMismatch
	}
	input := aggregate.ResetScheduleInput{Now: now, AdaptivePace: true,
		GlobalResetAt: sharedAnnouncedReset(state, now)}
	constraints := &aggregate.ResetScheduleConstraints{}
	input.Constraints = constraints
	accounts := make(map[string]resetcoord.Observation, len(state.Observations))
	for _, observed := range state.Observations {
		if observed.Account == "" || observed.ObservedAt < now.Add(-sharedObservationLifetime).Unix() ||
			observed.ObservedAt > now.Unix()+5 || observed.ResetAt <= now.Unix() {
			continue
		}
		if old, exists := accounts[observed.Account]; exists && old.ObservedAt >= observed.ObservedAt {
			continue
		}
		accounts[observed.Account] = observed
	}
	if len(accounts) == 0 {
		return sharedCreditPlan{}, errors.New("shared reset observations unavailable")
	}
	for _, key := range state.Accounts {
		if _, exists := accounts[key]; !exists {
			return sharedCreditPlan{}, errors.New("shared portfolio has a missing or stale account observation")
		}
	}
	if state.Hint.Active(now) {
		input.DemandHint = state.Hint.ForAccounts(slices.Sorted(maps.Keys(accounts)))
		if !input.DemandHint.Valid() {
			return sharedCreditPlan{}, errors.New("shared workload hint does not cover the current portfolio")
		}
	}
	blocked := make(map[string]bool)
	spent := make(map[resetcoord.GrantRef]bool)
	for _, claim := range state.Claims {
		switch {
		case claim.Outcome == resetcoord.Applied:
			spent[resetcoord.GrantRef{Account: claim.Account, Grant: claim.Grant}] = true
		case claim.State == resetcoord.Armed || claim.State == resetcoord.ClaimIndeterminate:
			blocked[claim.Account] = true
		}
	}
	pins := make(map[resetcoord.GrantRef]time.Time, len(state.Policy.Pins))
	for _, pin := range state.Policy.Pins {
		pins[pin.GrantRef] = sharedResetTime(pin.At)
	}
	for _, key := range slices.Sorted(maps.Keys(accounts)) {
		observed := accounts[key]
		account := newSharedPlanAccount(observed)
		for _, grant := range observed.Grants {
			ref := resetcoord.GrantRef{Account: key, Grant: grant.Grant}
			if !state.Policy.Enabled || blocked[key] || spent[ref] || slices.Contains(state.Policy.Holds, ref) {
				continue
			}
			at := pins[ref]
			if !state.Policy.AutoEnrol && at.IsZero() && !slices.Contains(state.Policy.AllowedGrants, ref) {
				continue
			}
			var expires *time.Time
			if grant.ExpiresAt != 0 {
				expires = resetTimePointer(sharedResetTime(grant.ExpiresAt))
				if !expires.After(now) {
					continue
				}
			}
			account.Credits = append(account.Credits, aggregate.ResetScheduleCreditInput{ID: grant.Grant, GrantedAt: sharedResetTime(grant.GrantedAt), ExpiresAt: expires, Supported: true})
			constraints.AllowedCredits = append(constraints.AllowedCredits, aggregate.ResetScheduleCreditRef{AccountKey: key, CreditID: grant.Grant})
			if !at.IsZero() {
				constraints.FixedUses = append(constraints.FixedUses, aggregate.ResetScheduleFixedUse{AccountKey: key, CreditID: grant.Grant, At: at})
			}
		}
		input.Accounts = append(input.Accounts, account)
	}
	input.Workloads = aggregate.ObservedResetWorkloads(input.Accounts)
	reserve, multipleReserves := sharedReserve(input.Accounts)
	predecessor := sharedPlanningContext{}
	if replay != nil {
		predecessor = *replay
	} else if previous := state.Plan; previous != nil && previous.PolicyRevision == state.Policy.Revision {
		if phase := sharedPublishedNextPace(previous); phase != nil {
			predecessor.continuePace = !now.Before(phase.From) && now.Before(phase.Until)
		}
		if !multipleReserves && reserve.Window != "" {
			predecessor.reserveNextAccount = sharedRevalidateReserveOrder(input, state, accounts)
		}
	}
	input.ContinuePace = predecessor.continuePace
	input.Constraints.NextAccountKey = predecessor.reserveNextAccount
	var result resetPlanSample
	if multipleReserves {
		result = resetPlanSample{input, aggregate.RecommendResetSchedule(input)}
	} else {
		result = recommendResetReserve(input, reserve)
	}
	if !result.Complete || result.WeeklyPlan == nil {
		return sharedCreditPlan{}, errors.New("shared reset recommendation incomplete")
	}
	actions := make([]resetcoord.Action, 0, len(result.Items))
	for _, item := range result.Items {
		if item.UseAt.IsZero() || (item.Status != aggregate.ResetScheduled && item.Status != aggregate.ResetDueNow) {
			continue
		}
		account := accounts[item.AccountKey]
		ref := resetcoord.GrantRef{Account: item.AccountKey, Grant: item.CreditID}
		for _, grant := range account.Grants {
			if grant.Grant != item.CreditID || quota.KeepCreditForAnnouncedReset(now, input.GlobalResetAt, resetTimePointer(sharedResetTime(grant.ExpiresAt))) {
				continue
			}
			at, pinned := item.UseAt, !pins[ref].IsZero()
			if pinned {
				at = pins[ref]
			}
			actions = append(actions, resetcoord.Action{GrantRef: ref,
				At: at.Unix(), ResetAt: account.ResetAt, ExpiresAt: grant.ExpiresAt, Pinned: pinned})
			break
		}
	}
	return sharedCreditPlan{sample: result, plan: result.WeeklyPlan, actions: actions, nextPace: result.NextPace, predecessor: predecessor}, nil
}

// A single reserve has the same look-ahead and first-credit release policy as
// standalone planning. Multiple devices can supply independent window gates.
func sharedReserve(accounts []aggregate.ResetScheduleAccountInput) (quota.ReservePolicy, bool) {
	var reserve quota.ReservePolicy
	for _, account := range accounts {
		for name, window := range account.Windows {
			if window.ReservePct == 0 {
				continue
			}
			if reserve.Window != "" {
				return quota.ReservePolicy{}, true
			}
			reserve = quota.ReservePolicy{AccountKey: account.Key, Window: name, Percent: window.ReservePct}
		}
	}
	return reserve, false
}

// The continuation can be absent from the public decision when its next
// target depends on a credit. Read that public phase only for legacy plans.
func sharedPublishedNextPace(plan *resetcoord.Plan) *quota.ResetPacePhase {
	if plan.NextPace != nil {
		return plan.NextPace
	}
	var legacy struct {
		NextPace *quota.ResetPacePhase `json:"next_pace"`
	}
	if json.Unmarshal(plan.Decision, &legacy) == nil {
		return legacy.NextPace
	}
	return nil
}

func sharedRevalidateReserveOrder(input aggregate.ResetScheduleInput, state resetcoord.State, accounts map[string]resetcoord.Observation) string {
	// A plan's TTL gates execution. Preserve its earlier reserve order when
	// the latest observations still qualify the same credit and weekly epoch.
	var first resetcoord.Action
	for _, action := range state.Plan.Actions {
		seen, ok := accounts[action.Account]
		allowed := slices.Contains(input.Constraints.AllowedCredits, aggregate.ResetScheduleCreditRef{AccountKey: action.Account, CreditID: action.Grant})
		if ok && allowed && seen.ResetAt == action.ResetAt &&
			(action.ExpiresAt == 0 || action.ExpiresAt > input.Now.Unix()) &&
			!quota.KeepCreditForAnnouncedReset(input.Now, input.GlobalResetAt, resetTimePointer(sharedResetTime(action.ExpiresAt))) &&
			(first.Account == "" || action.At < first.At) {
			first = action
		}
	}
	return first.Account
}

func sharedPlanningDecision(state resetcoord.State, ids *resetcoord.IdentityMap, local []aggregate.ResetScheduleAccountInput, now time.Time) (resetcoord.PublishRequest, resetPlanSample, error) {
	input, localOrder := sharedStateWithLocalKeys(state, ids, local, now)
	result, err := buildSharedCredits(input, now, nil)
	if err != nil {
		return resetcoord.PublishRequest{}, resetPlanSample{}, err
	}
	request := resetcoord.PublishRequest{
		NextPace: result.nextPace, Actions: result.actions,
		ContinuePace: result.predecessor.continuePace, ReserveNextAccount: result.predecessor.reserveNextAccount,
	}
	if localOrder {
		request.Decision, err = ids.EncodeDecision(result.plan)
		if request.ReserveNextAccount != "" {
			request.ReserveNextAccount, _ = ids.Account(codex.AccountKey(request.ReserveNextAccount))
		}
		for i := range request.Actions {
			key := codex.AccountKey(request.Actions[i].Account)
			account, _ := ids.Account(key)
			grant, mapErr := ids.Grant(key, request.Actions[i].Grant)
			if account == "" || mapErr != nil {
				return resetcoord.PublishRequest{}, resetPlanSample{}, errors.New("shared planner produced an unmappable action")
			}
			request.Actions[i].GrantRef = resetcoord.GrantRef{Account: account, Grant: grant}
		}
	} else {
		request.Decision, err = resetcoord.EncodeCanonicalDecision(result.plan)
	}
	return request, result.sample, err
}

// Use native ordering for a single device. A portfolio spanning multiple
// devices uses canonical ordering so switching owners cannot change ties.
func sharedStateWithLocalKeys(state resetcoord.State, ids *resetcoord.IdentityMap, local []aggregate.ResetScheduleAccountInput, now time.Time) (resetcoord.State, bool) {
	devices := 0
	for _, device := range state.Devices {
		if !device.Revoked {
			devices++
		}
	}
	if devices != 1 {
		return state, false
	}
	available := make(map[codex.AccountKey][]string, len(local))
	for _, a := range local {
		key := codex.AccountKey(a.Key)
		for _, c := range a.Credits {
			available[key] = append(available[key], c.ID)
		}
	}
	mapAccount := func(opaque string) string {
		if key, ok := ids.LocalAccount(opaque); ok {
			return string(key)
		}
		return "shared:" + opaque
	}
	mapRef := func(ref resetcoord.GrantRef) resetcoord.GrantRef {
		key := mapAccount(ref.Account)
		grant, ok := ids.LocalGrant(codex.AccountKey(key), ref.Grant, available[codex.AccountKey(key)])
		if !ok {
			grant = "shared:" + ref.Grant
		}
		return resetcoord.GrantRef{Account: key, Grant: grant}
	}
	out := state
	out.Accounts = slices.Clone(state.Accounts)
	for i, account := range out.Accounts {
		key, ok := ids.LocalAccount(account)
		if !ok {
			return state, false
		}
		out.Accounts[i] = string(key)
	}
	out.Observations = slices.Clone(state.Observations)
	for i := range out.Observations {
		o := &out.Observations[i]
		original := o.Account
		key, ok := ids.LocalAccount(original)
		if !ok {
			return state, false
		}
		o.Account = string(key)
		o.Windows = maps.Clone(o.Windows)
		for name, w := range o.Windows {
			w.EligibleAccounts = slices.Clone(w.EligibleAccounts)
			for n, eligible := range w.EligibleAccounts {
				w.EligibleAccounts[n] = mapAccount(eligible)
			}
			o.Windows[name] = w
		}
		o.Grants = slices.Clone(o.Grants)
		for n := range o.Grants {
			grant, ok := ids.LocalGrant(key, o.Grants[n].Grant, available[key])
			if !ok {
				return state, false
			}
			o.Grants[n].Grant = grant
		}
	}
	out.Hint = sharedHintForLocal(state.Hint, ids, now)
	if state.Hint.Active(now) && out.Hint == nil {
		return state, false
	}
	out.Policy.AllowedGrants, out.Policy.Holds = slices.Clone(state.Policy.AllowedGrants), slices.Clone(state.Policy.Holds)
	for i, ref := range out.Policy.AllowedGrants {
		out.Policy.AllowedGrants[i] = mapRef(ref)
	}
	for i, ref := range out.Policy.Holds {
		out.Policy.Holds[i] = mapRef(ref)
	}
	out.Policy.Pins = slices.Clone(state.Policy.Pins)
	for i, pin := range out.Policy.Pins {
		out.Policy.Pins[i].GrantRef = mapRef(pin.GrantRef)
	}
	out.Claims = slices.Clone(state.Claims)
	for i, claim := range out.Claims {
		ref := mapRef(resetcoord.GrantRef{Account: claim.Account, Grant: claim.Grant})
		out.Claims[i].Account, out.Claims[i].Grant = ref.Account, ref.Grant
	}
	if state.Plan != nil {
		plan := *state.Plan
		if plan.ReserveNextAccount != "" {
			plan.ReserveNextAccount = mapAccount(plan.ReserveNextAccount)
		}
		plan.Actions = slices.Clone(plan.Actions)
		for i, action := range plan.Actions {
			plan.Actions[i].GrantRef = mapRef(action.GrantRef)
		}
		out.Plan = &plan
	}
	return out, true
}

func finiteSharedDemandRate(rate float64) bool {
	return rate >= 0 && !math.IsInf(rate, 0) && !math.IsNaN(rate)
}

func newSharedPlanAccount(observed resetcoord.Observation) aggregate.ResetScheduleAccountInput {
	windows := make(map[quota.WindowName]aggregate.ResetScheduleWindowInput)
	for name, window := range observed.Windows {
		key := quota.WindowName(name)
		if key != quota.Window7Day && key != quota.Window5Hour {
			continue
		}
		mapped := aggregate.ResetScheduleWindowInput{
			RemainingPct: window.Remaining, ResetAt: sharedResetTime(window.ResetAt), Period: quota.PeriodFor(key),
			BurnPctPerS: window.BurnPctPerSecond, RateSource: quota.ResetRateSource(window.RateSource), Samples: window.Samples,
			ReservePct: window.ReservePct, ReserveReleased: window.ReserveReleased, EligibleAccounts: window.EligibleAccounts,
		}
		if window.ForecastRatePctPerSecond != nil && finiteSharedDemandRate(*window.ForecastRatePctPerSecond) {
			mapped.WorkloadForecast = &quota.WorkloadForecast{
				Rate: *window.ForecastRatePctPerSecond, Until: sharedResetTime(window.ForecastUntil),
			}
		}
		windows[key] = mapped
	}
	weekly := windows[quota.Window7Day]
	weekly.RemainingPct, weekly.ResetAt, weekly.Period = observed.Remaining, sharedResetTime(observed.ResetAt), quota.PeriodFor(quota.Window7Day)
	windows[quota.Window7Day] = weekly
	return aggregate.ResetScheduleAccountInput{
		Key: observed.Account, Multiplier: max(1, observed.Multiplier), SystemAccount: observed.SystemAccount, Windows: windows,
	}
}

func sharedAnnouncedReset(state resetcoord.State, now time.Time) time.Time {
	var announced time.Time
	consider := func(stamp int64) {
		at := sharedResetTime(stamp)
		if quota.UpcomingAnnouncedReset(now, at) && (announced.IsZero() || at.Before(announced)) {
			announced = at
		}
	}
	consider(state.Policy.GlobalResetAt)
	for _, observation := range state.Observations {
		if observation.ObservedAt > now.Add(-sharedObservationLifetime).Unix() {
			consider(observation.AnnouncedResetAt)
		}
	}
	return announced
}

func sharedResetTime(stamp int64) time.Time {
	if stamp == 0 {
		return time.Time{}
	}
	return time.Unix(stamp, 0).UTC()
}

// CodexSharedPlanning projects the authenticated portfolio into the separate
// local shared-view store. Provider execution still requires a remote claim.
type CodexSharedPlanning struct {
	View    *codex.ResetAutomationStore
	client  sharedPlanningClient
	resolve func(context.Context) (*resetcoord.IdentityMap, error)

	mu                 sync.Mutex
	snapshot           resetcoord.State
	etag               string
	lastObserve        time.Time
	lastRosterReport   time.Time
	lastRosterAccounts []string
	sequence           uint64
	localInputs        []aggregate.ResetScheduleAccountInput
}

type sharedPlanningClient interface {
	Read(context.Context, string) (resetcoord.Snapshot, error)
	Observe(context.Context, resetcoord.ObserveRequest) (resetcoord.State, error)
	Lease(context.Context) (resetcoord.State, error)
	Publish(context.Context, resetcoord.PublishRequest) (resetcoord.State, error)
	Complete(context.Context, resetcoord.CompleteRequest) (resetcoord.Claim, error)
}

func NewCodexSharedPlanning(client *resetcoord.Client, resolve func(context.Context) (*resetcoord.IdentityMap, error)) *CodexSharedPlanning {
	return &CodexSharedPlanning{client: client, resolve: resolve}
}

const sharedObserveInterval = 30 * time.Second

// Refresh imports one authoritative view. A failed refresh stops its caller
// from attempting a reset, but leaves the last published view readable.
func (p *CodexSharedPlanning) Refresh(ctx context.Context, app *CodexResetApp, force bool) error {
	if p == nil || p.client == nil || p.resolve == nil || (p.View == nil && app.Schedule == nil) {
		return errors.New("shared reset planner unavailable")
	}
	if !p.mu.TryLock() {
		return errors.New("shared reset refresh already in progress")
	}
	defer p.mu.Unlock()
	now := app.now()
	state, err := p.read(ctx)
	if err != nil {
		return err
	}
	store := p.View
	if store == nil {
		store = app.Schedule
	}
	initial, err := store.Load()
	if err != nil {
		return err
	}
	ids, err := p.resolve(ctx)
	if err != nil && !errors.Is(err, resetcoord.ErrNoVerifiedIdentity) {
		return err
	}
	localMismatch := !ids.MatchesRoster(state.Accounts)
	reduced := ids.ReducedRoster(state.Accounts)
	state, reportErr := p.reportRoster(ctx, state, localMismatch, reduced, now)
	localMismatch = !ids.MatchesRoster(state.Accounts)
	markMismatch := func(err error) error {
		return errors.Join(err, errSharedRosterMismatch, updateSharedProjection(ctx, store, initial, sharedProjection{
			enabled: state.Policy.Enabled, planError: "account_roster_mismatch",
		}))
	}
	var claimsToReconcile map[string]bool
	if localMismatch {
		claimsToReconcile = make(map[string]bool)
		for _, claim := range state.Claims {
			if (claim.State == resetcoord.Armed || claim.State == resetcoord.ClaimIndeterminate) && slices.Contains(reduced, claim.Account) {
				claimsToReconcile[claim.Account] = true
			}
		}
		if reportErr != nil || len(claimsToReconcile) == 0 {
			return markMismatch(reportErr)
		}
	}
	if reportErr != nil {
		return reportErr
	}
	observed := p.lastObserve.IsZero() || now.Sub(p.lastObserve) >= sharedObserveInterval ||
		(force && !sharedPlanCurrent(state, now))
	if observed {
		from := now
		inputs, inputErr := app.readResetRecommendation(ctx, true, from, &initial)
		if inputErr == nil {
			p.localInputs = inputs.portfolio.Accounts
			report := sharedObservations(inputs, ids, app.History)
			for i := range p.localInputs {
				account := &p.localInputs[i]
				for _, redeemed := range inputs.redeemed[codex.AccountKey(account.Key)] {
					account.Credits = append(account.Credits, aggregate.ResetScheduleCreditInput{ID: redeemed.ID})
				}
			}
			for _, device := range state.Devices {
				if device.ID == state.Device {
					report = slices.DeleteFunc(report, func(observation resetcoord.Observation) bool {
						return !slices.Contains(device.Accounts, observation.Account)
					})
					break
				}
			}
			if localMismatch {
				report = slices.DeleteFunc(report, func(observation resetcoord.Observation) bool {
					return !claimsToReconcile[observation.Account]
				})
			}
			if len(report) > 0 {
				updated, err := p.client.Observe(ctx, resetcoord.ObserveRequest{Sequence: p.nextObservationSequence(now), Accounts: report})
				if err != nil {
					if localMismatch {
						return markMismatch(err)
					}
					return err
				}
				state = updated
				p.accept(state)
				reconciled, err := p.reconcileCoordinatorClaims(ctx, state)
				if err != nil {
					if localMismatch {
						return markMismatch(err)
					}
					return err
				}
				state = reconciled
			}
			p.lastObserve = now
		} else if !localMismatch && !state.RosterMismatch && !sharedPlanCurrent(state, now) {
			return inputErr
		}
	}
	if state.RosterMismatch || !ids.MatchesRoster(state.Accounts) {
		return markMismatch(nil)
	}

	// The preferred device renews its term. The alternate acquires only
	// after expiry. The coordinator arbitrates simultaneous acquisition.
	if state.Lease == nil || state.Lease.ExpiresAt <= now.Unix()+15 ||
		(state.Lease.Device == state.Device && observed) {
		next, leaseErr := p.client.Lease(ctx)
		if leaseErr == nil {
			state = next
			p.accept(state)
		} else {
			var denied *resetcoord.RemoteError
			if !errors.As(leaseErr, &denied) || denied.Status != 409 {
				return leaseErr
			}
		}
	}
	current := sharedPlanCurrent(state, now)
	if state.Lease != nil && state.Lease.Device == state.Device &&
		!current {
		request, sample, planErr := sharedPlanningDecision(state, ids, p.localInputs, now)
		if planErr == nil {
			expires := minTime(sample.WeeklyPlan.Until, now.Add(sharedObserveInterval*2))
			for _, seen := range state.Observations {
				expires = minTime(expires, sharedResetTime(seen.ObservedAt).Add(sharedObservationLifetime))
				for _, window := range seen.Windows {
					if window.ForecastUntil > now.Unix() {
						expires = minTime(expires, sharedResetTime(window.ForecastUntil))
					}
				}
			}
			if state.Hint.Active(now) {
				expires = minTime(expires, state.Hint.Until)
			}
			if expires.Unix() > now.Unix() {
				request.Term, request.PolicyRevision = state.Lease.Term, state.Policy.Revision
				request.ObservationGeneration, request.ExpiresAt = state.ObservationGeneration, expires.Unix()
				state, err = p.client.Publish(ctx, request)
				if err != nil {
					return err
				}
				p.accept(state)
				if app.ObservePlan != nil {
					app.ObservePlan(sample.input, sample.ResetSchedule)
				}
			}
		}
	}
	view, err := decodeSharedProjection(state, ids, p.localInputs, initial, now)
	if err != nil {
		return err
	}
	return updateSharedProjection(ctx, store, initial, view)
}

func (p *CodexSharedPlanning) reportRoster(ctx context.Context, state resetcoord.State, mismatch bool, reduced []string, now time.Time) (resetcoord.State, error) {
	reported := slices.ContainsFunc(state.Devices, func(device resetcoord.Device) bool {
		return device.ID == state.Device && device.RosterMismatch
	})
	if !mismatch && !reported || mismatch && reported &&
		now.Sub(p.lastRosterReport) < sharedObserveInterval && slices.Equal(p.lastRosterAccounts, reduced) {
		return state, nil
	}
	status := "matched"
	if mismatch {
		status = "mismatch"
	}
	updated, err := p.client.Observe(ctx, resetcoord.ObserveRequest{
		Sequence: p.nextObservationSequence(now), RosterStatus: status, RosterAccounts: reduced,
	})
	if err != nil {
		return state, err
	}
	p.accept(updated)
	p.lastRosterReport, p.lastRosterAccounts = now, reduced
	if !mismatch || !slices.Equal(state.Accounts, updated.Accounts) {
		p.lastObserve = time.Time{}
	}
	return updated, nil
}

func (p *CodexSharedPlanning) nextObservationSequence(now time.Time) uint64 {
	p.sequence = max(p.sequence+1, uint64(now.UnixMicro()))
	return p.sequence
}

func updateSharedProjection(ctx context.Context, store *codex.ResetAutomationStore, initial codex.ResetAutomationState, view sharedProjection) error {
	if sharedProjectionUnchanged(initial, view) {
		return nil
	}
	_, err := store.Update(ctx, func(current *codex.ResetAutomationState) error {
		if current.Revision != initial.Revision {
			return errResetScheduleChanged
		}
		applySharedProjection(current, view)
		return nil
	})
	return err
}

func (p *CodexSharedPlanning) read(ctx context.Context) (resetcoord.State, error) {
	result, err := p.client.Read(ctx, p.etag)
	if err != nil {
		return resetcoord.State{}, err
	}
	if !result.NotModified {
		p.snapshot = result.State
		p.etag = result.ETag
	}
	return p.snapshot, nil
}

func (p *CodexSharedPlanning) accept(state resetcoord.State) {
	p.snapshot = state
	p.etag = "" // Mutations no longer match the preceding GET validator.
}

func sharedPlanCurrent(state resetcoord.State, now time.Time) bool {
	plan := state.Plan
	if state.RosterMismatch || plan == nil || plan.Revision == 0 || plan.PolicyRevision != state.Policy.Revision || plan.ObservationGeneration != state.ObservationGeneration ||
		plan.ExpiresAt <= now.Unix() || (!state.Policy.Enabled && len(plan.Actions) > 0) {
		return false
	}
	// In addition to the version fence, independently reject changed epochs
	// and claims against actions represented in this decision.
	var epoch struct {
		ResetAt       map[string]time.Time `json:"reset_at"`
		GlobalResetAt time.Time            `json:"global_reset_at"`
		HintUntil     time.Time            `json:"hint_until"`
	}
	if err := json.Unmarshal(plan.Decision, &epoch); err != nil || len(epoch.ResetAt) == 0 ||
		!epoch.GlobalResetAt.Equal(sharedAnnouncedReset(state, now)) {
		return false
	}
	var hintUntil time.Time
	if state.Hint.Active(now) {
		hintUntil = state.Hint.Until
		if plan.ExpiresAt > hintUntil.Unix() {
			return false
		}
	}
	if !epoch.HintUntil.Equal(hintUntil) {
		return false
	}
	for _, account := range state.Accounts {
		if epoch.ResetAt[account].IsZero() {
			return false
		}
	}
	for _, observed := range state.Observations {
		if at, covered := epoch.ResetAt[observed.Account]; covered && at.Unix() != observed.ResetAt {
			return false
		}
	}
	for _, claim := range state.Claims {
		if claim.State != resetcoord.Armed && claim.State != resetcoord.ClaimIndeterminate && claim.Outcome != resetcoord.Applied {
			continue
		}
		for _, action := range plan.Actions {
			if action.Account == claim.Account && action.Grant == claim.Grant {
				return false
			}
		}
	}
	return true
}

func sharedObservations(input codexResetRecommendationInputs, ids *resetcoord.IdentityMap, source CodexResetHistory) []resetcoord.Observation {
	if slices.ContainsFunc(input.blockers, func(blocker aggregate.ResetScheduleBlocker) bool {
		return blocker.Code == "reserve_unavailable"
	}) {
		return nil
	}
	ordinary, haveOrdinary := source.(interface {
		OrdinaryWorkloadRate(history.BurnRateKey, time.Time) (float64, bool)
	})
	accounts := make([]resetcoord.Observation, 0, len(input.portfolio.Accounts))
	for _, account := range input.portfolio.Accounts {
		key, known := ids.Account(codex.AccountKey(account.Key))
		weekly, ok := account.Windows[quota.Window7Day]
		if !known || !ok || !weekly.ResetAt.After(input.portfolio.Now) {
			continue
		}
		observed := resetcoord.Observation{
			Account: key, ObservedAt: input.portfolio.Now.Unix(), Remaining: weekly.RemainingPct, ResetAt: weekly.ResetAt.Unix(),
			Multiplier: account.Multiplier, SystemAccount: account.SystemAccount, Windows: make(map[string]resetcoord.ObservedWindow),
			Grants: make([]resetcoord.Grant, 0, len(account.Credits)),
		}
		if !input.portfolio.GlobalResetAt.IsZero() {
			observed.AnnouncedResetAt = input.portfolio.GlobalResetAt.Unix()
		}
		for name, window := range account.Windows {
			scoped := resetcoord.ObservedWindow{
				Remaining: window.RemainingPct, ResetAt: window.ResetAt.Unix(), BurnPctPerSecond: window.BurnPctPerS,
				RateSource: string(window.RateSource), Samples: window.Samples, ReservePct: window.ReservePct, ReserveReleased: window.ReserveReleased,
			}
			if input.reserve.AccountKey == account.Key && input.reserve.Window == name {
				scoped.ReservePct = input.reserve.Percent
			}
			if name == quota.Window7Day {
				if forecast := window.WorkloadForecast; forecast != nil && forecast.Until.Unix() > input.portfolio.Now.Unix() &&
					window.RateSource == aggregate.ResetRateObserved && finiteSharedDemandRate(forecast.Rate) {
					rate := forecast.Rate
					scoped.ForecastRatePctPerSecond = &rate
					scoped.ForecastUntil = forecast.Until.Unix()
				}
				id := account.AccountID
				if id == "" {
					id = account.Email
				}
				key := history.BurnRateKey{ProviderID: string(provider.Codex), AccountKey: id, Window: string(name)}
				estimate, _ := input.estimates.Get(key)
				scoped.WorkloadActive = estimate.WorkloadActive
				if estimate.RecentRatePctPerS != nil && finiteSharedDemandRate(*estimate.RecentRatePctPerS) {
					rate := *estimate.RecentRatePctPerS
					scoped.RecentPctPerSecond = &rate
				} else if window.RateSource == aggregate.ResetRateObserved && finiteSharedDemandRate(window.BurnPctPerS) {
					rate := window.BurnPctPerS
					scoped.RecentPctPerSecond = &rate
				}
				if haveOrdinary {
					if rate, ok := ordinary.OrdinaryWorkloadRate(key, input.portfolio.Now); ok && finiteSharedDemandRate(rate) {
						scoped.OrdinaryPctPerSecond = &rate
					}
				}
			}
			for _, eligible := range window.EligibleAccounts {
				if canonical, exists := ids.Account(codex.AccountKey(eligible)); exists {
					scoped.EligibleAccounts = append(scoped.EligibleAccounts, canonical)
				}
			}
			observed.Windows[string(name)] = scoped
		}
		for _, credit := range account.Credits {
			if !credit.Supported {
				continue
			}
			id, err := ids.Grant(codex.AccountKey(account.Key), credit.ID)
			if err != nil {
				continue
			}
			grant := resetcoord.Grant{Grant: id}
			if credit.ExpiresAt != nil {
				grant.ExpiresAt = credit.ExpiresAt.Unix()
			}
			if !credit.GrantedAt.IsZero() {
				grant.GrantedAt = credit.GrantedAt.Unix()
			}
			observed.Grants = append(observed.Grants, grant)
		}
		for _, credit := range input.redeemed[codex.AccountKey(account.Key)] {
			if id, err := ids.Grant(codex.AccountKey(account.Key), credit.ID); err == nil {
				observed.RedeemedGrants = append(observed.RedeemedGrants, id)
			}
		}
		accounts = append(accounts, observed)
	}
	return accounts
}

// Credit inventory is independent of which grants the policy can schedule.
func sharedBankedCredits(state resetcoord.State, now time.Time) (map[string]quota.ResetCreditInventorySummary, *int, time.Time) {
	spent := make(map[resetcoord.GrantRef]bool)
	unresolved := make(map[string]bool)
	for _, claim := range state.Claims {
		if claim.Outcome == resetcoord.Applied {
			spent[resetcoord.GrantRef{Account: claim.Account, Grant: claim.Grant}] = true
		} else if claim.State == resetcoord.Armed || claim.State == resetcoord.ClaimIndeterminate {
			unresolved[claim.Account] = true
		}
	}
	accounts := make(map[string]quota.ResetCreditInventorySummary)
	for _, observation := range state.Observations {
		at := sharedResetTime(observation.ObservedAt)
		if at.IsZero() || at.After(now) || !now.Before(at.Add(sharedObservationLifetime)) || observation.Grants == nil ||
			unresolved[observation.Account] || !slices.Contains(state.Accounts, observation.Account) ||
			!at.After(accounts[observation.Account].ObservedAt) {
			continue
		}
		count := 0
		var next time.Time
		seen := make(map[string]bool, len(observation.Grants))
		for _, grant := range observation.Grants {
			ref := resetcoord.GrantRef{Account: observation.Account, Grant: grant.Grant}
			expiry := sharedResetTime(grant.ExpiresAt)
			if grant.Grant == "" || seen[grant.Grant] || spent[ref] || (!expiry.IsZero() && !expiry.After(now)) {
				continue
			}
			seen[grant.Grant] = true
			count++
			if !expiry.IsZero() && (next.IsZero() || expiry.Before(next)) {
				next = expiry
			}
		}
		accounts[observation.Account] = quota.ResetCreditInventorySummary{Count: &count, NextExpiry: next, ObservedAt: at}
	}
	total := 0
	var next time.Time
	for _, account := range accounts {
		total += *account.Count
		if !account.NextExpiry.IsZero() && (next.IsZero() || account.NextExpiry.Before(next)) {
			next = account.NextExpiry
		}
	}
	if len(state.Accounts) == 0 || len(accounts) != len(state.Accounts) {
		return accounts, nil, next
	}
	return accounts, &total, next
}

func decodeSharedProjection(state resetcoord.State, ids *resetcoord.IdentityMap, local []aggregate.ResetScheduleAccountInput, previous codex.ResetAutomationState, now time.Time) (sharedProjection, error) {
	remote, banked, nextExpiry := sharedBankedCredits(state, now)
	view := sharedProjection{enabled: state.Policy.Enabled, hint: sharedHintForLocal(state.Hint, ids, now),
		bankedCredits: banked, nextCreditExpiry: nextExpiry}
	if len(remote) != 0 {
		view.accountCreditInventory = make(map[string]quota.ResetCreditInventorySummary, len(remote))
		for account, observation := range remote {
			if key, known := ids.LocalAccount(account); known {
				view.accountCreditInventory[string(key)] = observation
			}
		}
	}
	grants := make(map[codex.AccountKey][]string, len(local))
	identities := make(map[codex.AccountKey]aggregate.ResetScheduleAccountInput, len(local))
	for _, entry := range previous.Entries {
		grants[entry.AccountKey] = append(grants[entry.AccountKey], entry.CreditID)
	}
	for _, account := range local {
		key := codex.AccountKey(account.Key)
		identities[key] = account
		for _, credit := range account.Credits {
			grants[key] = append(grants[key], credit.ID)
		}
	}
	for _, claim := range state.Claims {
		if claim.Outcome != resetcoord.Applied {
			continue
		}
		account, known := ids.LocalAccount(claim.Account)
		if !known {
			continue
		}
		credit, found := ids.LocalGrant(account, claim.Grant, grants[account])
		if found {
			view.entries = append(view.entries, codex.ResetAutomationEntry{
				ID: claim.Grant, AccountKey: account, CreditID: credit, Source: "shared", State: codex.ResetAutomationCompleted,
				Outcome: codex.ConsumeReset, UpdatedAt: sharedResetTime(claim.CompletedAt),
			})
		}
	}
	if state.Plan == nil {
		if previous.SharedPlan != nil && previous.WeeklyPlan != nil && view.enabled {
			view.revision, view.owner, view.expires = previous.SharedPlan.Revision, previous.SharedPlan.Owner, previous.SharedPlan.AsOf
			view.plan = previous.WeeklyPlan
		}
		return view, nil
	}
	view.revision, view.owner, view.expires = state.Plan.Revision, state.Plan.Device, sharedResetTime(state.Plan.ExpiresAt)
	view.valid = sharedPlanCurrent(state, now)
	if !view.valid {
		if previous.WeeklyPlan != nil && view.enabled {
			view.plan = previous.WeeklyPlan
			// Preserve the old revision's real expiry for an existing passive
			// quota hold. Every other invalidation still extinguishes it.
			expired := previous.SharedPlan != nil && previous.SharedPlan.Revision == view.revision &&
				previous.SharedPlan.ExpiresAt.Equal(view.expires) && !now.Before(view.expires) &&
				sharedPlanCurrent(state, view.expires.Add(-time.Nanosecond))
			if !expired {
				view.expires = minTime(view.expires, previous.WeeklyPlan.AsOf)
			}
		}
		return view, nil
	}
	decision, err := ids.DecodeDecision(state.Plan.Decision, grants)
	if err != nil {
		return view, err
	}
	view.nextPace = sharedPublishedNextPace(state.Plan)
	// The current generation proves material observations match. Heartbeats
	// can advance their timestamps without changing that generation.
	replayState := state
	replayState.Observations = slices.Clone(state.Observations)
	for i := range replayState.Observations {
		replayState.Observations[i].ObservedAt = min(replayState.Observations[i].ObservedAt, decision.AsOf.Unix())
	}
	if previous.SharedPlan != nil && previous.SharedPlan.Revision == state.Plan.Revision &&
		previous.WeeklyPlan != nil && slices.Equal(previous.WeeklyPlan.Accounts, decision.Accounts) &&
		previous.WeeklyPlan.ScopeInputs != nil {
		decision.ScopeInputs = previous.WeeklyPlan.ScopeInputs
		decision.RefillWaste = previous.WeeklyPlan.RefillWaste
	} else if localState, ok := sharedStateWithLocalKeys(replayState, ids, local, decision.AsOf); ok {
		predecessor := sharedPlanningContext{
			continuePace: localState.Plan.ContinuePace, reserveNextAccount: localState.Plan.ReserveNextAccount,
		}
		if localResult, err := buildSharedCredits(localState, decision.AsOf, &predecessor); err == nil {
			var rebuilt, published quota.WeeklyPlan
			wire, encodeErr := ids.EncodeDecision(localResult.plan)
			if encodeErr == nil && json.Unmarshal(wire, &rebuilt) == nil &&
				json.Unmarshal(state.Plan.Decision, &published) == nil && reflect.DeepEqual(rebuilt, published) {
				decision.ScopeInputs = localResult.plan.ScopeInputs
				decision.RefillWaste = localResult.plan.RefillWaste
			}
		}
	}
	if decision.ScopeInputs == nil && !decision.LimitedScope {
		predecessor := sharedPlanningContext{
			continuePace: state.Plan.ContinuePace, reserveNextAccount: state.Plan.ReserveNextAccount,
		}
		if rebuilt, err := buildSharedCredits(replayState, decision.AsOf, &predecessor); err == nil &&
			slices.Equal(rebuilt.actions, state.Plan.Actions) {
			var candidate, published quota.WeeklyPlan
			wire, encodeErr := resetcoord.EncodeCanonicalDecision(rebuilt.plan)
			if encodeErr == nil && json.Unmarshal(wire, &candidate) == nil &&
				json.Unmarshal(state.Plan.Decision, &published) == nil && reflect.DeepEqual(candidate, published) {
				decision.ScopeInputs = localiseSharedScope(rebuilt.plan.ScopeInputs, ids, grants, decision.AsOf)
				decision.RefillWaste = rebuilt.plan.RefillWaste
			}
		}
	}

	balances := state.Plan.Balances
	if len(balances) == 0 && state.Plan.ObservationGeneration == state.ObservationGeneration {
		balances = make(map[string]float64, len(state.Observations))
		for _, observation := range state.Observations {
			balances[observation.Account] = observation.Remaining
		}
	}
	decision.Expected = make(map[string][]quota.WeeklyBalancePoint, len(balances))
	for account, remaining := range balances {
		if key, known := ids.LocalAccount(account); known && slices.Contains(decision.Accounts, string(key)) && finiteResetRemaining(remaining) {
			decision.Expected[string(key)] = []quota.WeeklyBalancePoint{{At: decision.AsOf, Remaining: remaining}}
		}
	}

	actions := make(map[resetcoord.GrantRef]resetcoord.Action, len(state.Plan.Actions))
	for _, action := range state.Plan.Actions {
		actions[action.GrantRef] = action
	}
	for _, claim := range state.Claims {
		if claim.Outcome == resetcoord.Applied {
			delete(actions, resetcoord.GrantRef{Account: claim.Account, Grant: claim.Grant})
		}
	}
	for _, action := range state.Plan.Actions {
		if _, actionable := actions[action.GrantRef]; !actionable {
			continue
		}
		accountKey, known := ids.LocalAccount(action.Account)
		if !known {
			continue
		}
		credit, found := ids.LocalGrant(accountKey, action.Grant, grants[accountKey])
		if !found {
			continue
		}
		account := identities[accountKey]
		view.entries = append(view.entries, codex.ResetAutomationEntry{
			ID: action.Grant, AccountKey: accountKey, AccountID: account.AccountID, Email: account.Email, CreditID: credit,
			At: resetTimePointer(sharedResetTime(action.At)), ExpiresAt: resetTimePointer(sharedResetTime(action.ExpiresAt)), Pinned: action.Pinned,
			Source: "shared", State: codex.ResetAutomationPending, UpdatedAt: decision.AsOf,
		})
	}
	view.plan = decision
	return view, nil
}

// Translate a fresh replay only after it matches the published decision and
// actions. Preserve canonical ordering, which can differ from local ordering.
func localiseSharedScope(scope *quota.WeeklyScopeInputs, ids *resetcoord.IdentityMap, grants map[codex.AccountKey][]string, now time.Time) *quota.WeeklyScopeInputs {
	if scope == nil {
		return nil
	}
	accounts := make(map[string]string, len(scope.Accounts))
	for i := range scope.Accounts {
		a := &scope.Accounts[i]
		key, ok := ids.LocalAccount(a.Key)
		if !ok {
			return nil
		}
		accounts[a.Key], a.Key = string(key), string(key)
		for j := range a.Credits {
			credit := &a.Credits[j]
			credit.ID, ok = ids.LocalGrant(key, credit.ID, grants[key])
			if !ok {
				return nil
			}
		}
	}
	for i := range scope.Actions {
		action := &scope.Actions[i]
		action.AccountKey = accounts[action.AccountKey]
		key := codex.AccountKey(action.AccountKey)
		credit, ok := ids.LocalGrant(key, action.CreditID, grants[key])
		if !ok {
			return nil
		}
		action.CreditID = credit
	}
	for i := range scope.Workloads {
		work := &scope.Workloads[i]
		work.AccountKey = accounts[work.AccountKey]
		work.EligibleAccounts = slices.Clone(work.EligibleAccounts)
		for j, key := range work.EligibleAccounts {
			work.EligibleAccounts[j] = accounts[key]
		}
	}
	scope.NextAccount = accounts[scope.NextAccount]
	if scope.Hint.Active(now) {
		scope.Hint = sharedHintForLocal(scope.Hint, ids, now)
		if scope.Hint == nil {
			return nil
		}
	}
	return scope
}

// A mirror never retains remote routing aliases. Scope the forecast to accounts
// available on this device before translating the origin and eligible set.
func sharedHintForLocal(hint *quota.DemandHint, ids *resetcoord.IdentityMap, now time.Time) *quota.DemandHint {
	if !hint.Active(now) {
		return nil
	}
	var keys []string
	for _, key := range slices.Sorted(maps.Keys(hint.AccountRates)) {
		if _, ok := ids.LocalAccount(key); ok {
			keys = append(keys, key)
		}
	}
	scoped := hint.ForAccounts(keys)
	if scoped == nil {
		return nil
	}
	local := *scoped
	local.AccountRates = make(map[string]float64, len(scoped.AccountRates))
	local.OrdinaryAccountRates = nil
	if len(scoped.OrdinaryAccountRates) != 0 {
		local.OrdinaryAccountRates = make(map[string]float64, len(scoped.OrdinaryAccountRates))
	}
	for _, key := range keys {
		mapped, _ := ids.LocalAccount(key)
		local.AccountRates[string(mapped)] = scoped.AccountRates[key]
		if rate, ok := scoped.OrdinaryAccountRates[key]; ok {
			local.OrdinaryAccountRates[string(mapped)] = rate
		}
	}
	local.Workloads = make([]quota.DemandHintWorkload, 0, len(scoped.Workloads))
	for _, work := range scoped.Workloads {
		origin, _ := ids.LocalAccount(work.AccountKey)
		eligible := make([]string, len(work.EligibleAccounts))
		for i, key := range work.EligibleAccounts {
			mapped, _ := ids.LocalAccount(key)
			eligible[i] = string(mapped)
		}
		local.Workloads = append(local.Workloads, quota.DemandHintWorkload{
			AccountKey: string(origin), EligibleAccounts: eligible, BurnUnitsPerS: work.BurnUnitsPerS,
		})
	}
	if !local.Valid() {
		return nil
	}
	return &local
}

func sharedProjectionUnchanged(state codex.ResetAutomationState, view sharedProjection) bool {
	if state.PlanError != view.planError || !reflect.DeepEqual(state.DemandHint, view.hint) || !reflect.DeepEqual(state.NextPace, view.nextPace) ||
		(state.WeeklyPlan != nil && view.plan != nil && (state.WeeklyPlan.ScopeInputs == nil) != (view.plan.ScopeInputs == nil)) ||
		state.SharedPlan == nil || state.SharedPlan.Revision != view.revision || state.SharedPlan.Owner != view.owner ||
		!state.SharedPlan.ExpiresAt.Equal(view.expires) || !reflect.DeepEqual(state.SharedPlan.BankedCredits, view.bankedCredits) ||
		!state.SharedPlan.NextCreditExpiry.Equal(view.nextCreditExpiry) || state.Enabled != view.enabled || state.PlanValid != (view.valid && view.enabled && view.plan != nil) ||
		(state.WeeklyPlan == nil) != (view.plan == nil) {
		return false
	}
	if !sharedCreditInventoryUnchanged(state.SharedPlan.AccountCreditInventory, view.accountCreditInventory) {
		return false
	}
	for _, proposed := range view.entries {
		current := state.Entry(proposed.ID)
		if current == nil || (proposed.Terminal() && !current.Terminal()) {
			return false
		}
	}
	return true
}

func sharedCreditInventoryUnchanged(stored, proposed map[string]quota.ResetCreditInventorySummary) bool {
	if len(stored) != len(proposed) {
		return false
	}
	for key, next := range proposed {
		previous, known := stored[key]
		if !known || !reflect.DeepEqual(previous.Count, next.Count) || !previous.NextExpiry.Equal(next.NextExpiry) ||
			next.ObservedAt.Sub(previous.ObservedAt) >= sharedObservationLifetime/2 {
			return false
		}
	}
	return true
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func (p *CodexSharedPlanning) reconcileCoordinatorClaims(ctx context.Context, state resetcoord.State) (resetcoord.State, error) {
	for _, claim := range state.Claims {
		if claim.State != resetcoord.Armed && claim.State != resetcoord.ClaimIndeterminate {
			continue
		}
		for _, observation := range state.Observations {
			if observation.Account != claim.Account || observation.ObservedAt <= claim.ArmedAt ||
				observation.ResetAt <= claim.ResetAt || !slices.Contains(observation.RedeemedGrants, claim.Grant) {
				continue
			}
			_, err := p.client.Complete(ctx, resetcoord.CompleteRequest{
				ClaimID: claim.ID, Reconciled: true, Outcome: resetcoord.Applied, ResetAt: observation.ResetAt,
			})
			if err != nil {
				var denied *resetcoord.RemoteError
				if !errors.As(err, &denied) || denied.Status != 409 {
					return state, err
				}
			}
			p.etag = ""
			return p.read(ctx)
		}
	}
	return state, nil
}

func (a *CodexResetApp) reconcileSharedPlanning(ctx context.Context) error {
	lock, err := a.Schedule.AcquireExecutor()
	if err != nil {
		return err
	}
	defer lock.Close()
	return a.ReconcileSharedResetAttempts(ctx)
}
