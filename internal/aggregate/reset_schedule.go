package aggregate

import (
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jacobcxdev/cq/internal/quota"
)

type ResetScheduleConfidence string
type ResetScheduleStatus string
type ResetScheduleReason string
type ResetRateSource string

const (
	ResetConfidenceHigh ResetScheduleConfidence = "high"
	ResetConfidenceLow  ResetScheduleConfidence = "low"

	ResetDueNow      ResetScheduleStatus = "due_now"
	ResetScheduled   ResetScheduleStatus = "scheduled"
	ResetDeferred    ResetScheduleStatus = "deferred"
	ResetNotUseful   ResetScheduleStatus = "not_yet_useful"
	ResetUnsupported ResetScheduleStatus = "unsupported"

	ResetReasonGapAvoidance   ResetScheduleReason = "gap_avoidance"
	ResetReasonExpiryPressure ResetScheduleReason = "expiry_pressure"
	ResetReasonNaturalReset   ResetScheduleReason = "natural_reset_interaction"
	ResetReasonWasteReduction ResetScheduleReason = "waste_reduction"
	ResetReasonRateFallback   ResetScheduleReason = "low_confidence_fallback"

	ResetRateEWMA         ResetRateSource = "ewma"
	ResetRateCycleAverage ResetRateSource = "cycle_average"
	ResetRateObserved     ResetRateSource = "observed"
)

type ResetScheduleInput struct {
	Now           time.Time
	GlobalResetAt time.Time
	Accounts      []ResetScheduleAccountInput
	Constraints   *ResetScheduleConstraints
	AdaptivePace  bool
	ContinuePace  bool // Re-estimate a slowdown that has already begun.
}

type ResetScheduleCreditRef struct{ AccountKey, CreditID string }
type ResetScheduleFixedUse struct {
	AccountKey, CreditID string
	At                   time.Time
}
type ResetScheduleConstraints struct {
	AllowedCredits []ResetScheduleCreditRef
	FixedUses      []ResetScheduleFixedUse
	// NextAccountKey fixes the first banked reset's account, not its time.
	NextAccountKey string
}

type ResetScheduleAccountInput struct {
	Key           string
	Email         string
	AccountID     string
	Multiplier    int
	SystemAccount bool
	Windows       map[quota.WindowName]ResetScheduleWindowInput
	Credits       []ResetScheduleCreditInput
}

type ResetScheduleWindowInput struct {
	RemainingPct float64
	// ReservePct remains part of observed quota; release lasts until refill.
	ReservePct      float64
	ReserveReleased bool
	ResetAt         time.Time
	Period          time.Duration
	BurnPctPerS     float64
	RateSource      ResetRateSource
	Samples         int
}

type ResetScheduleCreditInput struct {
	ID        string
	GrantedAt time.Time
	ExpiresAt *time.Time
	Supported bool
}

type ResetScheduleObjective struct {
	UnmetDemandPctSeconds float64
	GapDurationSeconds    int64
	UsefulExpiredUnused   int
	WeightedDiscardedPct  float64
	RestoredPct           float64
}

type ResetScheduleBlocker struct {
	Code         string
	AccountEmail string
	AccountID    string
}

type ResetSchedule struct {
	NextAccountKey string
	GeneratedAt    time.Time
	Horizon        time.Time
	GlobalResetAt  time.Time
	Exact          bool
	Complete       bool
	Confidence     ResetScheduleConfidence
	Items          []ResetScheduleItem
	Objective      ResetScheduleObjective
	Blockers       []ResetScheduleBlocker
	NextPace       *quota.ResetPacePhase
}

type ResetScheduleItem struct {
	AccountEmail  string
	AccountID     string
	CreditID      string
	UseAt         time.Time
	UseBy         time.Time
	Status        ResetScheduleStatus
	Confidence    ResetScheduleConfidence
	RestoredPct   map[quota.WindowName]float64
	AvoidedGapSec int64
	ReasonCodes   []ResetScheduleReason
}

type simulationWindow struct {
	remaining       float64
	resetAt         time.Time
	period          time.Duration
	reservePct      float64
	reserveReleased bool
}

type simulationAccount struct {
	key           string
	email         string
	accountID     string
	multiplier    float64
	systemAccount bool
	windows       map[quota.WindowName]simulationWindow
}

type simulationCredit struct {
	id                string
	accountKey        string
	grantedAt         time.Time
	expiresAt         *time.Time
	supported         bool
	fixedAt           *time.Time
	forecastOnly      bool // An accepted report timestamp with no inventory metadata.
	expiryLeadChecked bool
}

type simulationState struct {
	now            time.Time
	horizon        time.Time
	globalResetAt  time.Time
	accounts       map[string]simulationAccount
	credits        map[string]simulationCredit
	totalDemand    map[quota.WindowName]float64
	confidence     ResetScheduleConfidence
	objective      ResetScheduleObjective
	nextAccountKey string
	reserveCredit  string
	adaptivePace   bool
	paceUntil      time.Time
	pacePercent    int
	paceAfterFirst *quota.ResetPacePhase
}

type simulationEventKind uint8

const (
	simulationEventGlobalReset simulationEventKind = iota + 1
	simulationEventNaturalReset
	simulationEventExpiry
	simulationEventExhaustion
	simulationEventConsumption
	simulationEventReserveRelease
	simulationEventExpiryLead
	simulationEventPaceEnd
	simulationEventSpendPriority
)

type simulationEvent struct {
	at         time.Time
	kind       simulationEventKind
	accountKey string
	creditID   string
	window     quota.WindowName
}

func normaliseResetScheduleInput(input ResetScheduleInput) (simulationState, []ResetScheduleBlocker) {
	state := simulationState{
		now: input.Now.UTC(), accounts: make(map[string]simulationAccount),
		credits: make(map[string]simulationCredit), totalDemand: make(map[quota.WindowName]float64),
		confidence:   ResetConfidenceHigh,
		adaptivePace: input.AdaptivePace,
	}
	if quota.UpcomingAnnouncedReset(state.now, input.GlobalResetAt) {
		state.globalResetAt = input.GlobalResetAt.UTC()
	}
	var blockers []ResetScheduleBlocker
	allCredits := make([]ResetScheduleCreditInput, 0)
	for _, inputAccount := range input.Accounts {
		blocker := func(code string) {
			blockers = append(blockers, ResetScheduleBlocker{Code: code, AccountEmail: inputAccount.Email, AccountID: inputAccount.AccountID})
		}
		if inputAccount.Key == "" {
			blocker("missing_account_key")
			continue
		}
		if _, duplicate := state.accounts[inputAccount.Key]; duplicate {
			blocker("duplicate_account_key")
			continue
		}
		if inputAccount.Multiplier <= 0 {
			blocker("invalid_multiplier")
			continue
		}

		account := simulationAccount{
			key: inputAccount.Key, email: inputAccount.Email, accountID: inputAccount.AccountID,
			systemAccount: inputAccount.SystemAccount,
			multiplier:    float64(inputAccount.Multiplier), windows: make(map[quota.WindowName]simulationWindow),
		}
		valid := true
		accountDemand := make(map[quota.WindowName]float64)
		usedFallback := false
		for _, name := range sharedResetWindows() {
			inputWindow, ok := inputAccount.Windows[name]
			if !ok {
				continue
			}
			if !finiteInRange(inputWindow.RemainingPct, 0, 100) || inputWindow.Period <= 0 || inputWindow.ResetAt.IsZero() {
				blocker("invalid_shared_window")
				valid = false
				continue
			}
			if !finiteInRange(inputWindow.ReservePct, 0, 100) || inputWindow.ReservePct == 100 || (inputWindow.ReserveReleased && inputWindow.ReservePct == 0) {
				blocker("invalid_reserve")
				valid = false
				continue
			}
			if inputWindow.ReserveReleased && (input.Constraints == nil || input.Constraints.NextAccountKey != inputAccount.Key) {
				blocker("invalid_reserve_release")
				valid = false
				continue
			}
			if inputWindow.ResetAt.Before(state.now) {
				blocker("stale_reset_epoch")
				valid = false
				continue
			}
			rate, fallbackOK := resetWindowRate(inputWindow, state.now)
			if !fallbackOK {
				blocker("invalid_burn_rate")
				valid = false
				continue
			}
			if inputWindow.RateSource != ResetRateEWMA || inputWindow.Samples < 2 {
				usedFallback = true
			}
			accountDemand[name] = rate * account.multiplier
			account.windows[name] = simulationWindow{
				remaining:       inputWindow.RemainingPct,
				resetAt:         inputWindow.ResetAt.UTC(),
				period:          inputWindow.Period,
				reservePct:      inputWindow.ReservePct,
				reserveReleased: inputWindow.ReserveReleased,
			}
		}
		if len(account.windows) == 0 && valid {
			blocker("missing_shared_window")
			valid = false
		}
		if !valid {
			continue
		}
		if usedFallback {
			state.confidence = ResetConfidenceLow
		}
		for name, demand := range accountDemand {
			state.totalDemand[name] += demand
		}
		state.accounts[account.key] = account
		for _, inputCredit := range inputAccount.Credits {
			allCredits = append(allCredits, inputCredit)
			if inputCredit.ID == "" {
				blocker("missing_credit_id")
				continue
			}
			if _, duplicate := state.credits[inputCredit.ID]; duplicate {
				blocker("duplicate_credit_id")
				continue
			}
			credit := simulationCredit{
				id: inputCredit.ID, accountKey: account.key, grantedAt: inputCredit.GrantedAt.UTC(),
				supported: inputCredit.Supported,
			}
			if inputCredit.ExpiresAt != nil {
				expiresAt := inputCredit.ExpiresAt.UTC()
				credit.expiresAt = &expiresAt
			}
			state.credits[credit.id] = credit
		}
	}
	state.horizon = resetPlanningHorizon(state.now, allCredits)
	if input.Constraints != nil {
		state.nextAccountKey = input.Constraints.NextAccountKey
		allowed := make(map[string]bool)
		for _, ref := range input.Constraints.AllowedCredits {
			credit, ok := state.credits[ref.CreditID]
			if !ok || credit.accountKey != ref.AccountKey || allowed[ref.CreditID] {
				blockers = append(blockers, ResetScheduleBlocker{Code: "invalid_allowed_credit"})
			}
			allowed[ref.CreditID] = true
		}
		for id := range state.credits {
			if !allowed[id] {
				delete(state.credits, id)
			}
		}
		if state.nextAccountKey != "" {
			found := false
			for _, credit := range state.credits {
				if credit.accountKey == state.nextAccountKey && credit.supported && !credit.grantedAt.After(state.now) && (credit.expiresAt == nil || credit.expiresAt.After(state.now)) {
					found = true
					break
				}
			}
			if !found {
				blockers = append(blockers, ResetScheduleBlocker{Code: "invalid_next_account"})
			}
		}
		acceptedCredits := make([]ResetScheduleCreditInput, 0, len(state.credits))
		for _, credit := range state.credits {
			acceptedCredits = append(acceptedCredits, ResetScheduleCreditInput{ExpiresAt: credit.expiresAt})
		}
		state.horizon = resetPlanningHorizon(state.now, acceptedCredits)
		for _, pin := range input.Constraints.FixedUses {
			credit, ok := state.credits[pin.CreditID]
			at := pin.At.UTC()
			if at.Before(state.now) {
				at = state.now
			}
			if !ok || credit.accountKey != pin.AccountKey || credit.fixedAt != nil || pin.At.IsZero() || credit.grantedAt.After(at) || !credit.supported || (credit.expiresAt != nil && !at.Before(*credit.expiresAt)) {
				blockers = append(blockers, ResetScheduleBlocker{Code: "invalid_fixed_use"})
				continue
			}
			credit.fixedAt = &at
			state.credits[pin.CreditID] = credit
			if at.After(state.horizon) {
				state.horizon = at.Add(7 * 24 * time.Hour)
			}
		}
	}
	if !state.globalResetAt.IsZero() {
		through := state.globalResetAt.Add(quota.PeriodFor(quota.Window7Day))
		if through.After(state.horizon) {
			state.horizon = through
		}
	}
	sort.Slice(blockers, func(i, j int) bool {
		if blockers[i].AccountEmail != blockers[j].AccountEmail {
			return blockers[i].AccountEmail < blockers[j].AccountEmail
		}
		if blockers[i].AccountID != blockers[j].AccountID {
			return blockers[i].AccountID < blockers[j].AccountID
		}
		return blockers[i].Code < blockers[j].Code
	})
	return state, blockers
}

func resetWindowRate(window ResetScheduleWindowInput, now time.Time) (float64, bool) {
	if math.IsNaN(window.BurnPctPerS) || math.IsInf(window.BurnPctPerS, 0) || window.BurnPctPerS < 0 {
		return 0, false
	}
	if window.RateSource == ResetRateObserved || (window.RateSource == ResetRateEWMA && window.Samples >= 2) {
		return window.BurnPctPerS, finiteInRange(window.BurnPctPerS, 0, math.MaxFloat64)
	}
	used := 100 - window.RemainingPct
	if used <= 0 {
		return 0, true
	}
	elapsed := window.Period - window.ResetAt.Sub(now)
	if elapsed > 0 {
		return used / elapsed.Seconds(), true
	}
	if window.Period <= 0 {
		return 0, false
	}
	return used / window.Period.Seconds(), true
}

func finiteInRange(value, minimum, maximum float64) bool {
	return !math.IsNaN(value) && !math.IsInf(value, 0) && value >= minimum && value <= maximum
}

func sharedResetWindows() []quota.WindowName {
	return []quota.WindowName{quota.Window5Hour, quota.Window7Day}
}

func resetPlanningHorizon(now time.Time, credits []ResetScheduleCreditInput) time.Time {
	var latest time.Time
	finite := false
	for _, credit := range credits {
		if credit.ExpiresAt == nil {
			continue
		}
		expiresAt := credit.ExpiresAt.UTC()
		if !finite || expiresAt.After(latest) {
			latest = expiresAt
			finite = true
		}
	}
	if !finite {
		return now.UTC().Add(quota.PeriodFor(quota.Window7Day))
	}
	return latest.Add(quota.PeriodFor(quota.Window7Day))
}

func applyBankedReset(account simulationAccount) (simulationAccount, map[quota.WindowName]float64) {
	account = cloneSimulationAccount(account)
	restored := make(map[quota.WindowName]float64)
	for _, name := range sharedResetWindows() {
		window, ok := account.windows[name]
		if !ok {
			continue
		}
		restored[name] = 100 - window.remaining
		window.remaining = 100
		window.reserveReleased = false
		account.windows[name] = window
	}
	return account, restored
}

func applyNaturalReset(account simulationAccount, name quota.WindowName) (simulationAccount, float64) {
	account = cloneSimulationAccount(account)
	window, ok := account.windows[name]
	if !ok {
		return account, 0
	}
	discarded := window.remaining
	window.remaining = 100
	window.reserveReleased = false
	window.resetAt = window.resetAt.Add(window.period)
	account.windows[name] = window
	return account, discarded
}

func cloneSimulationAccount(account simulationAccount) simulationAccount {
	cloned := account
	cloned.windows = make(map[quota.WindowName]simulationWindow, len(account.windows))
	for name, window := range account.windows {
		cloned.windows[name] = window
	}
	return cloned
}

func cloneSimulationState(state simulationState) simulationState {
	cloned := state
	cloned.accounts = make(map[string]simulationAccount, len(state.accounts))
	for key, account := range state.accounts {
		cloned.accounts[key] = cloneSimulationAccount(account)
	}
	cloned.credits = make(map[string]simulationCredit, len(state.credits))
	for id, credit := range state.credits {
		cloned.credits[id] = credit
	}
	cloned.totalDemand = make(map[quota.WindowName]float64, len(state.totalDemand))
	for name, demand := range state.totalDemand {
		cloned.totalDemand[name] = demand
	}
	return cloned
}

func simulationReserveFloor(window simulationWindow) float64 {
	if window.reserveReleased {
		return 0
	}
	return window.reservePct
}

func simulationAccountAvailable(account simulationAccount) bool {
	for _, name := range sharedResetWindows() {
		window, ok := account.windows[name]
		if ok && window.remaining <= simulationReserveFloor(window) {
			return false
		}
	}
	return len(account.windows) > 0
}

func simulationActiveMultiplier(state simulationState) float64 {
	var total float64
	for _, account := range state.accounts {
		if simulationAccountAvailable(account) {
			total += account.multiplier
		}
	}
	return total
}

func nextSimulationEvent(state simulationState) (simulationEvent, bool) {
	var next simulationEvent
	have := false
	consider := func(candidate simulationEvent) {
		if candidate.at.Before(state.now) || candidate.at.After(state.horizon) {
			return
		}
		if !have || simulationEventLess(candidate, next) {
			next = candidate
			have = true
		}
	}
	if !state.paceUntil.IsZero() {
		consider(simulationEvent{at: state.paceUntil, kind: simulationEventPaceEnd})
	}
	if !state.globalResetAt.IsZero() {
		consider(simulationEvent{at: state.globalResetAt, kind: simulationEventGlobalReset, window: quota.Window7Day})
	}

	accountKeys := sortedSimulationAccountKeys(state)
	for _, key := range accountKeys {
		account := state.accounts[key]
		for _, name := range sharedResetWindows() {
			window, ok := account.windows[name]
			if !ok {
				continue
			}
			consider(simulationEvent{at: window.resetAt, kind: simulationEventNaturalReset, accountKey: key, window: name})
			if window.reservePct > 0 && !window.reserveReleased {
				released := cloneSimulationAccount(account)
				releasedWindow := window
				releasedWindow.reserveReleased = true
				released.windows[name] = releasedWindow
				rate := float64(0)
				if simulationAccountAvailable(released) {
					multiplier := simulationActiveMultiplier(state)
					if !simulationAccountAvailable(account) {
						multiplier += account.multiplier
					}
					if multiplier > 0 {
						rate = resetSimulationDemand(state, name) / multiplier
					}
				}
				at := quota.ReserveReleaseAt(state.now, window.resetAt, window.remaining, window.reservePct, rate)
				consider(simulationEvent{at: at, kind: simulationEventReserveRelease, accountKey: key, window: name})
			}
		}
	}
	creditIDs := sortedSimulationCreditIDs(state)
	for _, id := range creditIDs {
		credit := state.credits[id]
		if credit.fixedAt != nil && (credit.forecastOnly || !quota.KeepCreditForAnnouncedReset(*credit.fixedAt, state.globalResetAt, credit.expiresAt)) {
			consider(simulationEvent{at: *credit.fixedAt, kind: simulationEventConsumption, accountKey: credit.accountKey, creditID: id})
		}
		if credit.expiresAt != nil {
			consider(simulationEvent{at: *credit.expiresAt, kind: simulationEventExpiry, accountKey: credit.accountKey, creditID: id})
			if state.adaptivePace && credit.fixedAt == nil && !credit.expiryLeadChecked && credit.expiresAt.After(state.now) {
				at := credit.expiresAt.Add(-5 * time.Minute)
				if at.Before(state.now) {
					at = state.now
				}
				consider(simulationEvent{at: at, kind: simulationEventExpiryLead, accountKey: credit.accountKey, creditID: id})
			}
		}
	}

	spendAccount, activeMultiplier := simulationSpendAccount(state)
	if activeMultiplier > 0 {
		for _, key := range accountKeys {
			account := state.accounts[key]
			if !simulationAccountAvailable(account) {
				continue
			}
			if spendAccount != "" {
				if at := account.windows[quota.Window7Day].resetAt.Add(-quota.WeeklyQuotaSpendPriorityWindow); at.After(state.now) {
					consider(simulationEvent{at: at, kind: simulationEventSpendPriority, accountKey: key})
				}
				if key != spendAccount {
					continue
				}
			}
			for _, name := range sharedResetWindows() {
				window, ok := account.windows[name]
				if !ok {
					continue
				}
				if at, ok := simulationExhaustionAt(state, name, window, activeMultiplier); ok {
					consider(simulationEvent{at: at, kind: simulationEventExhaustion, accountKey: key, window: name})
				}
			}
		}
	}
	return next, have
}

func simulationExhaustionAt(state simulationState, name quota.WindowName, window simulationWindow, activeMultiplier float64) (time.Time, bool) {
	rate := resetSimulationDemand(state, name) / activeMultiplier
	if rate <= 0 {
		return time.Time{}, false
	}
	seconds := max(0, window.remaining-simulationReserveFloor(window)) / rate
	if !finiteInRange(seconds, 0, state.horizon.Sub(state.now).Seconds()) {
		return time.Time{}, false
	}
	return state.now.Add(time.Duration(seconds * float64(time.Second))), true
}

func simulationEventLess(left, right simulationEvent) bool {
	if !left.at.Equal(right.at) {
		return left.at.Before(right.at)
	}
	if left.kind != right.kind {
		return left.kind < right.kind
	}
	if left.accountKey != right.accountKey {
		return left.accountKey < right.accountKey
	}
	if left.creditID != right.creditID {
		return left.creditID < right.creditID
	}
	return left.window < right.window
}

func advanceSimulationTo(state simulationState, target time.Time) simulationState {
	if !target.After(state.now) {
		return state
	}
	state = cloneSimulationState(state)
	seconds := target.Sub(state.now).Seconds()
	spendAccount, activeMultiplier := simulationSpendAccount(state)
	if activeMultiplier == 0 {
		var totalDemand float64
		for _, demand := range state.totalDemand {
			totalDemand += demand
		}
		if totalDemand > 0 {
			state.objective.GapDurationSeconds += int64(target.Sub(state.now) / time.Second)
			state.objective.UnmetDemandPctSeconds += totalDemand * seconds
		}
		state.now = target
		return state
	}
	for _, name := range sharedResetWindows() {
		state.objective.UnmetDemandPctSeconds += (state.totalDemand[name] - resetSimulationDemand(state, name)) * seconds
	}
	for key, account := range state.accounts {
		if (spendAccount != "" && key != spendAccount) || !simulationAccountAvailable(account) {
			continue
		}
		for _, name := range sharedResetWindows() {
			window, ok := account.windows[name]
			if !ok {
				continue
			}
			window.remaining = max(simulationReserveFloor(window), clampPercentage(window.remaining-resetSimulationDemand(state, name)/activeMultiplier*seconds))
			account.windows[name] = window
		}
		state.accounts[key] = account
	}
	state.now = target
	return state
}

func processSimulationEvent(state simulationState, event simulationEvent) simulationState {
	state = cloneSimulationState(state)
	switch event.kind {
	case simulationEventGlobalReset:
		state.globalResetAt = time.Time{}
		nextWeekly := event.at.Add(quota.PeriodFor(quota.Window7Day))
		for key, account := range state.accounts {
			if window, ok := account.windows[quota.Window7Day]; ok {
				state.objective.WeightedDiscardedPct += window.remaining * account.multiplier
				window.remaining, window.resetAt, window.reserveReleased = 100, nextWeekly, false
				account.windows[quota.Window7Day] = window
				state.accounts[key] = account
			}
		}
	case simulationEventNaturalReset:
		account, ok := state.accounts[event.accountKey]
		if !ok {
			return state
		}
		var discarded float64
		account, discarded = applyNaturalReset(account, event.window)
		state.objective.WeightedDiscardedPct += discarded * account.multiplier
		state.accounts[event.accountKey] = account
	case simulationEventExpiry:
		delete(state.credits, event.creditID)
	case simulationEventExpiryLead:
		credit := state.credits[event.creditID]
		credit.expiryLeadChecked = true
		state.credits[event.creditID] = credit
	case simulationEventExhaustion:
		account, ok := state.accounts[event.accountKey]
		if !ok {
			return state
		}
		window := account.windows[event.window]
		window.remaining = min(window.remaining, simulationReserveFloor(window))
		account.windows[event.window] = window
		state.accounts[event.accountKey] = account
	case simulationEventReserveRelease:
		account, ok := state.accounts[event.accountKey]
		if !ok {
			return state
		}
		window := account.windows[event.window]
		window.reserveReleased = true
		account.windows[event.window] = window
		state.accounts[event.accountKey] = account
	case simulationEventPaceEnd:
		state.paceUntil = time.Time{}
		state.pacePercent = 0
	}
	return state
}

func applySimulationCredit(state simulationState, accountKey, creditID string) (simulationState, map[quota.WindowName]float64, bool) {
	credit, ok := state.credits[creditID]
	if !ok || !credit.supported || credit.accountKey != accountKey || (state.nextAccountKey != "" && state.nextAccountKey != accountKey) ||
		(!credit.forecastOnly && quota.KeepCreditForAnnouncedReset(state.now, state.globalResetAt, credit.expiresAt)) {
		return state, nil, false
	}
	account, ok := state.accounts[accountKey]
	if !ok {
		return state, nil, false
	}
	state = cloneSimulationState(state)
	for _, name := range sharedResetWindows() {
		if window, ok := account.windows[name]; ok {
			state.objective.WeightedDiscardedPct += window.remaining * account.multiplier
		}
	}
	account, restored := applyBankedReset(account)
	state.accounts[accountKey] = account
	delete(state.credits, creditID)
	state.nextAccountKey = ""
	state.reserveCredit = ""
	if phase := state.paceAfterFirst; phase != nil {
		if state.now.Before(phase.Until) {
			state.paceUntil = phase.Until
			state.pacePercent = phase.Percent
		}
		state.paceAfterFirst = nil
	}
	for _, amount := range restored {
		state.objective.RestoredPct += amount
	}
	return state, restored, true
}

func clampPercentage(value float64) float64 {
	if value < 0 {
		return 0
	}
	if value > 100 {
		return 100
	}
	return value
}

func skipFullWeeklyScheduledReset(state simulationState, event simulationEvent) (simulationState, bool) {
	weekly, ok := state.accounts[event.accountKey].windows[quota.Window7Day]
	if !ok || weekly.remaining != 100 {
		return state, false
	}
	return processSimulationEvent(state, simulationEvent{kind: simulationEventExpiry, creditID: event.creditID}), true
}

func sortedSimulationAccountKeys(state simulationState) []string {
	keys := make([]string, 0, len(state.accounts))
	for key := range state.accounts {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func sortedSimulationCreditIDs(state simulationState) []string {
	ids := make([]string, 0, len(state.credits))
	for id := range state.credits {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

const resetScheduleBeamWidth = 512

type resetSearchConsumption struct {
	accountKey string
	creditID   string
	useBy      time.Time
	eventKind  simulationEventKind
	restored   map[quota.WindowName]float64
	avoidedGap int64
}

type resetSearchNode struct {
	state        simulationState
	consumptions []resetSearchConsumption
	useful       map[string]bool
	nextPace     *quota.ResetPacePhase
}

type resetCreditRecord struct {
	credit     ResetScheduleCreditInput
	accountKey string
	email      string
	accountID  string
}

// RecommendResetSchedule returns a deterministic, percentage-only reset plan.
func RecommendResetSchedule(input ResetScheduleInput) ResetSchedule {
	state, blockers := normaliseResetScheduleInput(input)
	result := ResetSchedule{
		GeneratedAt:   input.Now.UTC(),
		Horizon:       state.horizon,
		GlobalResetAt: state.globalResetAt,
		Exact:         len(blockers) == 0,
		Complete:      len(blockers) == 0,
		Confidence:    state.confidence,
		Blockers:      blockers,
	}
	if input.Constraints != nil {
		result.NextAccountKey = input.Constraints.NextAccountKey
	}
	records := resetCreditRecords(input)
	if input.Constraints != nil {
		allowed := make(map[string]bool)
		for _, ref := range input.Constraints.AllowedCredits {
			allowed[ref.CreditID] = true
		}
		for id := range records {
			if !allowed[id] {
				delete(records, id)
			}
		}
	}
	if len(blockers) != 0 {
		result.Exact = false
		result.Items = unfinishedResetScheduleItems(records, nil, nil, input.Now.UTC(), state.confidence)
		return result
	}

	node, exact, feasible := searchResetSchedule(state)
	if !feasible {
		result.Complete = false
		result.Exact = false
		result.Blockers = append(result.Blockers, ResetScheduleBlocker{Code: "next_reset_unavailable"})
		result.Items = unfinishedResetScheduleItems(records, nil, nil, input.Now.UTC(), state.confidence)
		return result
	}
	if input.AdaptivePace {
		node, exact = smoothAdaptiveResetPace(state, node, exact, input.ContinuePace)
	}
	result.Exact = exact
	result.Objective = node.state.objective
	result.NextPace = node.nextPace
	consumed := make(map[string]resetSearchConsumption, len(node.consumptions))
	for _, consumption := range node.consumptions {
		consumed[consumption.creditID] = consumption
	}
	result.Items = projectResetScheduleItems(records, consumed, node.useful, input.Now.UTC(), state.confidence)
	if !state.globalResetAt.IsZero() {
		for i := range result.Items {
			item := &result.Items[i]
			if !item.UseAt.IsZero() && item.UseAt.Before(state.globalResetAt) &&
				quota.KeepCreditForAnnouncedReset(state.now, state.globalResetAt, records[item.CreditID].credit.ExpiresAt) {
				item.UseAt, item.Status = state.globalResetAt, ResetScheduled
			}
		}
		sortResetScheduleItems(result.Items)
	}
	if input.AdaptivePace {
		for i := range result.Items {
			item := &result.Items[i]
			if item.UseAt.IsZero() {
				continue
			}
			item.UseAt = item.UseBy
			if consumed[item.CreditID].eventKind == simulationEventExpiryLead {
				item.UseBy = *records[item.CreditID].credit.ExpiresAt
			}
			if item.UseAt.Equal(input.Now) {
				item.Status = ResetDueNow
			} else {
				item.Status = ResetScheduled
			}
		}
		sortResetScheduleItems(result.Items)
	}
	if input.Constraints != nil {
		for _, pin := range input.Constraints.FixedUses {
			for i := range result.Items {
				item := &result.Items[i]
				if item.CreditID == pin.CreditID && !item.UseAt.IsZero() {
					item.UseAt = pin.At.UTC()
					if item.UseAt.Before(input.Now) {
						item.UseAt = input.Now.UTC()
					}
					item.Status = ResetScheduled
					if !item.UseAt.After(input.Now) {
						item.Status = ResetDueNow
					}
				}
			}
		}
		// The five-minute lead can collapse consecutive consumptions onto the
		// same instant. Keep the committed account first regardless of stored
		// entry order, while preserving explicit pins and simulated deadlines.
		var first time.Time
		for _, item := range result.Items {
			if record := records[item.CreditID]; record.accountKey == input.Constraints.NextAccountKey && !item.UseAt.IsZero() && (first.IsZero() || item.UseAt.Before(first)) {
				first = item.UseAt
			}
		}
		if input.Constraints.NextAccountKey != "" && !first.IsZero() {
			for i := range result.Items {
				item := &result.Items[i]
				if records[item.CreditID].accountKey == input.Constraints.NextAccountKey || item.UseAt.IsZero() || item.UseAt.After(first) {
					continue
				}
				pinned := false
				for _, pin := range input.Constraints.FixedUses {
					pinned = pinned || pin.CreditID == item.CreditID
				}
				at := first.Add(time.Nanosecond)
				if pinned || at.After(item.UseBy) {
					result.Complete = false
					result.Exact = false
					result.Blockers = append(result.Blockers, ResetScheduleBlocker{Code: "next_reset_order_conflict"})
					result.Items = unfinishedResetScheduleItems(records, nil, nil, input.Now.UTC(), state.confidence)
					return result
				}
				item.UseAt = at
				item.Status = ResetScheduled
			}
		}
	}
	return result
}

func searchResetSchedule(initial simulationState) (resetSearchNode, bool, bool) {
	seed := resetSearchNode{useful: make(map[string]bool)}
	seed.recordStateAndPace(initial)
	nodes := []resetSearchNode{seed}
	if simulationActiveMultiplier(initial) == 0 && simulationHasDemand(initial) {
		nodes = branchImmediateResetConsumptions(seed)
	}
	finals := make([]resetSearchNode, 0)
	exact := true
	const maximumEvents = 10_000
	for iteration := 0; len(nodes) > 0 && iteration < maximumEvents; iteration++ {
		nextNodes := make([]resetSearchNode, 0, len(nodes)*2)
		for _, node := range nodes {
			if !node.state.now.Before(node.state.horizon) {
				if node.state.reserveCredit == "" {
					finals = append(finals, node)
				}
				continue
			}
			event, ok := nextSimulationEvent(node.state)
			if !ok {
				if node.state.reserveCredit == "" {
					node.state = advanceSimulationTo(node.state, node.state.horizon)
					finals = append(finals, node)
				}
				continue
			}
			nextNodes = append(nextNodes, expandResetSearchEvent(node, event)...)
		}
		if len(nextNodes) == 0 {
			nodes = nil
			break
		}
		var truncated bool
		nodes, truncated = pruneResetSearchNodes(nextNodes, resetScheduleBeamWidth)
		if truncated {
			exact = false
		}
	}
	for _, node := range nodes {
		if node.state.reserveCredit != "" {
			continue
		}
		if node.state.now.Before(node.state.horizon) {
			node.state = advanceSimulationTo(node.state, node.state.horizon)
		}
		finals = append(finals, node)
	}
	if len(finals) == 0 {
		return seed, false, false
	}
	sort.SliceStable(finals, func(i, j int) bool { return betterResetSearchNode(finals[i], finals[j]) })
	return finals[0], exact, true
}

func branchImmediateResetConsumptions(node resetSearchNode) []resetSearchNode {
	useful := usefulResetCredits(node.state)
	avoidedGap := projectedSimulationGap(node.state)
	for _, credit := range useful {
		node.useful[credit.id] = true
	}
	branches := make([]resetSearchNode, 0, len(useful))
	if len(useful) == 0 {
		branches = append(branches, cloneResetSearchNode(node))
	}
	for _, credit := range useful {
		branch := cloneResetSearchNode(node)
		state, restored, applied := applySimulationCredit(branch.state, credit.accountKey, credit.id)
		if !applied {
			continue
		}
		branch.recordStateAndPace(state)
		branch.consumptions = append(branch.consumptions, resetSearchConsumption{
			accountKey: credit.accountKey, creditID: credit.id, useBy: state.now,
			eventKind: simulationEventConsumption, restored: restored, avoidedGap: avoidedGap,
		})
		branches = append(branches, branch)
	}
	return branches
}

func expandResetSearchEvent(node resetSearchNode, event simulationEvent) []resetSearchNode {
	if event.kind == simulationEventExpiry && event.creditID == node.state.reserveCredit {
		// This branch depended on a second reset authorising the reserve.
		return nil
	}
	advanced := cloneResetSearchNode(node)
	advanced.state = advanceSimulationTo(advanced.state, event.at)
	if event.kind == simulationEventGlobalReset {
		advanced.state = processSimulationEvent(advanced.state, event)
		return []resetSearchNode{advanced}
	}
	if event.kind == simulationEventConsumption {
		var skipped bool
		advanced.state, skipped = skipFullWeeklyScheduledReset(advanced.state, event)
		if skipped {
			return []resetSearchNode{advanced}
		}
		state, restored, applied := applySimulationCredit(advanced.state, event.accountKey, event.creditID)
		if !applied {
			return nil
		}
		advanced.recordStateAndPace(state)
		advanced.consumptions = append(advanced.consumptions, resetSearchConsumption{accountKey: event.accountKey, creditID: event.creditID, useBy: event.at, eventKind: event.kind, restored: restored})
		return []resetSearchNode{advanced}
	}
	if node.state.adaptivePace {
		advanced.state = finishAdaptiveExhaustions(node.state, advanced.state)
	}
	useful := usefulResetCredits(advanced.state)
	for _, credit := range useful {
		advanced.useful[credit.id] = true
	}

	wait := cloneResetSearchNode(advanced)
	if event.kind == simulationEventExpiry {
		if credit, ok := wait.state.credits[event.creditID]; ok && credit.supported && resetCreditUseful(wait.state, credit) {
			wait.state.objective.UsefulExpiredUnused++
		}
	}
	wait.state = processSimulationEvent(wait.state, event)
	poolDry := simulationActiveMultiplier(wait.state) == 0
	gapStarts := poolDry && (event.kind == simulationEventExhaustion ||
		(node.state.adaptivePace && simulationActiveMultiplier(node.state) > 0))
	branches := make([]resetSearchNode, 0, len(useful)+1)
	if node.state.adaptivePace {
		if reserve, ok := branchAdaptiveReserveSpend(advanced, event); ok {
			branches = append(branches, reserve)
		}
		switch {
		case node.state.reserveCredit != "" && len(useful) > 0:
			// The reserve is only spendable against a dated next reset.
			// Once drained, redeem its committed credit promptly.
		case event.kind == simulationEventExpiryLead:
			var expiring []simulationCredit
			for _, credit := range useful {
				if credit.id == event.creditID {
					expiring = append(expiring, credit)
					break
				}
			}
			useful = expiring
		case !poolDry:
			useful = nil
		}
		if len(useful) == 0 && gapStarts {
			if paced, ok := bridgeAdaptiveReset(node, wait.state); ok {
				return append(branches, paced)
			}
		}
	}
	avoidedGap := int64(0)
	if poolDry && simulationHasDemand(wait.state) {
		avoidedGap = projectedSimulationGap(wait.state)
	}
	avoidableGap := gapStarts && len(useful) > 0 && simulationHasDemand(wait.state)
	reserveDue := node.state.reserveCredit != "" && len(useful) > 0
	if !avoidableGap && !reserveDue {
		branches = append(branches, wait)
	}
	for _, credit := range useful {
		branch := cloneResetSearchNode(advanced)
		state, restored, applied := applySimulationCredit(branch.state, credit.accountKey, credit.id)
		if !applied {
			continue
		}
		branch.recordStateAndPace(state)
		branch.consumptions = append(branch.consumptions, resetSearchConsumption{
			accountKey: credit.accountKey, creditID: credit.id, useBy: event.at,
			eventKind: event.kind, restored: restored, avoidedGap: avoidedGap,
		})
		branches = append(branches, branch)
	}
	return branches
}

func projectedSimulationGap(state simulationState) int64 {
	if simulationActiveMultiplier(state) > 0 || !simulationHasDemand(state) {
		return 0
	}
	end := state.horizon
	if event, ok := nextSimulationEvent(state); ok && event.at.Before(end) {
		end = event.at
	}
	if !end.After(state.now) {
		return 0
	}
	return int64(end.Sub(state.now) / time.Second)
}

func usefulResetCredits(state simulationState) []simulationCredit {
	credits := make([]simulationCredit, 0)
	firstByAccount := make(map[string]int)
	for _, id := range sortedSimulationCreditIDs(state) {
		credit := state.credits[id]
		if credit.fixedAt != nil || !resetCreditUseful(state, credit) {
			continue
		}
		if state.adaptivePace {
			if credit.expiresAt != nil && !credit.expiresAt.After(state.now) {
				continue
			}
			// Flexible credits on one account restore the same quota.
			// Spending the earliest expiry first preserves later options.
			if index, found := firstByAccount[credit.accountKey]; found {
				previous := credits[index]
				if credit.expiresAt != nil && (previous.expiresAt == nil || credit.expiresAt.Before(*previous.expiresAt)) {
					credits[index] = credit
				}
				continue
			}
			firstByAccount[credit.accountKey] = len(credits)
		}
		credits = append(credits, credit)
	}
	return credits
}

func resetCreditUseful(state simulationState, credit simulationCredit) bool {
	if !credit.supported || credit.grantedAt.After(state.now) || (state.nextAccountKey != "" && state.nextAccountKey != credit.accountKey) ||
		quota.KeepCreditForAnnouncedReset(state.now, state.globalResetAt, credit.expiresAt) {
		return false
	}
	if credit.expiresAt != nil && credit.expiresAt.Before(state.now) {
		return false
	}
	account, ok := state.accounts[credit.accountKey]
	if !ok {
		return false
	}
	if weekly, ok := account.windows[quota.Window7Day]; ok {
		if state.adaptivePace {
			return weekly.remaining == 0
		}
		return 100-weekly.remaining >= 1
	}
	if state.adaptivePace {
		return false
	}
	short, ok := account.windows[quota.Window5Hour]
	return ok && 100-short.remaining >= 1
}

func cloneResetSearchNode(node resetSearchNode) resetSearchNode {
	cloned := node
	cloned.state = cloneSimulationState(node.state)
	cloned.consumptions = append([]resetSearchConsumption(nil), node.consumptions...)
	cloned.useful = make(map[string]bool, len(node.useful))
	for id, useful := range node.useful {
		cloned.useful[id] = useful
	}
	return cloned
}

func pruneResetSearchNodes(nodes []resetSearchNode, width int) ([]resetSearchNode, bool) {
	sort.SliceStable(nodes, func(i, j int) bool { return betterResetSearchNode(nodes[i], nodes[j]) })
	kept := make([]resetSearchNode, 0, min(len(nodes), width))
	for _, candidate := range nodes {
		dominated := false
		for _, existing := range kept {
			if dominatesResetSearchNode(existing, candidate) {
				dominated = true
				break
			}
		}
		if !dominated {
			kept = append(kept, candidate)
		}
	}
	truncated := len(kept) > width
	if truncated {
		kept = kept[:width]
	}
	return kept, truncated
}

func dominatesResetSearchNode(left, right resetSearchNode) bool {
	if !left.state.now.Equal(right.state.now) || resetCreditFingerprint(left.state) != resetCreditFingerprint(right.state) ||
		resetUsefulFingerprint(left.useful) != resetUsefulFingerprint(right.useful) || left.state.nextAccountKey != right.state.nextAccountKey ||
		left.state.reserveCredit != right.state.reserveCredit ||
		!left.state.paceUntil.Equal(right.state.paceUntil) || left.state.pacePercent != right.state.pacePercent {
		return false
	}
	if betterResetObjective(right.state.objective, left.state.objective) {
		return false
	}
	for key, rightAccount := range right.state.accounts {
		leftAccount, ok := left.state.accounts[key]
		if !ok {
			return false
		}
		for _, name := range sharedResetWindows() {
			if leftAccount.windows[name].reserveReleased != rightAccount.windows[name].reserveReleased {
				return false
			}
			if leftAccount.windows[name].remaining < rightAccount.windows[name].remaining {
				return false
			}
		}
	}
	return true
}

func resetCreditFingerprint(state simulationState) string {
	ids := sortedSimulationCreditIDs(state)
	if state.adaptivePace {
		for i, id := range ids {
			if state.credits[id].expiryLeadChecked {
				ids[i] += "\x01"
			}
		}
	}
	return strings.Join(ids, "\x00")
}

func resetUsefulFingerprint(useful map[string]bool) string {
	ids := make([]string, 0, len(useful))
	for id, value := range useful {
		if value {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return strings.Join(ids, "\x00")
}

// BetterResetObjective compares forecasts in the planner's canonical priority order.
func BetterResetObjective(left, right ResetScheduleObjective) bool {
	return betterResetObjective(left, right)
}

func betterResetObjective(left, right ResetScheduleObjective) bool {
	switch {
	case left.UnmetDemandPctSeconds != right.UnmetDemandPctSeconds:
		return left.UnmetDemandPctSeconds < right.UnmetDemandPctSeconds
	case left.GapDurationSeconds != right.GapDurationSeconds:
		return left.GapDurationSeconds < right.GapDurationSeconds
	case left.UsefulExpiredUnused != right.UsefulExpiredUnused:
		return left.UsefulExpiredUnused < right.UsefulExpiredUnused
	case left.WeightedDiscardedPct != right.WeightedDiscardedPct:
		return left.WeightedDiscardedPct < right.WeightedDiscardedPct
	default:
		return left.RestoredPct > right.RestoredPct
	}
}

func betterResetSearchNode(left, right resetSearchNode) bool {
	if betterResetObjective(left.state.objective, right.state.objective) {
		return true
	}
	if betterResetObjective(right.state.objective, left.state.objective) {
		return false
	}
	leftTimes := resetConsumptionTimes(left.consumptions)
	rightTimes := resetConsumptionTimes(right.consumptions)
	for index := 0; index < min(len(leftTimes), len(rightTimes)); index++ {
		if !leftTimes[index].Equal(rightTimes[index]) {
			return leftTimes[index].After(rightTimes[index])
		}
	}
	if len(leftTimes) != len(rightTimes) {
		return len(leftTimes) < len(rightTimes)
	}
	leftFingerprint := resetSearchFingerprint(left)
	rightFingerprint := resetSearchFingerprint(right)
	return leftFingerprint < rightFingerprint
}

func resetConsumptionTimes(consumptions []resetSearchConsumption) []time.Time {
	ordered := append([]resetSearchConsumption(nil), consumptions...)
	sort.Slice(ordered, func(i, j int) bool {
		if ordered[i].accountKey != ordered[j].accountKey {
			return ordered[i].accountKey < ordered[j].accountKey
		}
		return ordered[i].creditID < ordered[j].creditID
	})
	times := make([]time.Time, len(ordered))
	for index, consumption := range ordered {
		times[index] = consumption.useBy
	}
	return times
}

func resetSearchFingerprint(node resetSearchNode) string {
	parts := []string{node.state.now.Format(time.RFC3339Nano), resetCreditFingerprint(node.state), node.state.nextAccountKey}
	if node.state.reserveCredit != "" {
		parts = append(parts, node.state.reserveCredit)
	}
	if !node.state.paceUntil.IsZero() {
		parts = append(parts, node.state.paceUntil.Format(time.RFC3339Nano), strconv.Itoa(node.state.pacePercent))
	}
	for _, consumption := range node.consumptions {
		parts = append(parts, consumption.accountKey, consumption.creditID, consumption.useBy.Format(time.RFC3339Nano))
	}
	return strings.Join(parts, "\x00")
}

func simulationHasDemand(state simulationState) bool {
	for _, demand := range state.totalDemand {
		if demand > 0 {
			return true
		}
	}
	return false
}

func resetCreditRecords(input ResetScheduleInput) map[string]resetCreditRecord {
	records := make(map[string]resetCreditRecord)
	for _, account := range input.Accounts {
		for _, credit := range account.Credits {
			if _, exists := records[credit.ID]; exists {
				continue
			}
			records[credit.ID] = resetCreditRecord{
				credit: credit, accountKey: account.Key, email: account.Email, accountID: account.AccountID,
			}
		}
	}
	return records
}

func projectResetScheduleItems(
	records map[string]resetCreditRecord,
	consumed map[string]resetSearchConsumption,
	useful map[string]bool,
	now time.Time,
	confidence ResetScheduleConfidence,
) []ResetScheduleItem {
	items := make([]ResetScheduleItem, 0, len(records))
	ids := sortedResetCreditRecordIDs(records)
	for _, id := range ids {
		record := records[id]
		if consumption, ok := consumed[id]; ok {
			useAt := consumption.useBy.Add(-5 * time.Minute)
			if useAt.Before(now) {
				useAt = now
			}
			status := ResetScheduled
			if !useAt.After(now) {
				status = ResetDueNow
			}
			item := ResetScheduleItem{
				AccountEmail: record.email, AccountID: record.accountID, CreditID: id,
				UseAt: useAt, UseBy: consumption.useBy, Status: status, Confidence: confidence,
				RestoredPct: consumption.restored, AvoidedGapSec: consumption.avoidedGap,
			}
			item.ReasonCodes = resetConsumptionReasons(record, consumption, confidence)
			items = append(items, item)
			continue
		}
		status := ResetNotUseful
		if !record.credit.Supported {
			status = ResetUnsupported
		} else if record.credit.ExpiresAt == nil || useful[id] {
			status = ResetDeferred
		}
		items = append(items, ResetScheduleItem{
			AccountEmail: record.email, AccountID: record.accountID, CreditID: id,
			Status: status, Confidence: confidence,
		})
	}
	sortResetScheduleItems(items)
	return items
}

func unfinishedResetScheduleItems(
	records map[string]resetCreditRecord,
	consumed map[string]resetSearchConsumption,
	useful map[string]bool,
	now time.Time,
	confidence ResetScheduleConfidence,
) []ResetScheduleItem {
	items := projectResetScheduleItems(records, consumed, useful, now, confidence)
	for index := range items {
		if items[index].Status != ResetUnsupported {
			items[index].Status = ResetDeferred
			items[index].UseAt = time.Time{}
			items[index].UseBy = time.Time{}
		}
	}
	return items
}

func resetConsumptionReasons(record resetCreditRecord, consumption resetSearchConsumption, confidence ResetScheduleConfidence) []ResetScheduleReason {
	reasons := make([]ResetScheduleReason, 0, 3)
	switch consumption.eventKind {
	case simulationEventExpiry, simulationEventExpiryLead:
		reasons = append(reasons, ResetReasonExpiryPressure)
	case simulationEventNaturalReset:
		reasons = append(reasons, ResetReasonNaturalReset)
	case simulationEventExhaustion, simulationEventConsumption:
		reasons = append(reasons, ResetReasonGapAvoidance)
	}
	if record.credit.ExpiresAt != nil && consumption.useBy.Equal(record.credit.ExpiresAt.UTC()) &&
		consumption.eventKind != simulationEventExpiry && consumption.eventKind != simulationEventExpiryLead {
		reasons = append(reasons, ResetReasonExpiryPressure)
	}
	reasons = append(reasons, ResetReasonWasteReduction)
	if confidence == ResetConfidenceLow {
		reasons = append(reasons, ResetReasonRateFallback)
	}
	return reasons
}

func sortResetScheduleItems(items []ResetScheduleItem) {
	sort.SliceStable(items, func(i, j int) bool {
		leftActionable := items[i].Status == ResetScheduled || items[i].Status == ResetDueNow
		rightActionable := items[j].Status == ResetScheduled || items[j].Status == ResetDueNow
		if leftActionable != rightActionable {
			return leftActionable
		}
		if leftActionable && !items[i].UseAt.Equal(items[j].UseAt) {
			return items[i].UseAt.Before(items[j].UseAt)
		}
		if items[i].AccountEmail != items[j].AccountEmail {
			return items[i].AccountEmail < items[j].AccountEmail
		}
		if items[i].AccountID != items[j].AccountID {
			return items[i].AccountID < items[j].AccountID
		}
		return items[i].CreditID < items[j].CreditID
	})
}

func sortedResetCreditRecordIDs(records map[string]resetCreditRecord) []string {
	ids := make([]string, 0, len(records))
	for id := range records {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}
