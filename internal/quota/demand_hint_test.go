package quota

import (
	"math"
	"testing"
	"time"
)

func TestDemandHintHalfOpenInterval(t *testing.T) {
	now := time.Unix(1000, 0)
	hint := &DemandHint{Start: now, Until: now.Add(time.Minute), Multiplier: 2, ReferenceRate: 6, OrdinaryRate: 2, OrdinaryKnown: true}
	if !hint.Valid() || hint.Active(now.Add(-time.Second)) || !hint.Active(now) || hint.Active(hint.Until) {
		t.Fatalf("invalid hint interval: %+v", hint)
	}
	hint.ReferenceRate = math.Inf(1)
	if hint.Valid() {
		t.Fatal("non-finite reference accepted")
	}
}

func TestDemandHintScopeRespectsDistinctBatchAndOrdinaryMix(t *testing.T) {
	now := time.Unix(1000, 0)
	h := &DemandHint{Start: now, Until: now.Add(time.Hour), Multiplier: 2, ReferenceRate: 6, OrdinaryKnown: true, OrdinaryRate: 2,
		AccountRates: map[string]float64{"a": 6, "b": 0}, OrdinaryAccountRates: map[string]float64{"a": 0.5, "b": 1.5}}
	for _, tc := range []struct {
		keys             []string
		recent, ordinary float64
	}{{[]string{"a"}, 6, 0.5}, {[]string{"b"}, 0, 1.5}, {[]string{"b", "a"}, 6, 2}} {
		got := h.ForAccounts(tc.keys)
		if got == nil || !got.OrdinaryKnown || got.ReferenceRate != tc.recent || got.OrdinaryRate != tc.ordinary || got.Multiplier != 2 {
			t.Fatalf("%v: %+v", tc.keys, got)
		}
	}
	if h.ForAccounts([]string{"new"}) != nil || h.ForAccounts([]string{"a", "a"}) != nil {
		t.Fatal("matched mismatched portfolio")
	}
	if h.ReferenceRate != 6 || h.OrdinaryRate != 2 {
		t.Fatal("changed shared hint")
	}
}

func TestHintCapturesEligibleMixWithoutDuplicatingPoolWork(t *testing.T) {
	now := time.Unix(1000, 0)
	h := &DemandHint{Start: now, Until: now.Add(time.Hour), Multiplier: 2, ReferenceRate: 6, AccountRates: map[string]float64{"a": 4, "b": 2}, Workloads: []DemandHintWorkload{
		{AccountKey: "a", EligibleAccounts: []string{"a", "b"}, BurnUnitsPerS: 4},
		{AccountKey: "b", EligibleAccounts: []string{"b"}, BurnUnitsPerS: 2},
	}}
	if !h.Valid() {
		t.Fatal("valid captured work rejected")
	}
	b := h.ForAccounts([]string{"b"})
	if b == nil || !b.Valid() || len(b.Workloads) != 1 || b.Workloads[0].BurnUnitsPerS != 2 || b.Workloads[0].EligibleAccounts[0] != "b" {
		t.Fatalf("physical work attributed more than once: %+v", b)
	}
	h.Workloads[0].BurnUnitsPerS = 5
	if h.Valid() {
		t.Fatal("duplicated rates in captured mix")
	}
	h.Workloads[0].BurnUnitsPerS = 4
	h.Workloads[0].EligibleAccounts = []string{"unknown"}
	if h.Valid() {
		t.Fatal("accepted unknown eligible account")
	}
}
