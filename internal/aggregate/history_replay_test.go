package aggregate

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/history"
	"github.com/jacobcxdev/cq/internal/quota"
)

// Historical timing, synthetic balances. CQ's workload cache measures active
// turn time, not account spend or unserved demand. These overlapping trials
// measure sensitivity to that traffic shape, never realised credit savings.
// CQ_REPLAY_WORKLOAD_DIR points to a retained workload-v1 directory.
func TestHistoricalWorkloadReplay(t *testing.T) {
	dir := os.Getenv("CQ_REPLAY_WORKLOAD_DIR")
	if dir == "" {
		t.Skip("set CQ_REPLAY_WORKLOAD_DIR to replay local workload buckets")
	}
	files, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	// Sum distinct writers, but never count multiple writers as extra coverage.
	slots := map[time.Time]int64{}
	for _, f := range files {
		if !f.Type().IsRegular() || !strings.HasSuffix(f.Name(), ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, f.Name()))
		if err != nil {
			t.Fatal(err)
		}
		var b history.WorkloadBucket
		if json.Unmarshal(data, &b) != nil || b.Start.IsZero() || b.Through.Before(b.Start) || b.Through.After(b.Start.Add(5*time.Minute)) {
			t.Fatal("invalid workload bucket")
		}
		start := b.Start.UTC()
		var activeMS int64
		for _, c := range b.Classes {
			if c.Provider == "codex" {
				activeMS += c.ActiveMS
			}
		}
		slots[start] += activeMS
	}
	var hours []time.Time
	active := map[time.Time]float64{}
	for at := range slots {
		if !at.Equal(at.Truncate(time.Hour)) {
			continue
		}
		var ms int64
		for i := range 12 {
			n, ok := slots[at.Add(time.Duration(i)*5*time.Minute)]
			if !ok {
				break
			}
			ms += n
			if i == 11 {
				hours = append(hours, at)
				active[at] = float64(ms) / float64(time.Hour.Milliseconds())
			}
		}
	}
	slices.SortFunc(hours, time.Time.Compare)
	for _, horizon := range []int{24, 72} {
		t.Run((time.Duration(horizon) * time.Hour).String(), func(t *testing.T) { replayHours(t, hours, active, horizon) })
	}
}

func replayHours(t *testing.T, hours []time.Time, active map[time.Time]float64, horizon int) {
	var trials, wins, losses, evaluated, changed int
	var unmet, gap [6]float64
	for i := 12; i+horizon <= len(hours); i++ {
		now := hours[i]
		until := now.Add(time.Duration(horizon) * time.Hour)
		if now.Hour()%6 != 0 || hours[i+horizon-1].Sub(hours[i-12]) != time.Duration(horizon+11)*time.Hour {
			continue
		}
		// Each forecast uses only the preceding six complete hourly buckets.
		mean := func(end int) float64 {
			var sum float64
			for _, h := range hours[end-6 : end] {
				sum += active[h]
			}
			return sum / 6
		}
		var hist ResetHistory
		for j := i - 6; j < i; j++ {
			if m := mean(j); m > 0 {
				hist.DemandFactors = append(hist.DemandFactors, active[hours[j]]/m)
			}
		}
		if len(hist.DemandFactors) < 6 || mean(i) == 0 {
			continue
		}
		// Bracket different quota costs per active turn-hour. Both accounts
		// start exhausted, with different free refill times and credit expiries.
		for _, profile := range []struct{ weights, refills, expiries [2]int }{
			{[2]int{1, 1}, [2]int{6, 120}, [2]int{48, 36}},
			{[2]int{1, 4}, [2]int{3, 12}, [2]int{36, 48}},
			{[2]int{2, 1}, [2]int{6, 18}, [2]int{8, 36}},
		} {
			for _, cost := range []float64{5, 10, 20} {
				input := ResetScheduleInput{Now: now, AdaptivePace: true}
				for j, key := range []string{"a", "b"} {
					expiry := now.Add(time.Duration(profile.expiries[j]) * time.Hour)
					refill := now.Add(time.Duration(profile.refills[j]) * time.Hour)
					input.Accounts = append(input.Accounts, ResetScheduleAccountInput{
						Key:        key,
						Multiplier: profile.weights[j],
						Credits:    []ResetScheduleCreditInput{{ID: "credit", Supported: true, ExpiresAt: &expiry}},
						Windows: map[quota.WindowName]ResetScheduleWindowInput{
							// Split forecast weighted demand equally across both accounts.
							quota.Window7Day: resetTestWindow(0, refill, 7*24*time.Hour, mean(i)*cost/(2*3600*float64(profile.weights[j]))),
						},
					})
				}
				actual := input
				for _, at := range hours[i : i+horizon] {
					actual.DemandPhases = append(actual.DemandPhases, ResetDemandPhase{From: at, Rate: active[at] * cost / 3600})
				}
				c, err := CompareResetReplay(input, actual.DemandPhases, until, hist)
				if err != nil {
					t.Fatal(err)
				}
				trials++
				if c.Evaluated {
					evaluated++
				}
				if c.Changed {
					changed++
				}
				earliest, best, shortcut := historicalComparators(t, actual, until)
				for k, o := range []ResetScheduleObjective{c.Baseline, c.Candidate, c.Hindsight, earliest, best, shortcut} {
					unmet[k] += o.UnmetDemandPctSeconds
					gap[k] += float64(o.GapDurationSeconds) / 3600
				}
				if BetterResetObjective(c.Candidate, c.Baseline) {
					wins++
				} else if BetterResetObjective(c.Baseline, c.Candidate) {
					losses++
				}
			}
		}
	}
	if trials == 0 {
		t.Fatal("insufficient contiguous workload history")
	}
	t.Logf("%d hours with all buckets, %d overlapping synthetic trials, %d evaluated, %d changed, %d wins, %d losses. Total unmet points %.2f, gap hours %.2f (baseline, candidate, hindsight, expiry first, best order, 24h shortcut)", len(hours), trials, evaluated, changed, wins, losses, unmet, gap)
}

func historicalComparators(t *testing.T, actual ResetScheduleInput, until time.Time) (ResetScheduleObjective, ResetScheduleObjective, ResetScheduleObjective) {
	t.Helper()
	// Exhaust both redemption orders on the held-out interval. This oracle
	// bounds order selection only, with the simulator's routing fixed.
	state, blocks := normaliseResetScheduleInput(actual)
	if len(blocks) != 0 {
		t.Fatal(blocks)
	}
	var orders [2]ResetScheduleObjective
	for k, a := range actual.Accounts {
		plan := ResetSchedule{Items: []ResetScheduleItem{{AccountKey: a.Key, CreditID: a.Credits[0].ID, UseAt: actual.Now}}}
		outcome, ok := replayResetOrder(state, plan, until, time.Time{})
		if !ok {
			t.Fatal("infeasible oracle replay")
		}
		orders[k] = outcome.ResetScheduleObjective
	}
	earliest, best := orders[0], orders[0]
	if actual.Accounts[1].Credits[0].ExpiresAt.Before(*actual.Accounts[0].Credits[0].ExpiresAt) {
		earliest = orders[1]
	}
	if BetterResetObjective(orders[1], best) {
		best = orders[1]
	}
	// Adapt the paper's shortcut per account. Defer eligibility
	// through a natural refill in the next 24h, even if work blocks.
	// Each clock in these fixtures either refills within day one
	// or remains more than 24h away throughout the replay.
	for ref, credit := range state.credits {
		at := state.accounts[ref.AccountKey].windows[quota.Window7Day].resetAt
		if !at.After(actual.Now.Add(24 * time.Hour)) {
			credit.grantedAt = at
			state.credits[ref] = credit
		}
	}
	shortcut, ok := replayResetOrder(state, ResetSchedule{}, until, time.Time{})
	if !ok {
		t.Fatal("infeasible shortcut replay")
	}
	return earliest, best, shortcut.ResetScheduleObjective
}
