package app

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/jacobcxdev/cq/internal/aggregate"
	codex "github.com/jacobcxdev/cq/internal/provider/codex"
	"github.com/jacobcxdev/cq/internal/quota"
	"github.com/jacobcxdev/cq/internal/resetcoord"
)

type sharedProjection struct {
	revision uint64
	owner    string
	enabled  bool
	valid    bool
	expires  time.Time
	plan     *quota.WeeklyPlan
	entries  []codex.ResetAutomationEntry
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
	state.PlanValid = view.enabled && view.valid && view.plan != nil
	state.PlanError = ""
	state.WeeklyPlan, state.NextPace = nil, nil
	state.LastReplanAt = nil
	state.NextReplanAt = resetTimePointer(view.expires)
	state.SharedPlan = &quota.SharedResetPlanStatus{Revision: view.revision, Owner: view.owner, ExpiresAt: view.expires, Preview: !view.enabled}
	if view.plan == nil {
		return
	}
	plan := *view.plan
	plan.Revision = state.Revision + 1
	state.AnnouncedResetAt = plan.GlobalResetAt
	state.WeeklyPlan = &plan
	state.NextPace = plan.NextPace
	state.LastReplanAt = resetTimePointer(plan.AsOf)
	state.SharedPlan.AsOf = plan.AsOf
}

const sharedObservationLifetime = 5 * time.Minute

// planSharedCredits uses one observation for each physical account. Source
// order and repeated observations of the same physical quota cannot add supply.
func planSharedCredits(state resetcoord.State, now time.Time) (*quota.WeeklyPlan, []resetcoord.Action, error) {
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
		return nil, nil, errors.New("shared reset observations unavailable")
	}
	for _, key := range state.Accounts {
		if _, exists := accounts[key]; !exists {
			return nil, nil, errors.New("shared portfolio has a missing or stale account observation")
		}
	}
	blocked := make(map[string]bool)
	spent := make(map[resetcoord.GrantRef]bool)
	for _, claim := range state.Claims {
		switch {
		case claim.Outcome == resetcoord.Applied:
			spent[resetcoord.GrantRef{Account: claim.Account, Grant: claim.Grant}] = true
		case claim.State == resetcoord.Armed || claim.State == resetcoord.ClaimIndeterminate || (claim.State == resetcoord.Reserved && claim.ExpiresAt > now.Unix()):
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
	result := aggregate.RecommendResetSchedule(input)
	if !result.Complete || result.WeeklyPlan == nil {
		return nil, nil, errors.New("shared reset recommendation incomplete")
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
	return result.WeeklyPlan, actions, nil
}

func newSharedPlanAccount(observed resetcoord.Observation) aggregate.ResetScheduleAccountInput {
	windows := make(map[quota.WindowName]aggregate.ResetScheduleWindowInput)
	for name, window := range observed.Windows {
		key := quota.WindowName(name)
		if key != quota.Window7Day && key != quota.Window5Hour {
			continue
		}
		windows[key] = aggregate.ResetScheduleWindowInput{
			RemainingPct: window.Remaining, ResetAt: sharedResetTime(window.ResetAt), Period: quota.PeriodFor(key),
			BurnPctPerS: window.BurnPctPerSecond, RateSource: quota.ResetRateSource(window.RateSource), Samples: window.Samples,
			ReservePct: window.ReservePct, EligibleAccounts: window.EligibleAccounts,
		}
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

	mu          sync.Mutex
	snapshot    resetcoord.State
	etag        string
	lastObserve time.Time
	sequence    uint64
	localInputs []aggregate.ResetScheduleAccountInput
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
	if err != nil {
		return err
	}
	observed := p.lastObserve.IsZero() || now.Sub(p.lastObserve) >= sharedObserveInterval ||
		(force && !sharedPlanCurrent(state, now))
	if observed {
		from := now
		inputs, inputErr := app.readResetRecommendation(ctx, true, from, &initial)
		if inputErr == nil {
			p.localInputs = inputs.portfolio.Accounts
			report := sharedObservations(inputs, ids)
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
			if len(report) > 0 {
				sequence := uint64(now.UnixMicro())
				p.sequence = max(p.sequence+1, sequence)
				state, err = p.client.Observe(ctx, resetcoord.ObserveRequest{Sequence: p.sequence, Accounts: report})
				if err != nil {
					return err
				}
				p.accept(state)
				state, err = p.reconcileCoordinatorClaims(ctx, state)
				if err != nil {
					return err
				}
			}
			p.lastObserve = now
		} else if !sharedPlanCurrent(state, now) {
			return inputErr
		}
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
		(!current || (!force && observed && state.Plan.ObservationGeneration != state.ObservationGeneration)) {
		plan, actions, planErr := planSharedCredits(state, now)
		if planErr == nil {
			decision, encodeErr := resetcoord.EncodeCanonicalDecision(plan)
			if encodeErr != nil {
				return encodeErr
			}
			expires := minTime(plan.Until, now.Add(sharedObserveInterval*2))
			for _, seen := range state.Observations {
				expires = minTime(expires, sharedResetTime(seen.ObservedAt).Add(sharedObservationLifetime))
			}
			request := resetcoord.PublishRequest{
				Term: state.Lease.Term, PolicyRevision: state.Policy.Revision,
				ObservationGeneration: state.ObservationGeneration, ExpiresAt: expires.Unix(),
				Decision: decision, Actions: actions,
			}
			state, err = p.client.Publish(ctx, request)
			if err != nil {
				return err
			}
			p.accept(state)
		}
	}
	view, err := decodeSharedProjection(state, ids, p.localInputs, initial, now)
	if err != nil {
		return err
	}
	if sharedProjectionUnchanged(initial, view) {
		return nil
	}
	_, err = store.Update(ctx, func(current *codex.ResetAutomationState) error {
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
	if plan == nil || plan.Revision == 0 || plan.PolicyRevision != state.Policy.Revision ||
		plan.ExpiresAt <= now.Unix() || (!state.Policy.Enabled && len(plan.Actions) > 0) {
		return false
	}
	// A new observation of usage in the same epoch need not discard an
	// accepted plan. A replaced allowance or claim on a displayed future
	// action does. The separate arm check still uses fresh physical quota.
	var epoch struct {
		ResetAt       map[string]time.Time `json:"reset_at"`
		GlobalResetAt time.Time            `json:"global_reset_at"`
	}
	if err := json.Unmarshal(plan.Decision, &epoch); err != nil || len(epoch.ResetAt) == 0 ||
		!epoch.GlobalResetAt.Equal(sharedAnnouncedReset(state, now)) {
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

func sharedObservations(input codexResetRecommendationInputs, ids *resetcoord.IdentityMap) []resetcoord.Observation {
	if slices.ContainsFunc(input.blockers, func(blocker aggregate.ResetScheduleBlocker) bool {
		return blocker.Code == "reserve_unavailable"
	}) {
		return nil
	}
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
				RateSource: string(window.RateSource), Samples: window.Samples, ReservePct: window.ReservePct,
			}
			if input.reserve.AccountKey == account.Key && input.reserve.Window == name {
				scoped.ReservePct = input.reserve.Percent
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

func decodeSharedProjection(state resetcoord.State, ids *resetcoord.IdentityMap, local []aggregate.ResetScheduleAccountInput, previous codex.ResetAutomationState, now time.Time) (sharedProjection, error) {
	view := sharedProjection{enabled: state.Policy.Enabled}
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
			view.expires = minTime(view.expires, previous.WeeklyPlan.AsOf)
		}
		return view, nil
	}
	decision, err := ids.DecodeDecision(state.Plan.Decision, grants)
	if err != nil {
		return view, err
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

func sharedProjectionUnchanged(state codex.ResetAutomationState, view sharedProjection) bool {
	if state.SharedPlan == nil || state.SharedPlan.Revision != view.revision || state.SharedPlan.Owner != view.owner ||
		!state.SharedPlan.ExpiresAt.Equal(view.expires) || state.Enabled != view.enabled || state.PlanValid != (view.valid && view.enabled && view.plan != nil) ||
		(state.WeeklyPlan == nil) != (view.plan == nil) {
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
