package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/aggregate"
	"github.com/jacobcxdev/cq/internal/history"
	codex "github.com/jacobcxdev/cq/internal/provider/codex"
	"github.com/jacobcxdev/cq/internal/quota"
	"github.com/jacobcxdev/cq/internal/resetcoord"
)

func TestSharedProjectionReplacesLocalAuthorityAndKeepsClaim(t *testing.T) {
	now := time.Unix(10_000, 0).UTC()
	expiry := now.Add(time.Hour)
	local := codex.ResetAutomationState{Revision: 42, Enabled: true, Mode: codex.ResetAutomationAdaptive, Entries: []codex.ResetAutomationEntry{
		{ID: "old", AccountKey: "a", CreditID: "old", State: codex.ResetAutomationPending},
		{ID: "pending", AccountKey: "b", CreditID: "ambiguous", State: codex.ResetAutomationRunning},
	}}
	view := sharedProjection{
		revision: 17, owner: "mac", enabled: true, valid: true, expires: expiry,
		plan: &quota.WeeklyPlan{AsOf: now, Until: expiry, Accounts: []string{"a"}},
		entries: []codex.ResetAutomationEntry{
			{ID: "grant", AccountKey: "a", CreditID: "x", State: codex.ResetAutomationPending},
		},
	}
	applySharedProjection(&local, view)
	if !local.Enabled || local.AutoEnrol || local.SharedPlan == nil || local.SharedPlan.Revision != 17 || local.SharedPlan.Owner != "mac" {
		t.Fatalf("local authority leaked or shared revision lost: %+v", local)
	}
	if local.Entry("old") != nil || local.Entry("pending") == nil || local.Entry("grant") == nil {
		t.Fatalf("only shared actions and durable local claims expected: %+v", local.Entries)
	}
	if local.WeeklyPlan == nil || local.WeeklyPlan.Revision != 43 || !local.NextReplanAt.Equal(expiry) {
		t.Fatalf("publication did not align with next local revision: %+v", local)
	}
	if view.plan.Revision != 0 {
		t.Fatal("projection mutated the authenticated input")
	}
}

func TestSharedProjectionDropsOldActionsWhenDisabled(t *testing.T) {
	now := time.Unix(10_000, 0).UTC()
	local := codex.ResetAutomationState{Revision: 7, Enabled: true, PlanValid: true, WeeklyPlan: &quota.WeeklyPlan{AsOf: now}, Entries: []codex.ResetAutomationEntry{
		{ID: "old", AccountKey: "a", CreditID: "old", State: codex.ResetAutomationPending},
	}}
	applySharedProjection(&local, sharedProjection{revision: 18, expires: now})
	if local.Enabled || local.PlanValid || local.WeeklyPlan != nil || len(local.Entries) != 0 {
		t.Fatalf("disabled shared portfolio still authorises work: %+v", local)
	}
}

func TestSharedProjectionPreservesOrdinaryExpiryForExistingHold(t *testing.T) {
	asOf := time.Unix(10_000, 0).UTC()
	expiry, refill := asOf.Add(time.Minute), asOf.Add(time.Hour)
	ids, err := resetcoord.NewIdentityMap(bytes.Repeat([]byte{1}, 32), []codex.LogicalAccount{{
		Key: "a", Identity: codex.AccountIdentity{AccountID: "workspace", UserID: "user"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	key, _ := ids.Account("a")
	decision, err := resetcoord.EncodeCanonicalDecision(&quota.WeeklyPlan{
		AsOf: asOf, Until: refill, Accounts: []string{key}, ResetAt: map[string]time.Time{key: refill},
	})
	if err != nil {
		t.Fatal(err)
	}
	state := resetcoord.State{Accounts: []string{key}, Policy: resetcoord.Policy{Enabled: true, Revision: 1},
		Plan: &resetcoord.Plan{Revision: 2, PublishRequest: resetcoord.PublishRequest{PolicyRevision: 1, ExpiresAt: expiry.Unix(), Decision: decision}}}
	previous := codex.ResetAutomationState{PlanValid: true, WeeklyPlan: &quota.WeeklyPlan{AsOf: asOf},
		SharedPlan: &quota.SharedResetPlanStatus{Revision: 2, AsOf: asOf, ExpiresAt: expiry}}
	view, err := decodeSharedProjection(state, ids, nil, previous, expiry)
	if err != nil || view.valid || !view.expires.Equal(expiry) {
		t.Fatalf("expired plan retained execution authority or lost ordinary expiry: %+v, %v", view, err)
	}
	state.Policy.Revision++
	view, err = decodeSharedProjection(state, ids, nil, previous, expiry)
	if err != nil || view.valid || !view.expires.Equal(asOf) {
		t.Fatalf("policy-invalidated plan retained its ordinary expiry: %+v, %v", view, err)
	}
}

func sharedCreditsForTest(state resetcoord.State, now time.Time) (*quota.WeeklyPlan, []resetcoord.Action, error) {
	outcome, err := buildSharedCredits(state, now, nil)
	return outcome.plan, outcome.actions, err
}

func TestSharedBankedCreditsShowsHeldGrantsWhilePaused(t *testing.T) {
	now := time.Unix(10_000, 0).UTC()
	next := now.Add(24 * time.Hour)
	a := resetcoord.Observation{Account: "a", ObservedAt: now.Unix(), Grants: []resetcoord.Grant{
		{Grant: "held", ExpiresAt: next.Unix()},
		{Grant: "spent", ExpiresAt: now.Add(time.Hour).Unix()},
		{Grant: "expired", ExpiresAt: now.Unix()},
	}}
	state := resetcoord.State{
		Accounts:     []string{"a", "b"},
		Observations: []resetcoord.Observation{a, a, {Account: "b", ObservedAt: now.Unix(), Grants: []resetcoord.Grant{{Grant: "held", ExpiresAt: next.Add(time.Hour).Unix()}}}},
		Policy:       resetcoord.Policy{Holds: []resetcoord.GrantRef{{Account: "a", Grant: "held"}}},
		Claims:       []resetcoord.Claim{{Account: "a", Grant: "spent", Outcome: resetcoord.Applied}},
	}
	observed, count, expiry := sharedBankedCredits(state, now)
	if count == nil || *count != 2 || !expiry.Equal(next) ||
		observed["a"].Count == nil || *observed["a"].Count != 1 || !observed["a"].NextExpiry.Equal(next) {
		t.Fatalf("banked credits = %v, earliest expiry = %s, observed = %+v", count, expiry, observed)
	}
	state.Observations[2].ObservedAt = now.Add(-6 * time.Minute).Unix()
	observed, count, expiry = sharedBankedCredits(state, now)
	if count != nil || !expiry.Equal(next) || len(observed) != 1 {
		t.Fatalf("stale account became part of an exact total: %v, %s, %+v", count, expiry, observed)
	}
}

func TestSharedPlanningUsesRosterAndConfirmedGrantIdentity(t *testing.T) {
	now := time.Unix(10_000, 0).UTC()
	refill := now.Add(72 * time.Hour)
	expiry := now.Add(6 * time.Hour)
	state := resetcoord.State{
		Policy: resetcoord.Policy{Enabled: true, AutoEnrol: true},
		Observations: []resetcoord.Observation{{
			Account: "a", ObservedAt: now.Unix(), ResetAt: refill.Unix(), Remaining: 0,
			Grants: []resetcoord.Grant{{Grant: "x", ExpiresAt: expiry.Unix()}},
		}},
		Claims: []resetcoord.Claim{{Account: "a", Grant: "x", Outcome: resetcoord.Applied}},
	}
	plan, actions, err := sharedCreditsForTest(state, now)
	if err != nil || plan == nil || len(actions) != 0 {
		t.Fatalf("completed grant cannot reappear as an actionable credit: %+v %+v %v", plan, actions, err)
	}
	state.Observations[0].ObservedAt = now.Add(-6 * time.Minute).Unix()
	if _, _, err := sharedCreditsForTest(state, now); err == nil {
		t.Fatal("stale physical quota produced an actionable plan")
	}
}

func TestSharedPlanBecomesStaleAfterPeerDispatchAndRefill(t *testing.T) {
	now := time.Unix(10000, 0).UTC()
	epoch := now.Add(time.Hour).Unix()
	state := resetcoord.State{
		Policy:       resetcoord.Policy{Enabled: true, Revision: 5},
		Observations: []resetcoord.Observation{{Account: "a", ResetAt: epoch}},
		Plan: &resetcoord.Plan{Revision: 10, PublishRequest: resetcoord.PublishRequest{
			PolicyRevision: 5, ExpiresAt: now.Add(time.Minute).Unix(),
			Decision: json.RawMessage(fmt.Sprintf(`{"reset_at":{"a":%q}}`, time.Unix(epoch, 0).UTC().Format(time.RFC3339))),
			Actions:  []resetcoord.Action{{GrantRef: resetcoord.GrantRef{Account: "a", Grant: "g"}, ResetAt: epoch}},
		}},
	}
	if !sharedPlanCurrent(state, now) {
		t.Fatal("still-current plan was discarded")
	}
	state.ObservationGeneration++
	if sharedPlanCurrent(state, now) {
		t.Fatal("meaningful observation from a follower did not invalidate the plan")
	}
	state.Plan.ObservationGeneration = state.ObservationGeneration
	state.Claims = []resetcoord.Claim{{Account: "a", Grant: "g", State: resetcoord.Armed}}
	if sharedPlanCurrent(state, now) {
		t.Fatal("armed peer credit remained presented as future action")
	}
	state.Claims[0].State, state.Claims[0].Outcome = resetcoord.Completed, resetcoord.Applied
	state.Observations = nil
	if sharedPlanCurrent(state, now) {
		t.Fatal("old refill epoch remained current after a completed peer claim")
	}
	state.Claims = nil
	state.Observations = []resetcoord.Observation{{Account: "a", ResetAt: epoch + 7*86400}}
	if sharedPlanCurrent(state, now) {
		t.Fatal("published plan remained current after its physical epoch changed")
	}
}

func TestSharedProjectionUsesCommittedBalanceAndRetainsReceiptAgainstStalePlan(t *testing.T) {
	now := time.Unix(10_000, 0).UTC()
	refill := now.Add(time.Hour)
	ids, err := resetcoord.NewIdentityMap(bytes.Repeat([]byte{2}, 32), []codex.LogicalAccount{{
		Key: "local", Identity: codex.AccountIdentity{AccountID: "workspace", UserID: "user"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	account, _ := ids.Account("local")
	grant, err := ids.Grant("local", "credit")
	if err != nil {
		t.Fatal(err)
	}
	decision, err := resetcoord.EncodeCanonicalDecision(&quota.WeeklyPlan{
		AsOf: now, Until: refill, Accounts: []string{account},
		ResetAt:       map[string]time.Time{account: refill},
		CreditAccount: account, CreditID: grant, CreditAt: now.Add(time.Minute),
	})
	if err != nil {
		t.Fatal(err)
	}
	state := resetcoord.State{
		Policy: resetcoord.Policy{Enabled: true, Revision: 5}, ObservationGeneration: 13,
		Observations: []resetcoord.Observation{{Account: account, ResetAt: refill.Unix(), Remaining: 12}},
		Plan: &resetcoord.Plan{Revision: 8, Device: "mac", Balances: map[string]float64{account: 30}, PublishRequest: resetcoord.PublishRequest{
			Decision: decision, PolicyRevision: 5, ExpiresAt: refill.Unix(), ObservationGeneration: 13,
			Actions: []resetcoord.Action{{GrantRef: resetcoord.GrantRef{Account: account, Grant: grant}, ResetAt: refill.Unix()}},
		}},
	}
	previous := codex.ResetAutomationState{Entries: []codex.ResetAutomationEntry{{ID: grant, AccountKey: "local", CreditID: "credit"}}}
	view, err := decodeSharedProjection(state, ids, nil, previous, now)
	if err != nil || view.plan == nil || len(view.plan.Expected["local"]) != 1 || view.plan.Expected["local"][0].Remaining != 30 {
		t.Fatalf("fresh usage rewrote committed evidence: %+v, %v", view.plan, err)
	}
	state.Claims = []resetcoord.Claim{{Account: account, Grant: grant, Outcome: resetcoord.Applied, CompletedAt: now.Unix()}}
	view, err = decodeSharedProjection(state, ids, nil, previous, now)
	if err != nil || view.valid || len(view.entries) != 1 || view.entries[0].Outcome != codex.ConsumeReset || view.entries[0].CreditID != "credit" {
		t.Fatalf("stale plan lost exact terminal receipt: %+v, %v", view, err)
	}
}

func TestSharedPlanningUsesFrozenHintAndResumesOrdinaryDemand(t *testing.T) {
	now := time.Unix(10000, 0).UTC()
	until := now.Add(2 * time.Hour)
	refill := now.Add(4 * time.Hour)
	unit := 1 / time.Hour.Seconds()
	hint := &quota.DemandHint{
		Start: now, Until: until, Multiplier: 2, ReferenceRate: 3 * unit, OrdinaryKnown: true, OrdinaryRate: unit,
		AccountRates: map[string]float64{"shared": 3 * unit}, OrdinaryAccountRates: map[string]float64{"shared": unit},
		Workloads: []quota.DemandHintWorkload{{AccountKey: "shared", EligibleAccounts: []string{"shared"}, BurnUnitsPerS: 3 * unit}},
	}
	state := resetcoord.State{Device: "mac", Hint: hint, Observations: []resetcoord.Observation{{
		Account: "shared", ObservedAt: now.Unix(), ResetAt: refill.Unix(), Remaining: 14,
		Windows: map[string]resetcoord.ObservedWindow{"7d": {
			Remaining: 14, ResetAt: refill.Unix(), BurnPctPerSecond: 2 * unit,
			RateSource: "observed",
		}},
	}}}
	first, _, err := sharedCreditsForTest(state, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(first.PaceTargets) != 2 || !first.PaceTargets[0].Until.Equal(until) || !first.HintUntil.Equal(until) ||
		math.Abs(first.PaceTargets[0].Rate-6*unit) > 1e-12 || math.Abs(first.PaceTargets[1].Rate-unit) > 1e-12 {
		t.Fatalf("shared hint failed to preserve captured phase rates at a free refill: %+v", first)
	}
	state.Device = "pc"
	state.Observations[0].ObservedAt = now.Add(time.Minute).Unix()
	w := state.Observations[0].Windows["7d"]
	w.BurnPctPerSecond = 7 * unit
	state.Observations[0].Windows["7d"] = w
	second, _, err := sharedCreditsForTest(state, now.Add(time.Minute))
	if err != nil || len(second.PaceTargets) != 2 || math.Abs(second.PaceTargets[0].Rate-6*unit) > 1e-12 || !second.HintUntil.Equal(until) {
		t.Fatalf("takeover re-captured the hint from newer burn: %+v, %v", second, err)
	}
	state.Observations[0].ObservedAt = until.Unix()
	third, _, err := sharedCreditsForTest(state, until)
	if err != nil || !third.HintUntil.IsZero() || len(third.PaceTargets) != 0 {
		t.Fatalf("hint remained active at expiry: %+v, %v", third, err)
	}
}

func TestSharedProjectionMapsHintToLocalAliasAndClearsIt(t *testing.T) {
	now := time.Unix(11000, 0).UTC()
	ids, err := resetcoord.NewIdentityMap(bytes.Repeat([]byte{1}, 32), []codex.LogicalAccount{{
		Key: "pc-alias", Identity: codex.AccountIdentity{AccountID: "workspace", UserID: "user"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	opaque, _ := ids.Account("pc-alias")
	until := now.Add(time.Hour)
	hint := &quota.DemandHint{Start: now, Until: until, ReferenceRate: 3, Multiplier: 2,
		AccountRates: map[string]float64{opaque: 3},
		Workloads:    []quota.DemandHintWorkload{{AccountKey: opaque, EligibleAccounts: []string{opaque}, BurnUnitsPerS: 3}},
	}
	view, err := decodeSharedProjection(resetcoord.State{Hint: hint}, ids, nil, codex.ResetAutomationState{}, now)
	if err != nil {
		t.Fatal(err)
	}
	var mirror codex.ResetAutomationState
	applySharedProjection(&mirror, view)
	if mirror.DemandHint == nil || !mirror.DemandHint.Valid() || mirror.DemandHint.AccountRates["pc-alias"] != 3 ||
		mirror.DemandHint.Workloads[0].AccountKey != "pc-alias" || mirror.DemandHint.Workloads[0].EligibleAccounts[0] != "pc-alias" {
		t.Fatalf("missing or unscoped shared hint in local mirror: %+v", mirror.DemandHint)
	}
	if hint.AccountRates[opaque] != 3 || hint.Workloads[0].AccountKey != opaque {
		t.Fatal("decoding changed authoritative remote identities")
	}
	view, err = decodeSharedProjection(resetcoord.State{Hint: hint}, ids, nil, mirror, until)
	if err != nil {
		t.Fatal(err)
	}
	if sharedProjectionUnchanged(mirror, view) {
		t.Fatal("expiry failed to trigger a mirror update")
	}
	applySharedProjection(&mirror, view)
	if mirror.DemandHint != nil {
		t.Fatalf("expired hint survived mirror update: %+v", mirror.DemandHint)
	}
}

func TestSharedPlanningMatchesSingleDeviceWithSameInputs(t *testing.T) {
	now := time.Unix(12000, 0).UTC()
	ids, err := resetcoord.NewIdentityMap(bytes.Repeat([]byte{3}, 32), []codex.LogicalAccount{{
		Key: "mac", Identity: codex.AccountIdentity{AccountID: "workspace", UserID: "user"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	account, _ := ids.Account("mac")
	grant, err := ids.Grant("mac", "credit")
	if err != nil {
		t.Fatal(err)
	}
	for _, withHint := range []bool{false, true} {
		t.Run(fmt.Sprint(withHint), func(t *testing.T) {
			unit := 1 / time.Hour.Seconds()
			expiry := now.Add(3 * time.Hour)
			refill := now.Add(7 * time.Hour)
			forecast := &quota.WorkloadForecast{Rate: 25 * unit, Until: now.Add(5 * time.Minute)}
			w := aggregate.ResetScheduleWindowInput{
				RemainingPct: 30, ResetAt: refill, Period: quota.PeriodFor(quota.Window7Day),
				BurnPctPerS: 10 * unit, RateSource: aggregate.ResetRateObserved, WorkloadForecast: forecast,
				EligibleAccounts: []string{"mac"},
			}
			input := codexResetRecommendationInputs{portfolio: aggregate.ResetScheduleInput{
				Now: now, AdaptivePace: true, Accounts: []aggregate.ResetScheduleAccountInput{{
					Key: "mac", AccountID: "workspace", Multiplier: 2, SystemAccount: true,
					Windows: map[quota.WindowName]aggregate.ResetScheduleWindowInput{quota.Window7Day: w},
					Credits: []aggregate.ResetScheduleCreditInput{{ID: "credit", Supported: true, ExpiresAt: &expiry}},
				}},
			}, reserve: quota.ReservePolicy{Window: quota.Window7Day, AccountKey: "mac", Percent: 5}}
			input.portfolio.Workloads = aggregate.ObservedResetWorkloads(input.portfolio.Accounts)
			state := resetcoord.State{Policy: resetcoord.Policy{
				Enabled: true, AllowedGrants: []resetcoord.GrantRef{{Account: account, Grant: grant}},
			}, Accounts: []string{account}}
			if withHint {
				local := quota.DemandHint{Start: now, Until: now.Add(2 * time.Hour), Multiplier: 2,
					ReferenceRate: 10 * unit, OrdinaryKnown: true, OrdinaryRate: 4 * unit,
					AccountRates: map[string]float64{"mac": 10 * unit}, OrdinaryAccountRates: map[string]float64{"mac": 4 * unit}}
				input.portfolio.DemandHint = &local
				remote := local
				remote.AccountRates, remote.OrdinaryAccountRates = map[string]float64{account: 10 * unit}, map[string]float64{account: 4 * unit}
				state.Hint = &remote
			}
			recent := 17 * unit
			input.estimates = history.RateEstimates{{ProviderID: "codex", AccountKey: "workspace", Window: "7d"}: {RecentRatePctPerS: &recent, WorkloadActive: new(true)}}
			historySource := &hintHistory{ordinary: map[history.BurnRateKey]float64{{ProviderID: "codex", AccountKey: "workspace", Window: "7d"}: 4 * unit}}
			state.Observations = sharedObservations(input, ids, historySource)
			loc, err := input.recommend(&aggregate.ResetScheduleConstraints{AllowedCredits: []aggregate.ResetScheduleCreditRef{{AccountKey: "mac", CreditID: "credit"}}})
			if err != nil {
				t.Fatal(err)
			}
			shr, actions, err := sharedCreditsForTest(state, now)
			if err != nil {
				t.Fatal(err)
			}
			locWire, err := ids.EncodeDecision(loc.WeeklyPlan)
			if err != nil {
				t.Fatal(err)
			}
			shrWire, err := resetcoord.EncodeCanonicalDecision(shr)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(locWire, shrWire) {
				t.Fatalf("same inputs changed across coordination: standalone=%s shared=%s", locWire, shrWire)
			}
			if !withHint {
				if loc.NextPace == nil || loc.WeeklyPlan.NextPace != nil || len(loc.WeeklyPlan.CreditPaceTargets) == 0 {
					t.Fatalf("fixture must have an internal-only conditional continuation: %+v / %+v", loc.NextPace, loc.WeeklyPlan)
				}
				request, _, err := sharedPlanningDecision(state, ids, input.portfolio.Accounts, now)
				if err != nil || !reflect.DeepEqual(request.NextPace, loc.NextPace) {
					t.Fatalf("shared publication lost conditional continuation: %+v, %v", request.NextPace, err)
				}
				request.ExpiresAt = now.Add(time.Minute).Unix()
				state.Plan = &resetcoord.Plan{PublishRequest: request, Revision: 1}
				view, err := decodeSharedProjection(state, ids, input.portfolio.Accounts, codex.ResetAutomationState{}, now)
				if err != nil || !view.valid {
					t.Fatalf("projection invalid: %+v, %v", view, err)
				}
				var mirrored codex.ResetAutomationState
				applySharedProjection(&mirrored, view)
				if !reflect.DeepEqual(mirrored.NextPace, loc.NextPace) {
					t.Fatalf("shared mirror lost conditional continuation: %+v", mirrored.NextPace)
				}
				later := loc.NextPace.From.Add(time.Second)
				state.Observations[0].ObservedAt = later.Unix()
				state.Observations[0].Grants = nil
				following, _, err := sharedPlanningDecision(state, ids, input.portfolio.Accounts, later)
				if err != nil || !following.ContinuePace {
					t.Fatalf("shared successor did not continue the phase after the prior plan TTL: %+v, %v", following, err)
				}
			}
			wantAt := loc.Items[0].UseAt
			if (wantAt.IsZero() && len(actions) != 0) ||
				(!wantAt.IsZero() && (len(actions) != 1 || actions[0].At != wantAt.Unix())) {
				t.Fatalf("credit action diverged: local=%+v shared=%+v", loc.Items, actions)
			}
			observed := state.Observations[0].Windows["7d"]
			if observed.OrdinaryPctPerSecond == nil || *observed.OrdinaryPctPerSecond != 4*unit ||
				observed.WorkloadActive == nil || !*observed.WorkloadActive ||
				observed.RecentPctPerSecond == nil || *observed.RecentPctPerSecond != recent ||
				observed.ForecastRatePctPerSecond == nil || *observed.ForecastRatePctPerSecond != forecast.Rate || observed.ForecastUntil != forecast.Until.Unix() {
				t.Fatalf("qualified history lost in shared projection: %+v", observed)
			}
		})
	}
}

func TestSharedReplayRecoversRefillWasteWithoutPublishingIt(t *testing.T) {
	now := time.Unix(15_000, 0).UTC()
	firstRefill := now.Add(6 * time.Hour)
	ids, err := resetcoord.NewIdentityMap(bytes.Repeat([]byte{9}, 32), []codex.LogicalAccount{
		{Key: "a", Identity: codex.AccountIdentity{AccountID: "workspace-a", UserID: "user"}},
		{Key: "b", Identity: codex.AccountIdentity{AccountID: "workspace-b", UserID: "user"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	state := resetcoord.State{Device: "mac", Devices: []resetcoord.Device{{ID: "mac"}, {ID: "pc"}},
		Policy: resetcoord.Policy{Enabled: true, AutoEnrol: true, Revision: 1}}
	var local []aggregate.ResetScheduleAccountInput
	for _, a := range []struct {
		key         codex.AccountKey
		remaining   float64
		ratePerHour float64
		reset       time.Time
	}{
		{"a", 4, 0.5, firstRefill},
		{"b", 20, 1, now.Add(48 * time.Hour)},
	} {
		account, _ := ids.Account(a.key)
		rate := a.ratePerHour / time.Hour.Seconds()
		state.Accounts = append(state.Accounts, account)
		state.Observations = append(state.Observations, resetcoord.Observation{
			Account: account, Remaining: a.remaining, ObservedAt: now.Unix(), ResetAt: a.reset.Unix(),
			Multiplier: 1, Windows: map[string]resetcoord.ObservedWindow{"7d": {
				Remaining: a.remaining, ResetAt: a.reset.Unix(), BurnPctPerSecond: rate,
				RateSource: "observed", EligibleAccounts: []string{account},
			}},
		})
		local = append(local, aggregate.ResetScheduleAccountInput{
			Key: string(a.key), Multiplier: 1, Windows: map[quota.WindowName]aggregate.ResetScheduleWindowInput{quota.Window7Day: {
				RemainingPct: a.remaining, ResetAt: a.reset, Period: quota.PeriodFor(quota.Window7Day),
				BurnPctPerS: rate, RateSource: aggregate.ResetRateObserved, EligibleAccounts: []string{string(a.key)},
			}},
		})
	}
	request, _, err := sharedPlanningDecision(state, ids, local, now)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(request.Decision, []byte("refill_waste")) {
		t.Fatalf("private display evidence leaked onto the coordinator wire: %s", request.Decision)
	}
	request.PolicyRevision, request.ExpiresAt = state.Policy.Revision, now.Add(time.Minute).Unix()
	state.Plan = &resetcoord.Plan{Revision: 11, Device: "mac", PublishRequest: request}
	view, err := decodeSharedProjection(state, ids, local, codex.ResetAutomationState{}, now)
	if err != nil || view.plan == nil || view.plan.RefillWaste == nil {
		t.Fatalf("shared replay lost locally derived display evidence: %+v, %v", view.plan, err)
	}
	if got := view.plan.RefillWaste; got.Percent != 1 || !got.At.Equal(firstRefill) {
		t.Fatalf("replayed waste = %+v, want 1%% at %s", got, firstRefill)
	}
}

func TestSingleDeviceSharedPlanningPreservesLocalTieBreakAndPrivatePoolInputs(t *testing.T) {
	now := time.Unix(15000, 0).UTC()
	refill, expiry := now.Add(7*24*time.Hour), now.Add(4*time.Hour)
	var ids *resetcoord.IdentityMap
	var personA, personB string
	for i := range 64 {
		var err error
		ids, err = resetcoord.NewIdentityMap(bytes.Repeat([]byte{byte(i)}, 32), []codex.LogicalAccount{
			{Key: "a", Identity: codex.AccountIdentity{AccountID: "workspace-a", UserID: "user"}},
			{Key: "b", Identity: codex.AccountIdentity{AccountID: "workspace-b", UserID: "user"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		personA, _ = ids.Account("a")
		personB, _ = ids.Account("b")
		if personA > personB {
			break
		}
	}
	if personA <= personB {
		t.Fatal("fixture needs reversed local and opaque order")
	}
	state := resetcoord.State{Accounts: []string{personA, personB}, Device: "mac", Devices: []resetcoord.Device{{ID: "mac"}},
		Policy: resetcoord.Policy{Enabled: true, AutoEnrol: true, Revision: 7}}
	var local []aggregate.ResetScheduleAccountInput
	for _, key := range []codex.AccountKey{"a", "b"} {
		account, _ := ids.Account(key)
		grant, _ := ids.Grant(key, "credit")
		window := aggregate.ResetScheduleWindowInput{
			RemainingPct: 10, ResetAt: refill, Period: quota.PeriodFor(quota.Window7Day), BurnPctPerS: 2 / time.Hour.Seconds(),
			RateSource: aggregate.ResetRateObserved, EligibleAccounts: []string{string(key)},
		}
		local = append(local, aggregate.ResetScheduleAccountInput{
			Key: string(key), Multiplier: 1, Windows: map[quota.WindowName]aggregate.ResetScheduleWindowInput{quota.Window7Day: window},
			Credits: []aggregate.ResetScheduleCreditInput{{ID: "credit", Supported: true, ExpiresAt: &expiry}},
		})
		state.Observations = append(state.Observations, resetcoord.Observation{Account: account, Remaining: 10, ObservedAt: now.Unix(), ResetAt: refill.Unix(),
			Multiplier: 1, Windows: map[string]resetcoord.ObservedWindow{
				"7d": {Remaining: 10, ResetAt: refill.Unix(), BurnPctPerSecond: window.BurnPctPerS,
					RateSource: "observed", EligibleAccounts: []string{account}},
			},
			Grants: []resetcoord.Grant{{Grant: grant, ExpiresAt: expiry.Unix()}},
		})
	}
	standaloneInput := aggregate.ResetScheduleInput{Now: now, Accounts: local, AdaptivePace: true,
		Workloads: aggregate.ObservedResetWorkloads(local)}
	standalone := aggregate.RecommendResetSchedule(standaloneInput)
	request, sample, err := sharedPlanningDecision(state, ids, local, now)
	decision, actions := request.Decision, request.Actions
	if err != nil {
		t.Fatal(err)
	}
	history := aggregate.ResetHistory{DemandFactors: []float64{0, 0.5, 1, 1, 2, 4}}
	localAlt, ok := aggregate.ShadowResetPlan(standaloneInput, standalone, history)
	sharedAlt, sharedOK := aggregate.ShadowResetPlan(sample.input, sample.ResetSchedule, history)
	if !ok || !sharedOK || !reflect.DeepEqual(localAlt.Items, sharedAlt.Items) || !reflect.DeepEqual(localAlt.Objective, sharedAlt.Objective) {
		t.Fatalf("shadow projections diverged: %v %+v vs %v %+v", ok, localAlt.Items, sharedOK, sharedAlt.Items)
	}
	expected, err := ids.EncodeDecision(standalone.WeeklyPlan)
	if err != nil || !bytes.Equal(expected, decision) {
		t.Fatalf("opaque IDs changed planner ordering: expected %s, got %s, %v", expected, decision, err)
	}
	state.Plan = &resetcoord.Plan{Revision: 11, Device: "mac", PublishRequest: resetcoord.PublishRequest{
		PolicyRevision: 7, ExpiresAt: now.Add(time.Minute).Unix(), Decision: decision, Actions: actions,
	}}
	shared, err := decodeSharedProjection(state, ids, local, codex.ResetAutomationState{}, now)
	if err != nil || shared.plan == nil || shared.plan.ScopeInputs == nil {
		t.Fatalf("single-device projection discarded strict pool inputs: %+v, %v", shared.plan, err)
	}
	if !reflect.DeepEqual(standalone.WeeklyPlan.ScopeInputs, shared.plan.ScopeInputs) {
		t.Fatalf("single-device projection changed private scope: standalone=%+v shared=%+v", standalone.WeeklyPlan.ScopeInputs, shared.plan.ScopeInputs)
	}

	t.Run("two devices retain the published pool inputs", func(t *testing.T) {
		multi := state
		multi.Devices = []resetcoord.Device{{ID: "mac"}, {ID: "pc"}}
		multi.Plan = nil
		multi.Policy.Pins = []resetcoord.Pin{{GrantRef: resetcoord.GrantRef{Account: personA, Grant: state.Observations[0].Grants[0].Grant}, At: now.Add(2 * time.Hour).Unix()}}
		request, _, err := sharedPlanningDecision(multi, ids, local, now)
		if err != nil {
			t.Fatal(err)
		}
		request.PolicyRevision, request.ExpiresAt = multi.Policy.Revision, now.Add(time.Minute).Unix()
		multi.Plan = &resetcoord.Plan{Revision: 12, Device: "mac", PublishRequest: request}
		view, err := decodeSharedProjection(multi, ids, local, codex.ResetAutomationState{}, now)
		if err != nil || view.plan == nil || view.plan.ScopeInputs == nil {
			t.Fatalf("two-device projection discarded pool inputs: %v", err)
		}
		scope := view.plan.ScopeInputs
		if len(scope.Accounts) != 2 || scope.Accounts[0].Key != "b" || scope.Accounts[1].Key != "a" {
			t.Fatalf("replay did not preserve shared order with local account keys: %+v", scope.Accounts)
		}
		if len(scope.Workloads) != 2 || len(scope.Actions) == 0 {
			t.Fatalf("replay lost pool demand or credit timing: %+v", scope)
		}
		for _, action := range scope.Actions {
			if (action.AccountKey != "a" && action.AccountKey != "b") || action.CreditID != "credit" {
				t.Fatalf("scope contains a non-local action: %+v", action)
			}
		}
		pool, _ := aggregate.Compute([]quota.Result{{
			AccountKey: "a", Status: quota.StatusOK, Plan: "pro", RateLimitTier: "codex_pro_20x",
			Windows:      map[quota.WindowName]quota.Window{quota.Window7Day: {RemainingPct: 10, ResetAtUnix: refill.Unix()}},
			BankedResets: &quota.BankedResetForecast{WeeklyPlan: view.plan, SharedWeeklyPlan: true},
		}}, now.Unix(), "codex", nil)
		poolDecision := pool[quota.Window7Day].WeeklyPlan
		if poolDecision == nil || poolDecision.LimitedScope || poolDecision.Advice == "" ||
			!poolDecision.PinnedCreditAt.Equal(now.Add(2*time.Hour)) {
			t.Fatalf("known pool did not retain scoped pace and credit timing: %+v", poolDecision)
		}
		// A same-generation heartbeat refreshes observation timestamps
		// while the previous decision is still current.
		multi.Observations = slices.Clone(multi.Observations)
		later := now.Add(20 * time.Second)
		for i := range multi.Observations {
			multi.Observations[i].ObservedAt = later.Unix()
		}
		view, err = decodeSharedProjection(multi, ids, local, codex.ResetAutomationState{}, later)
		if err != nil || view.plan == nil || view.plan.ScopeInputs == nil {
			t.Fatalf("same-generation heartbeat hid pool inputs: %v", err)
		}
		// A mirror may replay only the published actions.
		multi.Plan.Actions = nil
		view, err = decodeSharedProjection(multi, ids, local, codex.ResetAutomationState{}, now)
		if err != nil || view.plan == nil || view.plan.ScopeInputs != nil {
			t.Fatalf("projection accepted a replay with unpublished actions: %v", err)
		}
	})

	t.Run("expired publication still revalidates reserve order", func(t *testing.T) {
		policy := quota.ReservePolicy{AccountKey: "a", Window: quota.Window7Day, Percent: 5}
		window := state.Observations[0].Windows["7d"]
		window.ReservePct = policy.Percent
		state.Observations[0].Windows["7d"] = window
		state.Plan.ExpiresAt = now.Add(-time.Second).Unix()
		state.Plan.Actions = []resetcoord.Action{{
			GrantRef: resetcoord.GrantRef{Account: personB, Grant: state.Observations[1].Grants[0].Grant},
			At:       now.Add(time.Minute).Unix(), ExpiresAt: expiry.Unix(), ResetAt: refill.Unix(),
		}}
		constrained := recommendResetReserve(aggregate.ResetScheduleInput{
			Now: now, Accounts: local, AdaptivePace: true, Workloads: aggregate.ObservedResetWorkloads(local),
			Constraints: &aggregate.ResetScheduleConstraints{
				NextAccountKey: "b", AllowedCredits: []aggregate.ResetScheduleCreditRef{
					{AccountKey: "a", CreditID: "credit"}, {AccountKey: "b", CreditID: "credit"},
				},
			},
		}, policy)
		expected, err := ids.EncodeDecision(constrained.WeeklyPlan)
		if err != nil {
			t.Fatal(err)
		}
		request, _, err := sharedPlanningDecision(state, ids, local, now)
		if err != nil || request.ReserveNextAccount != personB || !bytes.Equal(request.Decision, expected) {
			t.Fatalf("revalidated reserve order diverged from standalone: wanted %s, got %s (%s), %v", expected, request.Decision, request.ReserveNextAccount, err)
		}
		request.PolicyRevision, request.ExpiresAt = state.Policy.Revision, now.Add(time.Minute).Unix()
		state.Plan = &resetcoord.Plan{Revision: 12, Device: "mac", PublishRequest: request}
		view, err := decodeSharedProjection(state, ids, local, codex.ResetAutomationState{}, now)
		if err != nil || view.plan == nil || !reflect.DeepEqual(constrained.WeeklyPlan.ScopeInputs, view.plan.ScopeInputs) {
			t.Fatalf("mirror did not recover reserve phase private inputs: %+v, %v", view, err)
		}
		state.Observations[1].Grants = nil
		if result, _, err := sharedPlanningDecision(state, ids, local, now); err != nil || result.ReserveNextAccount != "" {
			t.Fatalf("stale reserve order survived removal of the matching grant: %+v, %v", result, err)
		}
	})
}

type remoteObservationPlanner struct {
	state   resetcoord.State
	publish []resetcoord.PublishRequest
	observe func(resetcoord.ObserveRequest) resetcoord.State
}

func (p *remoteObservationPlanner) Read(_ context.Context, _ string) (resetcoord.Snapshot, error) {
	return resetcoord.Snapshot{State: p.state}, nil
}

func (p *remoteObservationPlanner) Observe(_ context.Context, request resetcoord.ObserveRequest) (resetcoord.State, error) {
	if p.observe != nil {
		return p.observe(request), nil
	}
	return resetcoord.State{}, errors.New("unexpected local observation")
}

func (*remoteObservationPlanner) Lease(context.Context) (resetcoord.State, error) {
	return resetcoord.State{}, errors.New("unexpected lease renewal")
}

func (p *remoteObservationPlanner) Publish(_ context.Context, plan resetcoord.PublishRequest) (resetcoord.State, error) {
	p.publish = append(p.publish, plan)
	p.state.Plan = &resetcoord.Plan{Revision: p.state.Plan.Revision + 1, Device: p.state.Device, PublishRequest: plan,
		Balances: map[string]float64{p.state.Observations[0].Account: p.state.Observations[0].Remaining}}
	return p.state, nil
}

func (*remoteObservationPlanner) Complete(context.Context, resetcoord.CompleteRequest) (resetcoord.Claim, error) {
	return resetcoord.Claim{}, errors.New("unexpected claim completion")
}

func TestSharedRefreshBlocksDifferentLocalRoster(t *testing.T) {
	now := time.Unix(16000, 0).UTC()
	secret := bytes.Repeat([]byte{6}, 32)
	accounts := []codex.LogicalAccount{
		{Key: "local", Identity: codex.AccountIdentity{AccountID: "workspace", UserID: "user"}},
		{Key: "extra", Identity: codex.AccountIdentity{AccountID: "private", UserID: "user"}},
	}
	ids, err := resetcoord.NewIdentityMap(secret, accounts)
	if err != nil {
		t.Fatal(err)
	}
	key, _ := ids.Account("local")
	state := resetcoord.State{Accounts: []string{key}, Device: "mac", Policy: resetcoord.Policy{Enabled: true},
		Lease: &resetcoord.Lease{Device: "pc", Term: 1, ExpiresAt: now.Add(time.Minute).Unix()}}
	var sent []resetcoord.ObserveRequest
	client := &remoteObservationPlanner{state: state, observe: func(req resetcoord.ObserveRequest) resetcoord.State {
		sent = append(sent, req)
		return state
	}}
	dir, fsys := resetAutomationTestDir(t)
	store := codex.NewResetAutomationStore(fsys, filepath.Join(dir, "state", "shared.json"))
	planner := CodexSharedPlanning{View: store, client: client, lastObserve: now,
		resolve: func(context.Context) (*resetcoord.IdentityMap, error) { return ids, nil }}
	app := CodexResetApp{Schedule: store, Clock: resetTestClock{now: now}}
	if err := planner.Refresh(t.Context(), &app, false); err == nil {
		t.Fatal("extra local account was ignored by shared planning")
	}
	if len(sent) != 1 || sent[0].RosterStatus != "mismatch" || len(sent[0].Accounts) != 0 {
		t.Fatalf("roster mismatch should be reported without exporting local accounts: %+v", sent)
	}
	mirror, err := store.Load()
	if err != nil || mirror.PlanValid || mirror.PlanError != "account_roster_mismatch" ||
		mirror.SharedPlan == nil || mirror.SharedPlan.At(now).State != "roster_mismatch" {
		t.Fatalf("shared mirror did not explain the block: %+v, %v", mirror, err)
	}
}

func TestSharedRefreshAttestsOnlyACompleteReducedRoster(t *testing.T) {
	now := time.Unix(16000, 0).UTC()
	secret := bytes.Repeat([]byte{6}, 32)
	kept := codex.LogicalAccount{Key: "local", Identity: codex.AccountIdentity{AccountID: "workspace", UserID: "user"}}
	removed := codex.LogicalAccount{Key: "removed", Identity: codex.AccountIdentity{AccountID: "previous", UserID: "user"}}
	full, err := resetcoord.NewIdentityMap(secret, []codex.LogicalAccount{kept, removed})
	if err != nil {
		t.Fatal(err)
	}
	local, _ := full.Account(kept.Key)
	old, _ := full.Account(removed.Key)
	for _, tc := range []struct {
		name     string
		accounts []codex.LogicalAccount
		want     []string
	}{
		{"verified subset", []codex.LogicalAccount{kept}, []string{local}},
		{"unknown physical identity", []codex.LogicalAccount{kept, {Key: "unverified"}}, nil},
		{"empty inventory", nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := resetcoord.State{Accounts: []string{local, old}, Device: "mac", RosterMismatch: true,
				Devices: []resetcoord.Device{{ID: "mac", RosterMismatch: true, Accounts: []string{local, old}}}}
			var sent []resetcoord.ObserveRequest
			client := &remoteObservationPlanner{state: state, observe: func(req resetcoord.ObserveRequest) resetcoord.State {
				sent = append(sent, req)
				return state
			}}
			dir, fsys := resetAutomationTestDir(t)
			store := codex.NewResetAutomationStore(fsys, filepath.Join(dir, "state", "shared.json"))
			planner := CodexSharedPlanning{View: store, client: client, resolve: func(context.Context) (*resetcoord.IdentityMap, error) {
				return resetcoord.NewIdentityMap(secret, tc.accounts)
			}}
			app := CodexResetApp{Schedule: store, Clock: resetTestClock{now: now}}
			for _, elapsed := range []time.Duration{0, time.Second, sharedObserveInterval} {
				app.Clock = resetTestClock{now: now.Add(elapsed)}
				if err := planner.Refresh(t.Context(), &app, false); !errors.Is(err, errSharedRosterMismatch) {
					t.Fatalf("mismatched roster must block planning: %v", err)
				}
			}
			if len(sent) != 2 || !slices.Equal(sent[0].RosterAccounts, tc.want) || !slices.Equal(sent[1].RosterAccounts, tc.want) ||
				sent[0].RosterStatus != "mismatch" || len(sent[0].Accounts) != 0 || sent[0].Sequence >= sent[1].Sequence {
				t.Fatalf("wrong roster attestations: %+v", sent)
			}
		})
	}
}

func TestSharedOwnerImmediatelyPublishesMaterialFollowerObservation(t *testing.T) {
	now := time.Unix(16000, 0).UTC()
	refill := now.Add(2 * time.Hour)
	forecastEnd := now.Add(10 * time.Second)
	forecastRate := 0.01
	ids, err := resetcoord.NewIdentityMap(bytes.Repeat([]byte{6}, 32), []codex.LogicalAccount{{
		Key: "account", Identity: codex.AccountIdentity{AccountID: "workspace", UserID: "user"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	key, _ := ids.Account("account")
	last, err := resetcoord.EncodeCanonicalDecision(&quota.WeeklyPlan{
		AsOf: now.Add(-time.Second), Until: refill, Accounts: []string{key}, ResetAt: map[string]time.Time{key: refill},
	})
	if err != nil {
		t.Fatal(err)
	}
	fake := &remoteObservationPlanner{state: resetcoord.State{
		Device: "mac", Accounts: []string{key}, Policy: resetcoord.Policy{Revision: 4},
		ObservationGeneration: 9, Lease: &resetcoord.Lease{Device: "mac", Term: 2, ExpiresAt: now.Add(40 * time.Second).Unix()},
		Observations: []resetcoord.Observation{{Account: key, ObservedAt: now.Unix(), ResetAt: refill.Unix(), Remaining: 8,
			Windows: map[string]resetcoord.ObservedWindow{"7d": {Remaining: 8, ResetAt: refill.Unix(),
				BurnPctPerSecond: 0.001, RateSource: "observed", ForecastRatePctPerSecond: &forecastRate, ForecastUntil: forecastEnd.Unix()}}}},
		Plan: &resetcoord.Plan{Revision: 22, Device: "mac", PublishRequest: resetcoord.PublishRequest{
			Term: 2, PolicyRevision: 4, ObservationGeneration: 8, ExpiresAt: now.Add(20 * time.Second).Unix(), Decision: last,
		}},
	}}
	dir, fsys := resetAutomationTestDir(t)
	store := codex.NewResetAutomationStore(fsys, filepath.Join(dir, "state", "shared.json"))
	planner := CodexSharedPlanning{View: store, client: fake, lastObserve: now,
		resolve: func(context.Context) (*resetcoord.IdentityMap, error) { return ids, nil }}
	app := CodexResetApp{Schedule: store, Clock: resetTestClock{now: now}}
	if err := planner.Refresh(t.Context(), &app, false); err != nil {
		t.Fatal(err)
	}
	if len(fake.publish) != 1 || fake.publish[0].ObservationGeneration != 9 {
		t.Fatalf("planner ignored remote observation until its next local poll: %+v", fake.publish)
	}
	if fake.publish[0].ExpiresAt != forecastEnd.Unix() {
		t.Fatalf("planner changed advice after the measured workload ended: expiry %d, boundary %d", fake.publish[0].ExpiresAt, forecastEnd.Unix())
	}
	state, err := store.Load()
	if err != nil || state.SharedPlan == nil || state.SharedPlan.Revision != 23 ||
		state.WeeklyPlan == nil || state.WeeklyPlan.Expected["account"][0].Remaining != 8 {
		t.Fatalf("mirror missed newest committed plan: %+v %v", state, err)
	}
}
