package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	codex "github.com/jacobcxdev/cq/internal/provider/codex"
	"github.com/jacobcxdev/cq/internal/quota"
)

func TestBuildCodexFrozenDispatchPlanMaterialisesPolicyChoices(t *testing.T) {
	t.Parallel()

	now := time.Unix(1_700_000_000, 0)
	affinity := frozenDispatchTestLogicalAccount("account-affinity",
		frozenDispatchCandidate("account-affinity", "candidate-managed", "revision-managed", codex.SourceManaged, true, now.Add(time.Hour)),
		frozenDispatchCandidate("account-affinity", "candidate-accepted", "revision-accepted", codex.SourceSystem, false, now.Add(2*time.Hour)),
	)
	defaultAccount := frozenDispatchTestLogicalAccount("account-default",
		frozenDispatchCandidate("account-default", "candidate-external", "revision-external", codex.SourceExternal, false, time.Time{}),
	)
	plan, err := BuildCodexFrozenDispatchPlan(context.Background(), CodexFrozenDispatchInput{
		Inventory: codex.Inventory{Accounts: []codex.LogicalAccount{defaultAccount, affinity}},
		Requirements: CodexRouteRequirements{
			RequestedModel: "gpt-5",
		},
		AffinityAccountKey: "account-affinity",
		DefaultAccountKey:  "account-default",
		AcceptedRevision:   "revision-accepted",
		Now:                now,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := plan.Status(); got != CodexRoutePlanReady {
		t.Fatalf("status = %q, want %q", got, CodexRoutePlanReady)
	}
	if err := plan.TerminalError(); err != nil {
		t.Fatalf("terminal error = %v, want nil", err)
	}
	accounts := plan.Accounts()
	if len(accounts) != 2 {
		t.Fatalf("account plans = %d, want 2", len(accounts))
	}
	if accounts[0].IsDefault() || !accounts[1].IsDefault() {
		t.Fatalf("default labels = %t/%t, want false/true", accounts[0].IsDefault(), accounts[1].IsDefault())
	}
	for index, wantKey := range []codex.AccountKey{"account-affinity", "account-default"} {
		choice := accounts[index].Choice()
		if choice.AccountKey != wantKey || choice.RequestedModel != "gpt-5" || choice.EffectiveModel != "gpt-5" ||
			!reflect.DeepEqual(choice.RequiredBuckets, []CapacityBucket{CapacityBucketBase}) {
			t.Fatalf("choice[%d] = %+v", index, choice)
		}
	}
	attempts := accounts[0].Attempts()
	if len(attempts) != 2 || attempts[0].Candidate.CandidateID != "candidate-accepted" || attempts[0].Ordinal != 1 ||
		attempts[1].Candidate.CandidateID != "candidate-managed" || attempts[1].Ordinal != 2 {
		t.Fatalf("affinity attempts = %+v, want accepted then managed", attempts)
	}
	if attempts[0].Identity.Email != "" || attempts[0].Identity.AccountID == "" || attempts[0].Identity.UserID == "" {
		t.Fatalf("attempt strong identity projection = %+v", attempts[0].Identity)
	}
	refresh, ok := accounts[0].RefreshAttempt()
	if !ok || refresh.Candidate.CandidateID != "candidate-managed" || refresh.Ordinal != 2 {
		t.Fatalf("refresh attempt = %+v, %t, want managed ordinal 2", refresh, ok)
	}
	if _, ok := accounts[1].RefreshAttempt(); ok {
		t.Fatal("external-only account exposed a refresh attempt")
	}
}

func TestBuildCodexFrozenDispatchPlanUsesProvisionalCounts(t *testing.T) {
	t.Parallel()

	plan, err := BuildCodexFrozenDispatchPlan(context.Background(), CodexFrozenDispatchInput{
		Inventory: codex.Inventory{Accounts: []codex.LogicalAccount{
			frozenDispatchTestLogicalAccount("account-a",
				frozenDispatchCandidate("account-a", "candidate-a", "revision-a", codex.SourceManaged, false, time.Time{})),
			frozenDispatchTestLogicalAccount("account-z",
				frozenDispatchCandidate("account-z", "candidate-z", "revision-z", codex.SourceManaged, false, time.Time{})),
		}},
		Requirements:      CodexRouteRequirements{RequestedModel: "gpt-5"},
		Provisional:       map[codex.AccountKey]int{"account-a": 1, "account-z": 0},
		DefaultAccountKey: "account-a",
		Now:               time.Unix(1_700_000_000, 0),
	})
	if err != nil {
		t.Fatal(err)
	}
	accounts := plan.Accounts()
	if len(accounts) != 2 || accounts[0].Choice().AccountKey != "account-z" || accounts[1].Choice().AccountKey != "account-a" {
		t.Fatalf("account order = %+v, want lower provisional load first", accounts)
	}
}

func TestBuildCodexFrozenDispatchPlanRoutesAroundTemporaryOverload(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_700_000_000, 0)
	for _, test := range []struct {
		name        string
		bound       codex.AccountKey
		remaining   int
		elapsed     time.Duration
		keepRoute   bool
		otherModel  bool
		bothCooling bool
		want        codex.AccountKey
	}{
		{name: "portable turn uses account-wide overload advice", remaining: 50, want: "second"},
		{name: "account-owned continuation", bound: "first", remaining: 50, want: "first"},
		{name: "unconfirmed alternative quota", remaining: -1, want: "first"},
		{name: "alternative has no quota", remaining: 0, want: "first"},
		{name: "continuation without a portable request", keepRoute: true, remaining: 50, want: "first"},
		{name: "other model in the same lane", otherModel: true, remaining: 50, want: "first"},
		{name: "overload deadline elapsed", elapsed: 5 * time.Minute, remaining: 50, want: "first"},
		{name: "both accounts advised a delay", bothCooling: true, remaining: 50, want: "first"},
	} {
		t.Run(test.name, func(t *testing.T) {
			capacity := NewCodexCapacityLedger(func() time.Time { return now }, time.Hour)
			frozenDispatchObserveCapacity(t, capacity, "first", CapacityBucketBase, 45, now)
			if test.remaining >= 0 {
				frozenDispatchObserveCapacity(t, capacity, "second", CapacityBucketBase, test.remaining, now)
			}
			deadline := now.Add(5 * time.Minute)
			capacity.observeRouteOverload(RouteChoice{AccountKey: "first", EffectiveModel: "gpt-6.2-sol"}, deadline)
			if test.bothCooling {
				capacity.observeRouteOverload(RouteChoice{AccountKey: "second", EffectiveModel: "gpt-6.2-sol"}, deadline)
			}
			model := "gpt-6.2-sol"
			if test.otherModel {
				model = "gpt-6.2-astra"
			}
			inventory := codex.Inventory{Accounts: []codex.LogicalAccount{
				frozenDispatchTestLogicalAccount("first", frozenDispatchCandidate("first", "credential", "revision", codex.SourceManaged, true, now.Add(time.Hour))),
				frozenDispatchTestLogicalAccount("second", frozenDispatchCandidate("second", "credential", "revision", codex.SourceManaged, true, now.Add(time.Hour))),
			}}
			plan, err := BuildCodexFrozenDispatchPlan(t.Context(), CodexFrozenDispatchInput{
				Inventory: inventory, Capacity: capacity, Requirements: CodexRouteRequirements{RequestedModel: model},
				AffinityAccountKey: "first", AffinityEffectiveModel: model, DefaultAccountKey: "first",
				BoundAccountKey: test.bound, avoidOverloadedRoutes: !test.keepRoute, Now: now.Add(test.elapsed),
			})
			if err != nil || len(plan.Accounts()) == 0 || plan.Accounts()[0].Choice().AccountKey != test.want {
				t.Fatalf("planned accounts = %+v, error = %v, want %s first", plan.Accounts(), err, test.want)
			}
		})
	}
}

func TestBuildCodexFrozenDispatchPlanProbesRecoveredQuotaDuringOverload(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_700_000_000, 0)
	for _, test := range []struct {
		name                                                                               string
		currentOverload, recoveredOverload, normalAlternative, confirmedRecovery, portable bool
		spark, confirmedSpark, allPreviouslyExhausted                                      bool
		want                                                                               codex.AccountKey
	}{
		{name: "probes recovered quota despite an unknown ordinary alternative", currentOverload: true, confirmedRecovery: true, portable: true, want: "recovered"},
		{name: "keeps an ordinary alternative with confirmed quota", currentOverload: true, normalAlternative: true, confirmedRecovery: true, portable: true, want: "alternate"},
		{name: "keeps route for unconfirmed recovery", currentOverload: true, portable: true, want: "current"},
		{name: "keeps route when the recovery account is overloaded", currentOverload: true, recoveredOverload: true, confirmedRecovery: true, portable: true, want: "current"},
		{name: "keeps route without overload", confirmedRecovery: true, portable: true, want: "current"},
		{name: "keeps the account that owns a continuation", currentOverload: true, confirmedRecovery: true, want: "current"},
		{name: "shared quota does not confirm Spark quota", currentOverload: true, confirmedRecovery: true, portable: true, spark: true, want: "current"},
		{name: "exact Spark quota permits recovery", currentOverload: true, confirmedRecovery: true, portable: true, spark: true, confirmedSpark: true, want: "recovered"},
		{name: "avoids an overloaded probe when all accounts have old quota marks", currentOverload: true, confirmedRecovery: true, portable: true, allPreviouslyExhausted: true, want: "recovered"},
	} {
		t.Run(test.name, func(t *testing.T) {
			model := "gpt-6.2-sol"
			if test.spark {
				model = codexSparkModel
			}
			capacity := NewCodexCapacityLedger(func() time.Time { return now }, time.Hour)
			frozenDispatchObserveCapacity(t, capacity, "current", CapacityBucketBase, 57, now)
			if test.spark {
				frozenDispatchObserveCapacity(t, capacity, "current", CapacityBucketForModel(model), 57, now)
			}
			if test.confirmedRecovery {
				frozenDispatchObserveCapacity(t, capacity, "recovered", CapacityBucketBase, 61, now)
			}
			if test.confirmedSpark {
				frozenDispatchObserveCapacity(t, capacity, "recovered", CapacityBucketForModel(model), 61, now)
			}
			if test.normalAlternative {
				frozenDispatchObserveCapacity(t, capacity, "alternate", CapacityBucketBase, 35, now)
			}
			if test.currentOverload {
				capacity.observeRouteOverload(RouteChoice{AccountKey: "current", EffectiveModel: model}, now.Add(time.Minute))
			}
			if test.recoveredOverload {
				capacity.observeRouteOverload(RouteChoice{AccountKey: "recovered", EffectiveModel: model}, now.Add(time.Minute))
			}
			inventory := codex.Inventory{}
			for _, key := range []codex.AccountKey{"current", "alternate", "recovered"} {
				candidate := frozenDispatchCandidate(key, "credential", "revision", codex.SourceManaged, true, now.Add(time.Hour))
				inventory.Accounts = append(inventory.Accounts, frozenDispatchTestLogicalAccount(key, candidate))
			}
			input := CodexFrozenDispatchInput{
				Inventory: inventory, Capacity: capacity, Requirements: CodexRouteRequirements{RequestedModel: model},
				AffinityAccountKey: "current", AffinityEffectiveModel: model, DefaultAccountKey: "current",
				UnavailableAccountKeys: []codex.AccountKey{"recovered"}, ProbeUnavailableAccountKeys: []codex.AccountKey{"recovered"},
				ProbeUnavailableWhenAll: true, avoidOverloadedRoutes: test.portable, Now: now,
			}
			if !test.portable {
				input.BoundAccountKey = "current"
			}
			if test.allPreviouslyExhausted {
				input.UnavailableAccountKeys = []codex.AccountKey{"current", "alternate", "recovered"}
				input.ProbeUnavailableAccountKeys = input.UnavailableAccountKeys
			}
			plan, err := BuildCodexFrozenDispatchPlan(t.Context(), input)
			accounts := plan.Accounts()
			if err != nil || len(accounts) == 0 || accounts[0].Choice().AccountKey != test.want {
				t.Fatalf("accounts = %+v, error = %v, want %s first", accounts, err, test.want)
			}
			wantProbe := test.want == "recovered"
			if plan.quotaProbe != wantProbe || (wantProbe && len(accounts) != 1) {
				t.Fatalf("quota probe = %t, accounts = %+v, want probe = %t", plan.quotaProbe, accounts, wantProbe)
			}
		})
	}
}

func TestBuildCodexFrozenDispatchPlanPreservesSystemAccount(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name               string
		ordinaryValue      PoolValue
		systemValue        PoolValue
		ordinaryRemaining  int
		ordinaryUnroutable bool
		systemAffinity     bool
		boundSystem        bool
		recoveryProbe      bool
		want               []codex.AccountKey
	}{
		{name: "unpooled", ordinaryRemaining: 1, want: []codex.AccountKey{"ordinary", "system"}},
		{name: "same pool", ordinaryValue: 10, systemValue: 10, ordinaryRemaining: 1, want: []codex.AccountKey{"ordinary", "system"}},
		{name: "maximum pool value", ordinaryValue: ^PoolValue(0), ordinaryRemaining: 1, want: []codex.AccountKey{"ordinary", "system"}},
		{name: "system affinity", ordinaryRemaining: 1, systemAffinity: true, want: []codex.AccountKey{"ordinary", "system"}},
		{name: "unknown ordinary capacity yields to positive system", ordinaryRemaining: -1, want: []codex.AccountKey{"system", "ordinary"}},
		{name: "ordinary exhausted", ordinaryRemaining: 0, want: []codex.AccountKey{"system"}},
		{name: "ordinary unroutable", ordinaryRemaining: 1, ordinaryUnroutable: true, want: []codex.AccountKey{"system"}},
		{name: "hard continuation", ordinaryRemaining: 1, boundSystem: true, want: []codex.AccountKey{"system"}},
		{name: "recovery probe", ordinaryRemaining: 1, recoveryProbe: true, want: []codex.AccountKey{"ordinary"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			now := time.Unix(1_700_000_000, 0)
			capacity := NewCodexCapacityLedger(func() time.Time { return now }, time.Hour)
			frozenDispatchObserveCapacity(t, capacity, "system", CapacityBucketBase, 99, now)
			if test.ordinaryRemaining >= 0 {
				frozenDispatchObserveCapacity(t, capacity, "ordinary", CapacityBucketBase, test.ordinaryRemaining, now)
			}
			ordinary := frozenDispatchTestLogicalAccount("ordinary",
				frozenDispatchCandidate("ordinary", "candidate-ordinary", "revision-ordinary", codex.SourceManaged, true, now.Add(time.Hour)))
			ordinary.Routable = !test.ordinaryUnroutable
			// An external credential for the same logical system account must
			// retain system-account preservation too.
			system := frozenDispatchTestLogicalAccount("system",
				frozenDispatchCandidate("system", "candidate-system", "revision-system", codex.SourceExternal, false, now.Add(time.Hour)))
			system.Active = true
			input := CodexFrozenDispatchInput{
				Inventory: codex.Inventory{Accounts: []codex.LogicalAccount{system, ordinary}},
				Capacity:  capacity,
				Requirements: CodexRouteRequirements{
					RequestedModel: "gpt-5",
				},
				AccountValues: map[codex.AccountKey]PoolValue{
					"ordinary": test.ordinaryValue, "system": test.systemValue,
				},
				DefaultAccountKey: "system",
				Now:               now,
			}
			if test.systemAffinity {
				input.AffinityAccountKey = "system"
			}
			if test.boundSystem {
				input.BoundAccountKey = "system"
			}
			if test.recoveryProbe {
				input.UnavailableAccountKeys = []codex.AccountKey{"system", "ordinary"}
				input.ProbeUnavailableAccountKeys = input.UnavailableAccountKeys
				input.ProbeUnavailableWhenAll = true
			}
			plan, err := BuildCodexFrozenDispatchPlan(context.Background(), input)
			if err != nil {
				t.Fatal(err)
			}
			var got []codex.AccountKey
			for _, account := range plan.Accounts() {
				got = append(got, account.Choice().AccountKey)
			}
			if !reflect.DeepEqual(got, test.want) {
				t.Fatalf("account order = %v, want %v", got, test.want)
			}
		})
	}
}

func TestBuildCodexFrozenDispatchPlanPrefersIncludedQuota(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name            string
		includedValue   PoolValue
		creditAffinity  bool
		includedSystem  bool
		includedZero    bool
		boundCredit     bool
		zeroOnly        bool
		unknownIncluded bool
		want            []codex.AccountKey
	}{
		{name: "included quota before lower value credit account", includedValue: 10, want: []codex.AccountKey{"included", "credit"}},
		{name: "included quota before soft credit affinity", creditAffinity: true, want: []codex.AccountKey{"included", "credit"}},
		{name: "system included quota before secondary credit spend", includedSystem: true, want: []codex.AccountKey{"included", "credit"}},
		{name: "all included quota depleted preserves system last", includedSystem: true, includedZero: true, want: []codex.AccountKey{"credit", "included"}},
		{name: "hard credit continuation stays bound", boundCredit: true, want: []codex.AccountKey{"credit"}},
		{name: "authenticated zero without earlier allowance stays fallback", includedValue: 10, zeroOnly: true, want: []codex.AccountKey{"included", "credit"}},
		{name: "unknown included quota follows positive capacity", includedValue: 10, unknownIncluded: true, want: []codex.AccountKey{"included", "credit"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			now := time.Unix(1_800_000_000, 0)
			ledger := NewCodexCapacityLedger(func() time.Time { return now }, time.Hour)
			included := frozenDispatchTestLogicalAccount("included",
				frozenDispatchCandidate("included", "candidate-included", "revision", codex.SourceManaged, false, now.Add(time.Hour)))
			included.Active = test.includedSystem
			credit := frozenDispatchTestLogicalAccount("credit",
				frozenDispatchCandidate("credit", "candidate-credit", "revision", codex.SourceManaged, false, now.Add(time.Hour)))
			ledger.ObserveLivePositiveQuotaSnapshot(ledger.NewObservationStream(), included.Key, resetTestSnapshot(now, quota.Window7Day, 75))
			if !test.unknownIncluded && !test.zeroOnly {
				ledger.ObserveLivePositiveQuotaSnapshot(ledger.NewObservationStream(), credit.Key, resetTestSnapshot(now, quota.Window7Day, 90))
			}
			now = now.Add(time.Second)
			if !test.unknownIncluded {
				ledger.ObserveLivePositiveQuotaSnapshot(ledger.NewObservationStream(), credit.Key, resetTestSnapshot(now, quota.Window7Day, 0))
			}
			if test.includedZero {
				ledger.ObserveLivePositiveQuotaSnapshot(ledger.NewObservationStream(), included.Key, resetTestSnapshot(now, quota.Window7Day, 0))
			}
			input := CodexFrozenDispatchInput{
				Inventory:         codex.Inventory{Accounts: []codex.LogicalAccount{credit, included}},
				Capacity:          ledger,
				Requirements:      CodexRouteRequirements{RequestedModel: "gpt-5"},
				AccountValues:     map[codex.AccountKey]PoolValue{included.Key: test.includedValue},
				DefaultAccountKey: included.Key,
				Now:               now,
			}
			if test.creditAffinity {
				input.AffinityAccountKey = credit.Key
			}
			if test.boundCredit {
				input.BoundAccountKey = credit.Key
			}
			plan, err := BuildCodexFrozenDispatchPlan(context.Background(), input)
			if err != nil {
				t.Fatal(err)
			}
			var got []codex.AccountKey
			for _, account := range plan.Accounts() {
				got = append(got, account.Choice().AccountKey)
			}
			if !reflect.DeepEqual(got, test.want) {
				t.Fatalf("account order = %v, want %v", got, test.want)
			}
			if view := ledger.Capacity(credit.Key, CapacityBucketBase); !test.unknownIncluded && !test.zeroOnly && view.State != CapacityPositive {
				t.Fatalf("credit fallback capacity changed: %+v", view)
			}
		})
	}
}

func TestBuildCodexFrozenDispatchPlanPreservationFollowsSystemAccount(t *testing.T) {
	t.Parallel()

	for _, systemKey := range []codex.AccountKey{"account-a", "account-b"} {
		t.Run(string(systemKey), func(t *testing.T) {
			now := time.Unix(1_700_000_000, 0)
			input := CodexFrozenDispatchInput{
				Requirements: CodexRouteRequirements{RequestedModel: "gpt-5"},
				Now:          now,
			}
			for _, key := range []codex.AccountKey{"account-a", "account-b"} {
				account := frozenDispatchTestLogicalAccount(key,
					frozenDispatchCandidate(key, "candidate", "revision", codex.SourceManaged, true, now.Add(time.Hour)))
				account.Active = key == systemKey
				input.Inventory.Accounts = append(input.Inventory.Accounts, account)
			}
			plan, err := BuildCodexFrozenDispatchPlan(context.Background(), input)
			if err != nil {
				t.Fatal(err)
			}
			accounts := plan.Accounts()
			if len(accounts) != 2 || accounts[0].Choice().AccountKey == systemKey || accounts[1].Choice().AccountKey != systemKey {
				t.Fatalf("account plans = %+v, want system account %q last", accounts, systemKey)
			}
		})
	}
}

func TestBuildCodexFrozenDispatchPlanClassifiesExhaustedCapacity(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name         string
		remaining    []int
		defaultKey   codex.AccountKey
		boundKey     codex.AccountKey
		unroutable   bool
		incompatible bool
		excluded     bool
		modelZero    bool
		wantLimit    bool
		wantAccounts int
	}{
		{name: "all exhausted", remaining: []int{0, 0}, wantLimit: true},
		{name: "default outside pool", remaining: []int{0, 0}, defaultKey: "outside", wantLimit: true},
		{name: "positive alternate", remaining: []int{0, 10}, wantAccounts: 1},
		{name: "unknown alternate", remaining: []int{0, -1}, wantAccounts: 1},
		{name: "required model bucket exhausted", remaining: []int{-1, 10}, modelZero: true, wantLimit: true},
		{name: "empty inventory"},
		{name: "credentials unavailable", remaining: []int{0, 0}, unroutable: true},
		{name: "model incompatible", remaining: []int{0, 0}, incompatible: true},
		{name: "accounts excluded", remaining: []int{0, 0}, excluded: true},
		{name: "terminal default probe", remaining: []int{0, 0}, defaultKey: "account-a", wantAccounts: 1},
		{name: "bound probe", remaining: []int{0, 0}, boundKey: "account-a", wantAccounts: 1},
		{name: "missing bound account", remaining: []int{0, 0}, boundKey: "outside"},
	} {
		t.Run(test.name, func(t *testing.T) {
			now := time.Unix(1_700_000_000, 0)
			capacity := NewCodexCapacityLedger(func() time.Time { return now }, time.Hour)
			input := CodexFrozenDispatchInput{
				Capacity: capacity, Requirements: CodexRouteRequirements{RequestedModel: "gpt-5"},
				DefaultAccountKey: test.defaultKey, BoundAccountKey: test.boundKey, Now: now,
			}
			if test.incompatible {
				input.Requirements.RequestedModel = ""
			}
			if test.modelZero {
				input.Requirements.RequiredModels = []string{codexSparkModel}
			}
			for index, remaining := range test.remaining {
				key := []codex.AccountKey{"account-a", "account-b"}[index]
				account := frozenDispatchTestLogicalAccount(key,
					frozenDispatchCandidate(key, "candidate", "revision", codex.SourceSystem, false, now.Add(time.Hour)))
				account.Routable = !test.unroutable
				input.Inventory.Accounts = append(input.Inventory.Accounts, account)
				if remaining >= 0 {
					frozenDispatchObserveCapacity(t, capacity, key, CapacityBucketBase, remaining, now)
				}
				if test.modelZero {
					frozenDispatchObserveCapacity(t, capacity, key, CapacityBucketForModel(codexSparkModel), 0, now)
				}
				if test.excluded {
					input.UnavailableAccountKeys = append(input.UnavailableAccountKeys, key)
				}
			}

			plan, err := BuildCodexFrozenDispatchPlan(context.Background(), input)
			if got := len(plan.Accounts()); got != test.wantAccounts {
				t.Fatalf("dispatch accounts = %d, want %d (error %v)", got, test.wantAccounts, err)
			}
			if test.wantAccounts > 0 && err != nil {
				t.Fatalf("available dispatch rejected: %v", err)
			}
			if err == nil && test.wantAccounts == 0 {
				err = plan.TerminalError()
				if err == nil {
					t.Fatal("empty dispatch did not report a failure")
				}
			}
			var limit *CachedUsageLimitError
			if got := errors.As(err, &limit); got != test.wantLimit {
				t.Fatalf("capacity error = %t, want %t (error %v)", got, test.wantLimit, err)
			}
		})
	}
}

func TestBuildCodexFrozenDispatchPlanExcludesDurablyUnavailableAccounts(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	plan, err := BuildCodexFrozenDispatchPlan(context.Background(), CodexFrozenDispatchInput{
		Inventory: codex.Inventory{Accounts: []codex.LogicalAccount{
			frozenDispatchTestLogicalAccount("account-a", frozenDispatchCandidate("account-a", "candidate-a", "revision-a", codex.SourceSystem, false, now.Add(time.Hour))),
			frozenDispatchTestLogicalAccount("account-b", frozenDispatchCandidate("account-b", "candidate-b", "revision-b", codex.SourceSystem, false, now.Add(time.Hour))),
		}},
		UnavailableAccountKeys: []codex.AccountKey{"account-b"},
		Requirements:           CodexRouteRequirements{RequestedModel: "gpt-5"},
		DefaultAccountKey:      "account-a",
		Now:                    now,
	})
	if err != nil {
		t.Fatal(err)
	}
	accounts := plan.Accounts()
	if len(accounts) != 1 || accounts[0].Choice().AccountKey != "account-a" {
		t.Fatalf("dispatch accounts = %#v, want only account-a", accounts)
	}
}

func TestBuildCodexFrozenDispatchPlanProbesOneUnavailableAccountOnlyWhenAllAreUnavailable(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	inventory := codex.Inventory{Accounts: []codex.LogicalAccount{
		frozenDispatchTestLogicalAccount("account-a", frozenDispatchCandidate("account-a", "candidate-a", "revision-a", codex.SourceSystem, false, now.Add(time.Hour))),
		frozenDispatchTestLogicalAccount("account-b", frozenDispatchCandidate("account-b", "candidate-b", "revision-b", codex.SourceSystem, false, now.Add(time.Hour))),
	}}
	for _, test := range []struct {
		name        string
		unavailable []codex.AccountKey
		defaultKey  codex.AccountKey
		want        codex.AccountKey
	}{
		{name: "unavailable account skipped while alternate remains", unavailable: []codex.AccountKey{"account-a"}, want: "account-b"},
		{name: "one unavailable account probed after all exhaust", unavailable: []codex.AccountKey{"account-a", "account-b"}, want: "account-a"},
		{name: "configured default is deterministic exhausted probe", unavailable: []codex.AccountKey{"account-a", "account-b"}, defaultKey: "account-b", want: "account-b"},
	} {
		t.Run(test.name, func(t *testing.T) {
			plan, err := BuildCodexFrozenDispatchPlan(context.Background(), CodexFrozenDispatchInput{
				Inventory:                   inventory,
				UnavailableAccountKeys:      test.unavailable,
				ProbeUnavailableAccountKeys: test.unavailable,
				ProbeUnavailableWhenAll:     true,
				Requirements:                CodexRouteRequirements{RequestedModel: "gpt-5"},
				DefaultAccountKey:           test.defaultKey,
				Now:                         now,
			})
			if err != nil {
				t.Fatal(err)
			}
			accounts := plan.Accounts()
			if len(accounts) != 1 || accounts[0].Choice().AccountKey != test.want {
				t.Fatalf("dispatch accounts = %#v, want only %s", accounts, test.want)
			}
		})
	}
}

func TestBuildCodexFrozenDispatchPlanProbesRecoveredUnavailableAccountBeforeExhaustedDefault(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	capacity := NewCodexCapacityLedger(func() time.Time { return now }, time.Hour)
	observe := func(account codex.AccountKey, remaining int, source CapacitySource) {
		t.Helper()
		fact := capacity.NewObservationStream().Stamp(CapacityFact{
			AccountKey: account, Bucket: CapacityBucketBase, RemainingPct: remaining,
			Source: source, ObservedAt: now, Confidence: CapacityConfidenceAuthoritative,
		})
		if !capacity.Observe(fact) {
			t.Fatalf("observe %v capacity for %s", source, account)
		}
	}
	observe("account-a", 0, CapacitySourceHardLimit)
	observe("account-b", 0, CapacitySourceHardLimit)

	input := CodexFrozenDispatchInput{
		Inventory: codex.Inventory{Accounts: []codex.LogicalAccount{
			frozenDispatchTestLogicalAccount("account-a", frozenDispatchCandidate("account-a", "candidate-a", "revision-a", codex.SourceSystem, false, now.Add(time.Hour))),
			frozenDispatchTestLogicalAccount("account-b", frozenDispatchCandidate("account-b", "candidate-b", "revision-b", codex.SourceSystem, false, now.Add(time.Hour))),
		}},
		Capacity:                    capacity,
		UnavailableAccountKeys:      []codex.AccountKey{"account-a", "account-b"},
		ProbeUnavailableAccountKeys: []codex.AccountKey{"account-a", "account-b"},
		ProbeUnavailableWhenAll:     true,
		Requirements:                CodexRouteRequirements{RequestedModel: "gpt-5"},
		DefaultAccountKey:           "account-a",
		Now:                         now,
	}
	plan, err := BuildCodexFrozenDispatchPlan(context.Background(), input)
	if err != nil {
		t.Fatal(err)
	}
	accounts := plan.Accounts()
	if len(accounts) != 1 || accounts[0].Choice().AccountKey != "account-a" {
		t.Fatalf("initial dispatch accounts = %#v, want deterministic default account-a", accounts)
	}

	// Once earlier hard-limit evidence ages out, account A is still excluded
	// with unknown capacity. Confirmed capacity must beat the configured default.
	now = now.Add(time.Hour)
	observe("account-b", 75, CapacitySourceLiveRateLimits)
	plan, err = BuildCodexFrozenDispatchPlan(context.Background(), input)
	if err != nil {
		t.Fatal(err)
	}
	accounts = plan.Accounts()
	if len(accounts) != 1 || accounts[0].Choice().AccountKey != "account-b" {
		t.Fatalf("dispatch accounts = %#v, want recovered account-b before unknown default", accounts)
	}
}

func TestBuildCodexFrozenDispatchPlanFreezesAccountValues(t *testing.T) {
	t.Parallel()

	values := map[codex.AccountKey]PoolValue{"account-a": 10, "account-z": 0}
	plan, err := BuildCodexFrozenDispatchPlan(context.Background(), CodexFrozenDispatchInput{
		Inventory: codex.Inventory{Accounts: []codex.LogicalAccount{
			frozenDispatchTestLogicalAccount("account-a", frozenDispatchCandidate("account-a", "candidate-a", "revision-a", codex.SourceManaged, false, time.Time{})),
			frozenDispatchTestLogicalAccount("account-z", frozenDispatchCandidate("account-z", "candidate-z", "revision-z", codex.SourceManaged, false, time.Time{})),
		}},
		Requirements:      CodexRouteRequirements{RequestedModel: "gpt-5"},
		AccountValues:     values,
		DefaultAccountKey: "account-a",
		Now:               time.Unix(1_700_000_000, 0),
	})
	if err != nil {
		t.Fatal(err)
	}
	values["account-z"] = 20
	accounts := plan.Accounts()
	if len(accounts) != 2 || accounts[0].Choice().AccountKey != "account-z" || accounts[0].Value() != 0 || accounts[1].Value() != 10 || plan.probe.selectedValue != 0 {
		t.Fatalf("accounts = %#v", accounts)
	}
}

func TestBuildCodexFrozenDispatchPlanRejectsNegativeProvisionalCount(t *testing.T) {
	t.Parallel()

	privateKey := codex.AccountKey("private-negative-provisional")
	plan, err := BuildCodexFrozenDispatchPlan(context.Background(), CodexFrozenDispatchInput{
		Inventory: codex.Inventory{Accounts: []codex.LogicalAccount{
			frozenDispatchTestLogicalAccount(privateKey,
				frozenDispatchCandidate(privateKey, "candidate-route", "revision-route", codex.SourceManaged, false, time.Time{})),
		}},
		Requirements: CodexRouteRequirements{RequestedModel: "gpt-5"},
		Provisional:  map[codex.AccountKey]int{privateKey: -1},
		Now:          time.Unix(1_700_000_000, 0),
	})
	var projectionErr *CodexRouteProjectionError
	if !errors.As(err, &projectionErr) || projectionErr.Code != CodexRouteProjectionInvalidProvisionalCount {
		t.Fatalf("error = %#v, want invalid-provisional projection error", err)
	}
	if strings.Contains(err.Error(), string(privateKey)) {
		t.Fatalf("error exposed provisional account key: %v", err)
	}
	if accounts := plan.Accounts(); len(accounts) != 0 {
		t.Fatalf("accounts = %+v, want none", accounts)
	}
}

func TestBuildCodexFrozenDispatchPlanUsesInjectedTimeForCandidateOrder(t *testing.T) {
	t.Parallel()

	now := time.Unix(1_700_000_000, 0)
	plan, err := BuildCodexFrozenDispatchPlan(context.Background(), CodexFrozenDispatchInput{
		Inventory: codex.Inventory{Accounts: []codex.LogicalAccount{
			frozenDispatchTestLogicalAccount("account-route",
				frozenDispatchCandidate("account-route", "candidate-a-future", "revision-future", codex.SourceManaged, false, now.Add(time.Hour)),
				frozenDispatchCandidate("account-route", "candidate-z-unknown", "revision-unknown", codex.SourceManaged, false, time.Time{}),
			),
		}},
		Requirements:      CodexRouteRequirements{RequestedModel: "gpt-5"},
		DefaultAccountKey: "account-route",
		Now:               now,
	})
	if err != nil {
		t.Fatal(err)
	}
	attempts := plan.Accounts()[0].Attempts()
	if len(attempts) != 2 || attempts[0].Candidate.CandidateID != "candidate-a-future" || attempts[1].Candidate.CandidateID != "candidate-z-unknown" {
		t.Fatalf("attempt order = %+v, want future-expiry candidate before unknown-expiry candidate", attempts)
	}
}

func TestBuildCodexFrozenDispatchPlanKeepsFirstCQAuthoredManagedRefresh(t *testing.T) {
	t.Parallel()

	plan, err := BuildCodexFrozenDispatchPlan(context.Background(), CodexFrozenDispatchInput{
		Inventory: codex.Inventory{Accounts: []codex.LogicalAccount{
			frozenDispatchTestLogicalAccount("account-route",
				frozenDispatchCandidate("account-route", "candidate-a-first", "revision-first", codex.SourceManaged, true, time.Time{}),
				frozenDispatchCandidate("account-route", "candidate-z-second", "revision-second", codex.SourceManaged, true, time.Time{}),
			),
		}},
		Requirements:      CodexRouteRequirements{RequestedModel: "gpt-5"},
		DefaultAccountKey: "account-route",
		Now:               time.Unix(1_700_000_000, 0),
	})
	if err != nil {
		t.Fatal(err)
	}
	refresh, ok := plan.Accounts()[0].RefreshAttempt()
	if !ok || refresh.Candidate.CandidateID != "candidate-a-first" || refresh.Ordinal != 1 {
		t.Fatalf("refresh attempt = %+v, %t, want first managed CQ-authored candidate", refresh, ok)
	}
}

func TestBuildCodexFrozenDispatchPlanReturnsCanceledPolicyFailure(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	plan, err := BuildCodexFrozenDispatchPlan(ctx, CodexFrozenDispatchInput{
		Inventory: codex.Inventory{Accounts: []codex.LogicalAccount{
			frozenDispatchTestLogicalAccount("account-route",
				frozenDispatchCandidate("account-route", "candidate-route", "revision-route", codex.SourceManaged, false, time.Time{})),
		}},
		Requirements:      CodexRouteRequirements{RequestedModel: "gpt-5"},
		DefaultAccountKey: "account-route",
		Now:               time.Unix(1_700_000_000, 0),
	})
	var policyErr *CodexRoutePolicyError
	if !errors.As(err, &policyErr) || policyErr.Status != CodexRoutePlanCanceled || !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %#v, want canceled policy error", err)
	}
	if got := plan.Status(); got != CodexRoutePlanCanceled {
		t.Fatalf("status = %q, want %q", got, CodexRoutePlanCanceled)
	}
	if accounts := plan.Accounts(); len(accounts) != 0 {
		t.Fatalf("accounts = %+v, want none", accounts)
	}
}

func TestBuildCodexFrozenDispatchPlanCancellationPrecedesProjectionFailure(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	plan, err := BuildCodexFrozenDispatchPlan(ctx, CodexFrozenDispatchInput{
		Provisional: map[codex.AccountKey]int{"private-account": -1},
	})
	var policyErr *CodexRoutePolicyError
	if !errors.As(err, &policyErr) || policyErr.Status != CodexRoutePlanCanceled || !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %#v, want canceled policy error", err)
	}
	if got := plan.Status(); got != CodexRoutePlanCanceled {
		t.Fatalf("status = %q, want %q", got, CodexRoutePlanCanceled)
	}
	if accounts := plan.Accounts(); len(accounts) != 0 {
		t.Fatalf("accounts = %+v, want none", accounts)
	}
}

func TestBuildCodexFrozenDispatchPlanStopsWhenCanceledDuringMaterialisation(t *testing.T) {
	t.Parallel()

	ctx := &frozenDispatchCancelOnErrCheckContext{
		Context:  context.Background(),
		cancelAt: 4,
	}
	plan, err := BuildCodexFrozenDispatchPlan(ctx, CodexFrozenDispatchInput{
		Inventory: codex.Inventory{Accounts: []codex.LogicalAccount{
			frozenDispatchTestLogicalAccount("account-route",
				frozenDispatchCandidate("account-route", "candidate-route", "revision-route", codex.SourceManaged, false, time.Time{})),
		}},
		Requirements:      CodexRouteRequirements{RequestedModel: "gpt-5"},
		DefaultAccountKey: "account-route",
		Now:               time.Unix(1_700_000_000, 0),
	})
	var policyErr *CodexRoutePolicyError
	if !errors.As(err, &policyErr) || policyErr.Status != CodexRoutePlanCanceled || !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %#v, want canceled policy error", err)
	}
	if got := plan.Status(); got != CodexRoutePlanCanceled {
		t.Fatalf("status = %q, want %q", got, CodexRoutePlanCanceled)
	}
	if accounts := plan.Accounts(); len(accounts) != 0 {
		t.Fatalf("accounts = %+v, want none", accounts)
	}
}

func TestBuildCodexFrozenDispatchPlanFreezesOnlyKnownZeroBoundAccount(t *testing.T) {
	t.Parallel()

	now := time.Unix(1_700_000_000, 0)
	capacity := NewCodexCapacityLedger(func() time.Time { return now }, time.Hour)
	frozenDispatchObserveCapacity(t, capacity, "account-bound", CapacityBucketBase, 0, now)
	frozenDispatchObserveCapacity(t, capacity, "account-default", CapacityBucketBase, 100, now)
	plan, err := BuildCodexFrozenDispatchPlan(context.Background(), CodexFrozenDispatchInput{
		Inventory: codex.Inventory{Accounts: []codex.LogicalAccount{
			frozenDispatchTestLogicalAccount("account-default",
				frozenDispatchCandidate("account-default", "candidate-default", "revision-default", codex.SourceManaged, false, time.Time{})),
			frozenDispatchTestLogicalAccount("account-bound",
				frozenDispatchCandidate("account-bound", "candidate-bound", "revision-bound", codex.SourceManaged, false, time.Time{})),
		}},
		Capacity:           capacity,
		Requirements:       CodexRouteRequirements{RequestedModel: "gpt-5"},
		AffinityAccountKey: "account-default",
		DefaultAccountKey:  "account-default",
		BoundAccountKey:    "account-bound",
		Now:                now,
	})
	if err != nil {
		t.Fatal(err)
	}
	accounts := plan.Accounts()
	if len(accounts) != 1 || accounts[0].Choice().AccountKey != "account-bound" {
		t.Fatalf("accounts = %+v, want only account-bound", accounts)
	}
	if accounts[0].IsDefault() {
		t.Fatal("bound account inherited a different configured default's role")
	}
	if got := plan.Status(); got != CodexRoutePlanReady || plan.TerminalError() != nil {
		t.Fatalf("bound policy status/error = %q/%v, want ready/nil", got, plan.TerminalError())
	}
}

func TestBuildCodexFrozenDispatchPlanMarksBoundConfiguredDefault(t *testing.T) {
	t.Parallel()

	plan, err := BuildCodexFrozenDispatchPlan(context.Background(), CodexFrozenDispatchInput{
		Inventory: codex.Inventory{Accounts: []codex.LogicalAccount{
			frozenDispatchTestLogicalAccount("account-bound",
				frozenDispatchCandidate("account-bound", "candidate-bound", "revision-bound", codex.SourceManaged, false, time.Time{})),
		}},
		Requirements:      CodexRouteRequirements{RequestedModel: "gpt-5"},
		DefaultAccountKey: "account-bound",
		BoundAccountKey:   "account-bound",
		Now:               time.Unix(1_700_000_000, 0),
	})
	if err != nil {
		t.Fatal(err)
	}
	accounts := plan.Accounts()
	if len(accounts) != 1 || !accounts[0].IsDefault() {
		t.Fatalf("accounts = %+v, want sole bound configured default", accounts)
	}
}

func TestBuildCodexFrozenDispatchPlanRejectsBoundAccountWithoutDispatchableCandidate(t *testing.T) {
	t.Parallel()

	account := frozenDispatchTestLogicalAccount("account-bound",
		frozenDispatchCandidate("account-bound", "candidate-blocked", "revision-blocked", codex.SourceManaged, false, time.Time{}),
	)
	account.Candidates[0].DispatchBlocked = true
	plan, err := BuildCodexFrozenDispatchPlan(context.Background(), CodexFrozenDispatchInput{
		Inventory:       codex.Inventory{Accounts: []codex.LogicalAccount{account}},
		Requirements:    CodexRouteRequirements{RequestedModel: "gpt-5"},
		BoundAccountKey: "account-bound",
		Now:             time.Unix(1_700_000_000, 0),
	})
	var dispatchErr *CodexFrozenDispatchError
	if !errors.As(err, &dispatchErr) || dispatchErr.Code != CodexFrozenDispatchNoDispatchableCandidate {
		t.Fatalf("error = %#v, want no-candidate frozen-dispatch error", err)
	}
	if got := plan.Status(); got != CodexRoutePlanBoundUnroutable {
		t.Fatalf("status = %q, want %q", got, CodexRoutePlanBoundUnroutable)
	}
	if accounts := plan.Accounts(); len(accounts) != 0 {
		t.Fatalf("accounts = %+v, want none", accounts)
	}
}

func TestBuildCodexFrozenDispatchPlanRejectsDisappearedBoundAccount(t *testing.T) {
	t.Parallel()

	privateMissingKey := codex.AccountKey("private-missing-account")
	plan, err := BuildCodexFrozenDispatchPlan(context.Background(), CodexFrozenDispatchInput{
		Inventory: codex.Inventory{Accounts: []codex.LogicalAccount{
			frozenDispatchTestLogicalAccount("account-other",
				frozenDispatchCandidate("account-other", "candidate-other", "revision-other", codex.SourceManaged, false, time.Time{})),
		}},
		Requirements:      CodexRouteRequirements{RequestedModel: "gpt-5"},
		DefaultAccountKey: "account-other",
		BoundAccountKey:   privateMissingKey,
		Now:               time.Unix(1_700_000_000, 0),
	})
	var dispatchErr *CodexFrozenDispatchError
	if !errors.As(err, &dispatchErr) || dispatchErr.Code != CodexFrozenDispatchAccountDisappeared {
		t.Fatalf("error = %#v, want disappeared frozen-dispatch error", err)
	}
	if strings.Contains(err.Error(), string(privateMissingKey)) {
		t.Fatalf("error exposed bound account key: %v", err)
	}
	if accounts := plan.Accounts(); len(accounts) != 0 {
		t.Fatalf("accounts = %+v, want none", accounts)
	}
}

func TestBuildCodexFrozenDispatchPlanRejectsIncompleteStrongIdentity(t *testing.T) {
	t.Parallel()

	weak := frozenDispatchTestLogicalAccount("account-weak",
		frozenDispatchCandidate("account-weak", "candidate-weak", "revision-weak", codex.SourceManaged, false, time.Time{}),
	)
	weak.Identity.UserID = ""
	plan, err := BuildCodexFrozenDispatchPlan(context.Background(), CodexFrozenDispatchInput{
		Inventory:        codex.Inventory{Accounts: []codex.LogicalAccount{weak}},
		Requirements:     CodexRouteRequirements{RequestedModel: "gpt-5"},
		BoundAccountKey:  "account-weak",
		AcceptedRevision: "revision-weak",
		Now:              time.Unix(1_700_000_000, 0),
	})
	wantCode := CodexFrozenDispatchStrongIdentityInvalid
	var dispatchErr *CodexFrozenDispatchError
	if !errors.As(err, &dispatchErr) || dispatchErr.Code != wantCode {
		t.Fatalf("error = %#v, want strong-identity frozen-dispatch error", err)
	}
	if strings.Contains(err.Error(), weak.Identity.AccountID) || strings.Contains(err.Error(), weak.Identity.Email) {
		t.Fatalf("error exposed account identity: %v", err)
	}
	if accounts := plan.Accounts(); len(accounts) != 0 {
		t.Fatalf("accounts = %+v, want none", accounts)
	}
}

func TestBuildCodexFrozenDispatchPlanRejectsUnroutableBoundAccount(t *testing.T) {
	t.Parallel()

	unroutable := frozenDispatchTestLogicalAccount("account-unroutable",
		frozenDispatchCandidate("account-unroutable", "candidate-unroutable", "revision-unroutable", codex.SourceManaged, false, time.Time{}),
	)
	unroutable.Routable = false
	plan, err := BuildCodexFrozenDispatchPlan(context.Background(), CodexFrozenDispatchInput{
		Inventory:       codex.Inventory{Accounts: []codex.LogicalAccount{unroutable}},
		Requirements:    CodexRouteRequirements{RequestedModel: "gpt-5"},
		BoundAccountKey: "account-unroutable",
		Now:             time.Unix(1_700_000_000, 0),
	})
	wantCode := CodexFrozenDispatchAccountUnroutable
	var dispatchErr *CodexFrozenDispatchError
	if !errors.As(err, &dispatchErr) || dispatchErr.Code != wantCode {
		t.Fatalf("error = %#v, want unroutable frozen-dispatch error", err)
	}
	if accounts := plan.Accounts(); len(accounts) != 0 {
		t.Fatalf("accounts = %+v, want none", accounts)
	}
}

func TestBuildCodexFrozenDispatchPlanReturnsBoundPolicyFailure(t *testing.T) {
	t.Parallel()

	plan, err := BuildCodexFrozenDispatchPlan(context.Background(), CodexFrozenDispatchInput{
		Inventory: codex.Inventory{Accounts: []codex.LogicalAccount{
			frozenDispatchTestLogicalAccount("account-bound",
				frozenDispatchCandidate("account-bound", "candidate-bound", "revision-bound", codex.SourceManaged, false, time.Time{})),
		}},
		BoundAccountKey: "account-bound",
		Now:             time.Unix(1_700_000_000, 0),
	})
	var policyErr *CodexRoutePolicyError
	if !errors.As(err, &policyErr) || policyErr.Status != CodexRoutePlanBoundIncompatible {
		t.Fatalf("error = %#v, want incompatible-bound policy error", err)
	}
	if got := plan.Status(); got != CodexRoutePlanBoundIncompatible {
		t.Fatalf("status = %q, want %q", got, CodexRoutePlanBoundIncompatible)
	}
	if accounts := plan.Accounts(); len(accounts) != 0 {
		t.Fatalf("accounts = %+v, want none", accounts)
	}
}

func TestBuildCodexFrozenDispatchPlanRejectsInconsistentCandidateSnapshot(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		code   CodexFrozenDispatchErrorCode
		mutate func(*codex.CredentialCandidate)
	}{
		{
			name: "account reference",
			code: "candidate_account_mismatch",
			mutate: func(candidate *codex.CredentialCandidate) {
				candidate.Ref.AccountKey = "private-other-account"
			},
		},
		{
			name: "candidate reference",
			code: "candidate_reference_missing",
			mutate: func(candidate *codex.CredentialCandidate) {
				candidate.Ref.CandidateID = ""
			},
		},
		{
			name: "revision",
			code: "candidate_revision_missing",
			mutate: func(candidate *codex.CredentialCandidate) {
				candidate.Revision = ""
			},
		},
		{
			name: "source",
			code: "candidate_source_invalid",
			mutate: func(candidate *codex.CredentialCandidate) {
				candidate.Source = 0
			},
		},
		{
			name: "CQ authorship source",
			code: "candidate_source_invalid",
			mutate: func(candidate *codex.CredentialCandidate) {
				candidate.Source = codex.SourceSystem
				candidate.CQAuthored = true
			},
		},
	}
	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			invalid := frozenDispatchCandidate("account-route", "private-candidate-invalid", "revision-invalid", codex.SourceExternal, false, time.Time{})
			test.mutate(&invalid)
			account := frozenDispatchTestLogicalAccount("account-route",
				invalid,
				frozenDispatchCandidate("account-route", "candidate-healthy", "revision-healthy", codex.SourceManaged, false, time.Time{}),
			)
			plan, err := BuildCodexFrozenDispatchPlan(context.Background(), CodexFrozenDispatchInput{
				Inventory:         codex.Inventory{Accounts: []codex.LogicalAccount{account}},
				Requirements:      CodexRouteRequirements{RequestedModel: "gpt-5"},
				DefaultAccountKey: "account-route",
				Now:               time.Unix(1_700_000_000, 0),
			})
			var dispatchErr *CodexFrozenDispatchError
			if !errors.As(err, &dispatchErr) || dispatchErr.Code != test.code {
				t.Fatalf("error = %#v, want code %q", err, test.code)
			}
			for _, private := range []string{"private-account-account-route", "private-email-account-route", "private-candidate-invalid"} {
				if strings.Contains(err.Error(), private) {
					t.Fatalf("error exposed private snapshot value %q: %v", private, err)
				}
			}
			if accounts := plan.Accounts(); len(accounts) != 0 {
				t.Fatalf("accounts = %+v, want none", accounts)
			}
		})
	}
}

func TestBuildCodexFrozenDispatchPlanDoesNotReturnPartialAccountsOnLateFailure(t *testing.T) {
	t.Parallel()

	invalid := frozenDispatchCandidate("account-z-invalid", "candidate-a-invalid", "", codex.SourceManaged, false, time.Time{})
	plan, err := BuildCodexFrozenDispatchPlan(context.Background(), CodexFrozenDispatchInput{
		Inventory: codex.Inventory{Accounts: []codex.LogicalAccount{
			frozenDispatchTestLogicalAccount("account-a-healthy",
				frozenDispatchCandidate("account-a-healthy", "candidate-healthy", "revision-healthy", codex.SourceManaged, false, time.Time{})),
			frozenDispatchTestLogicalAccount("account-z-invalid",
				invalid,
				frozenDispatchCandidate("account-z-invalid", "candidate-z-healthy", "revision-healthy", codex.SourceManaged, false, time.Time{}),
			),
		}},
		Requirements:      CodexRouteRequirements{RequestedModel: "gpt-5"},
		DefaultAccountKey: "account-z-invalid",
		Now:               time.Unix(1_700_000_000, 0),
	})
	var dispatchErr *CodexFrozenDispatchError
	if !errors.As(err, &dispatchErr) || dispatchErr.Code != CodexFrozenDispatchCandidateRevisionMissing {
		t.Fatalf("error = %#v, want missing-revision frozen-dispatch error", err)
	}
	if got := plan.Status(); got != CodexRoutePlanReady {
		t.Fatalf("status = %q, want %q", got, CodexRoutePlanReady)
	}
	if accounts := plan.Accounts(); len(accounts) != 0 {
		t.Fatalf("partial accounts escaped failed build: %+v", accounts)
	}
}

func TestFreezeCodexDispatchAccountRejectsNoDispatchableCandidate(t *testing.T) {
	t.Parallel()

	logical := frozenDispatchTestLogicalAccount("account-route",
		frozenDispatchCandidate("account-route", "candidate-off", "revision-off", codex.SourceManaged, false, time.Time{}),
	)
	logical.Candidates[0].Routable = false
	_, err := freezeCodexDispatchAccount(logical, RouteChoice{
		AccountKey:      "account-route",
		RequestedModel:  "gpt-5",
		EffectiveModel:  "gpt-5",
		RequiredBuckets: []CapacityBucket{CapacityBucketBase},
	}, "", time.Unix(1_700_000_000, 0), false)
	wantCode := CodexFrozenDispatchNoDispatchableCandidate
	var dispatchErr *CodexFrozenDispatchError
	if !errors.As(err, &dispatchErr) || dispatchErr.Code != wantCode {
		t.Fatalf("error = %#v, want no-candidate frozen-dispatch error", err)
	}
}

func TestFreezeCodexDispatchAccountKeepsExpiredManagedCandidateRefreshOnly(t *testing.T) {
	t.Parallel()

	now := time.Unix(1_700_000_000, 0)
	candidate := frozenDispatchCandidate("account-route", "candidate-managed", "revision-stale", codex.SourceManaged, true, now.Add(-time.Minute))
	candidate.RefreshEligible = true
	account, err := freezeCodexDispatchAccount(
		frozenDispatchTestLogicalAccount("account-route", candidate),
		RouteChoice{
			AccountKey:      "account-route",
			RequestedModel:  "gpt-5",
			EffectiveModel:  "gpt-5",
			RequiredBuckets: []CapacityBucket{CapacityBucketBase},
		},
		"",
		now,
		false,
	)
	if err != nil {
		t.Fatal(err)
	}
	if attempts := account.Attempts(); len(attempts) != 0 {
		t.Fatalf("direct attempts = %#v, want none", attempts)
	}
	refresh, ok := account.RefreshAttempt()
	if !ok || refresh.Candidate.CandidateID != "candidate-managed" || refresh.Revision != "revision-stale" {
		t.Fatalf("refresh attempt = %#v, %t", refresh, ok)
	}
}

func TestCodexFrozenDispatchPlanReturnsDetachedMemoryOnlyViews(t *testing.T) {
	t.Parallel()

	now := time.Unix(1_700_000_000, 0)
	candidate := frozenDispatchCandidate("account-route", "candidate-route", "revision-route", codex.SourceManaged, true, time.Time{})
	candidate.Credential = codex.CodexAccount{
		AccessToken: "private-secret-token",
		AccountID:   "private-credential-account-id",
		Email:       "private-credential-email@test.invalid",
	}
	inventory := codex.Inventory{Accounts: []codex.LogicalAccount{
		frozenDispatchTestLogicalAccount("account-route", candidate),
	}}
	plan, err := BuildCodexFrozenDispatchPlan(context.Background(), CodexFrozenDispatchInput{
		Inventory:         inventory,
		Requirements:      CodexRouteRequirements{RequestedModel: "gpt-5"},
		DefaultAccountKey: "account-route",
		Now:               now,
	})
	if err != nil {
		t.Fatal(err)
	}
	inventory.Accounts[0].Identity.AccountID = "mutated-input-account"
	inventory.Accounts[0].Candidates[0].Ref.CandidateID = "mutated-input-candidate"

	accounts := plan.Accounts()
	choice := accounts[0].Choice()
	choice.RequiredBuckets[0] = "mutated-choice"
	attempts := accounts[0].Attempts()
	attempts[0].Ordinal = 99
	attempts[0].Identity.AccountID = "mutated-attempt"
	accounts[0] = CodexFrozenDispatchAccount{}

	again := plan.Accounts()
	if len(again) != 1 {
		t.Fatalf("account count after caller mutation = %d, want 1", len(again))
	}
	if got := again[0].Choice().RequiredBuckets; !reflect.DeepEqual(got, []CapacityBucket{CapacityBucketBase}) {
		t.Fatalf("choice buckets mutated through alias: %+v", got)
	}
	if got := again[0].Attempts(); len(got) != 1 || got[0].Ordinal != 1 || got[0].Identity.AccountID == "mutated-attempt" ||
		got[0].Identity.AccountID == "mutated-input-account" || got[0].Candidate.CandidateID == "mutated-input-candidate" {
		t.Fatalf("attempts mutated through alias: %+v", got)
	}

	encodedPlan, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	encodedAccounts, err := json.Marshal(plan.Accounts())
	if err != nil {
		t.Fatal(err)
	}
	for _, encoded := range [][]byte{encodedPlan, encodedAccounts} {
		for _, private := range []string{
			"private-secret-token",
			"private-credential-account-id",
			"private-credential-email@test.invalid",
			"private-account-account-route",
			"private-user-account-route",
		} {
			if strings.Contains(string(encoded), private) {
				t.Fatalf("durable DTO exposed private value %q: %s", private, encoded)
			}
		}
	}
}

func frozenDispatchTestLogicalAccount(key codex.AccountKey, candidates ...codex.CredentialCandidate) codex.LogicalAccount {
	return codex.LogicalAccount{
		Key: key,
		Identity: codex.AccountIdentity{
			AccountID: "private-account-" + string(key),
			UserID:    "private-user-" + string(key),
			Email:     "private-email-" + string(key) + "@test.invalid",
			PlanType:  "pro",
		},
		Candidates: candidates,
		Routable:   true,
	}
}

func frozenDispatchCandidate(accountKey codex.AccountKey, candidateID codex.CandidateID, revision codex.Revision, source codex.CredentialSource, cqAuthored bool, expires time.Time) codex.CredentialCandidate {
	return codex.CredentialCandidate{
		Ref:             codex.CandidateRef{AccountKey: accountKey, CandidateID: candidateID},
		Revision:        revision,
		Source:          source,
		AccessExpiresAt: expires,
		CQAuthored:      cqAuthored,
		RefreshEligible: cqAuthored,
		Routable:        true,
	}
}

func frozenDispatchObserveCapacity(t *testing.T, ledger *CodexCapacityLedger, account codex.AccountKey, bucket CapacityBucket, remaining int, now time.Time) {
	t.Helper()

	fact := ledger.NewObservationStream().Stamp(CapacityFact{
		AccountKey:   account,
		Bucket:       bucket,
		RemainingPct: remaining,
		Source:       CapacitySourceLiveRateLimits,
		ObservedAt:   now,
		Confidence:   CapacityConfidenceAuthoritative,
	})
	if !ledger.Observe(fact) {
		t.Fatal("observe frozen dispatch capacity")
	}
}

type frozenDispatchCancelOnErrCheckContext struct {
	context.Context
	cancelAt int
	checks   int
}

func (c *frozenDispatchCancelOnErrCheckContext) Err() error {
	c.checks++
	if c.checks >= c.cancelAt {
		return context.Canceled
	}
	return nil
}
