package aggregate

import (
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/quota"
)

func replayFixture() ResetScheduleInput {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	in := ResetScheduleInput{Now: now, AdaptivePace: true}
	for i, key := range []string{"a", "b"} {
		expiry := now.Add(10 * 24 * time.Hour)
		in.Accounts = append(in.Accounts, ResetScheduleAccountInput{Key: key, Multiplier: 1, Windows: map[quota.WindowName]ResetScheduleWindowInput{
			quota.Window7Day: resetTestWindow(0, now.Add(time.Duration(1+143*i)*time.Hour), 7*24*time.Hour, 10/3600.0),
		}, Credits: []ResetScheduleCreditInput{{ID: "same", Supported: true, ExpiresAt: &expiry}}})
	}
	return in
}

func TestReplayWeeklyDisplacement(t *testing.T) {
	in := replayFixture()
	state, blocks := normaliseResetScheduleInput(in)
	if len(blocks) > 0 {
		t.Fatal(blocks)
	}
	// Losing next hour’s refill is expensive. All 240 points can be served
	// if we spend B first, then A, then A's credit.
	for _, c := range []struct {
		key string
		gap int64
	}{{"a", 7200}, {"b", 0}} {
		plan := ResetSchedule{Items: []ResetScheduleItem{{AccountKey: c.key, CreditID: "same", UseAt: in.Now}}}
		got, ok := replayResetOrder(state, plan, in.Now.Add(12*time.Hour), time.Time{})
		if !ok || got.GapDurationSeconds != c.gap {
			t.Fatalf("%s: %+v %v", c.key, got, ok)
		}
	}
}

func TestShadowProtectsWeeklyRefillUnderBurst(t *testing.T) {
	in := replayFixture()
	for i, hours := range []int{2, 36} {
		in.Accounts[i].Windows[quota.Window7Day] = resetTestWindow(0, in.Now.Add(time.Duration(hours)*time.Hour), 168*time.Hour, 1.0/7200)
	}
	history := ResetHistory{DemandFactors: []float64{0.3, 0.5, 1, 1, 4, 4}}
	actual := in
	actual.DemandPhases = []ResetDemandPhase{{From: in.Now, Rate: 4.0 / 3600}}
	c, err := CompareResetReplay(in, actual.DemandPhases, in.Now.Add(72*time.Hour), history)
	if err != nil || !c.Changed || c.Baseline.GapDurationSeconds != 22*3600 || c.Candidate.GapDurationSeconds != 0 {
		t.Fatalf("burst: %+v %v", c, err)
	}
}

func TestShadowRetainsConstraintsAndBaseline(t *testing.T) {
	in := replayFixture()
	in.Constraints = &ResetScheduleConstraints{AllowedCredits: []ResetScheduleCreditRef{{"a", "same"}, {"b", "same"}}, NextAccountKey: "a"}
	baseline := RecommendResetSchedule(in)
	for _, f := range [][]float64{nil, {1, 2, 3, 4, 5, -1}, {1, 1, 1, 1, 1, 1}} {
		alt, ok := ShadowResetPlan(in, baseline, ResetHistory{DemandFactors: f})
		if ok != (len(f) == 6 && f[5] > 0) || firstOrder(alt).AccountKey != "a" {
			t.Fatalf("constraints %v %v %+v", f, ok, alt)
		}
	}
	if _, err := CompareResetReplay(in, nil, in.Now, ResetHistory{}); err == nil {
		t.Fatal("accepted empty interval")
	}
}

func TestReplaySurpriseCannotDelayRedemption(t *testing.T) {
	in := replayFixture()
	state, _ := normaliseResetScheduleInput(in)
	plan := RecommendResetSchedule(in)
	outcome, ok := replayResetOrder(state, plan, in.Now.Add(time.Hour), in.Now.Add(30*time.Minute))
	if !ok || outcome.RestoredPct != 100 || outcome.GapDurationSeconds != 0 || outcome.retained != 100 {
		t.Fatalf("%+v", outcome)
	}
}

func TestShadowPreservesHeadroomWhenIdle(t *testing.T) {
	base := resetRisk{paths: []replayOutcome{{retained: 100, available: 20}}}
	depleted := resetRisk{paths: []replayOutcome{{available: 100}}}
	if depleted.preserves(base) {
		t.Fatal("quiet period concealed lost capacity")
	}
	depleted.paths[0].available = 120
	if !depleted.preserves(base) {
		t.Fatal("equal capacity rejected")
	}
}

func TestReplayAnnouncedGlobalAndShortWindow(t *testing.T) {
	in := replayFixture()
	in.GlobalResetAt = in.Now.Add(30 * time.Minute)
	state, _ := normaliseResetScheduleInput(in)
	o, ok := replayResetOrder(state, RecommendResetSchedule(in), in.Now.Add(time.Hour), time.Time{})
	if !ok || o.GapDurationSeconds != 1800 || o.RestoredPct != 0 || o.retained != 200 {
		t.Fatalf("announced %+v", o)
	}
	in.GlobalResetAt = time.Time{}
	for _, a := range in.Accounts {
		a.Windows[quota.Window7Day] = resetTestWindow(90, in.Now.Add(5*24*time.Hour), 168*time.Hour, 1/3600.0)
		a.Windows[quota.Window5Hour] = resetTestWindow(0, in.Now.Add(time.Hour), 5*time.Hour, 5/3600.0)
	}
	state, blocks := normaliseResetScheduleInput(in)
	if len(blocks) > 0 {
		t.Fatal(blocks)
	}
	o, ok = replayResetOrder(state, RecommendResetSchedule(in), in.Now.Add(2*time.Hour), time.Time{})
	if !ok || o.GapDurationSeconds != 3600 || o.RestoredPct != 0 || o.retained != 200 {
		t.Fatalf("short %+v", o)
	}
}

func BenchmarkResetShadow(b *testing.B) {
	in := replayFixture()
	baseline := RecommendResetSchedule(in)
	h := ResetHistory{DemandFactors: []float64{0, 0.25, 0.5, 1, 2, 4}}
	b.ResetTimer()
	for b.Loop() {
		if _, ok := ShadowResetPlan(in, baseline, h); !ok {
			b.Fatal("not evaluated")
		}
	}
}
