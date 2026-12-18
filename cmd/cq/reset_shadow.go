package main

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/jacobcxdev/cq/internal/aggregate"
	"github.com/jacobcxdev/cq/internal/fsutil"
	codex "github.com/jacobcxdev/cq/internal/provider/codex"
	"github.com/jacobcxdev/cq/internal/quota"
)

// One proxy worker, one pending sample at most. The observer cannot publish, claim or edit
// a plan. CLI invocations never install this callback.
func startResetShadow(ctx context.Context, fs fsutil.FileSystem, cache string) func(aggregate.ResetScheduleInput, aggregate.ResetSchedule) {
	type sample struct {
		input aggregate.ResetScheduleInput
		plan  aggregate.ResetSchedule
	}
	queue := make(chan sample, 1)
	go func() {
		defer func() {
			if recover() != nil {
				fmt.Fprintln(os.Stderr, "cq: reset shadow observer stopped")
			}
		}()
		w := resetShadowWorker{fs: fs, cache: cache}
		rand.Read(w.salt[:])
		if b, err := fsutil.ReadSecureFile(fs, filepath.Join(cache, "codex-shadow-globals.json"), 32<<10); err == nil {
			var events []codex.ExecutedGlobalReset
			if json.Unmarshal(b, &events) == nil && len(events) <= 128 {
				w.events = events
			}
		}
		for {
			select {
			case <-ctx.Done():
				return
			case s := <-queue:
				if err := w.record(s.input, s.plan); err != nil {
					fmt.Fprintln(os.Stderr, "cq: reset shadow sample unavailable")
				}
			}
		}
	}()
	return func(input aggregate.ResetScheduleInput, plan aggregate.ResetSchedule) {
		// Planner inputs and the item list are immutable after construction.
		// Keep a private copy of the weekly header, which publication can revise.
		if plan.WeeklyPlan == nil {
			return
		}
		weekly := *plan.WeeklyPlan
		plan.WeeklyPlan = &weekly
		select {
		case queue <- sample{input, plan}:
		default:
		}
	}
}

type resetShadowWorker struct {
	fs        fsutil.FileSystem
	cache     string
	salt      [32]byte
	previous  aggregate.ResetScheduleInput
	rate      float64
	history   aggregate.ResetHistory
	events    []codex.ExecutedGlobalReset
	lastSaved time.Time
}

type resetShadowRecord struct {
	Input               aggregate.ResetScheduleInput
	History             aggregate.ResetHistory
	Evaluated           bool
	Baseline, Candidate aggregate.ResetScheduleObjective
	Order, Alternative  []aggregate.ResetScheduleFixedUse
}

func (w *resetShadowWorker) record(input aggregate.ResetScheduleInput, plan aggregate.ResetSchedule) error {
	now := input.Now
	if !plan.Complete || plan.WeeklyPlan == nil || now.Sub(w.previous.Now) < 5*time.Minute {
		return nil
	}
	if now.Sub(w.previous.Now) > 15*time.Minute || !sameShadowRoster(w.previous, input) {
		w.history.DemandFactors = nil
	} else if factor, ok := realisedDemandFactor(w.previous, input, w.rate); ok {
		f := append(w.history.DemandFactors, factor)
		w.history.DemandFactors = f[max(0, len(f)-96):]
	}
	w.previous, w.rate = input, plan.WeeklyPlan.ObservedRate
	cached := readCodexResetAnnouncement(w.fs, w.cache)
	if e := cached.Executed; e != nil && e.ID != "" && !e.ReportedAt.IsZero() && !e.ReportedAt.After(now) && !cached.CheckedAt.After(now) {
		events := w.events
		if (len(events) == 0 || e.ReportedAt.After(events[len(events)-1].ReportedAt)) && !slices.ContainsFunc(events, func(old codex.ExecutedGlobalReset) bool { return old.ID == e.ID }) {
			events = append(slices.Clone(events), *e)
			events = events[max(0, len(events)-128):]
			data, err := json.Marshal(events)
			if err != nil {
				return err
			}
			if err = fsutil.SecureAtomicWrite(w.fs, filepath.Join(w.cache, "codex-shadow-globals.json"), data); err != nil {
				return err
			}
			w.events = events
		}
	}
	if now.Sub(w.lastSaved) < time.Hour {
		return nil
	}
	w.lastSaved = now
	w.history.ConfirmedGlobals = nil
	for _, event := range w.events {
		if !event.ReportedAt.After(now) {
			w.history.ConfirmedGlobals = append(w.history.ConfirmedGlobals, event.ReportedAt)
		}
	}
	alt, ok := aggregate.ShadowResetPlan(input, plan, w.history)
	record := resetShadowRecord{Input: input, History: w.history, Evaluated: ok, Baseline: plan.Objective, Candidate: alt.Objective, Order: shadowOrder(plan), Alternative: shadowOrder(alt)}
	// Detach maps, slices and pointers before pseudonymising. Nothing derived
	// from account identifiers except per-process aliases reaches disk.
	raw, err := json.Marshal(record)
	if err != nil {
		return err
	}
	var copy resetShadowRecord
	if err = json.Unmarshal(raw, &copy); err != nil {
		return err
	}
	copy.anonymise(w.salt)
	data, err := json.Marshal(copy)
	if err != nil {
		return err
	}
	if len(data) > 64<<10 {
		return fmt.Errorf("oversized reset sample")
	}
	// 168 hourly slots, at most 10.5 MiB. No append-only history.
	return fsutil.SecureAtomicWrite(w.fs, filepath.Join(w.cache, fmt.Sprintf("codex-shadow-%03d.json", now.Unix()/3600%168)), data)
}

func shadowOrder(plan aggregate.ResetSchedule) []aggregate.ResetScheduleFixedUse {
	var actions []aggregate.ResetScheduleFixedUse
	for _, item := range plan.Items {
		if !item.UseAt.IsZero() {
			actions = append(actions, aggregate.ResetScheduleFixedUse{AccountKey: item.AccountKey, CreditID: item.CreditID, At: item.UseAt})
		}
	}
	return actions
}

func sameShadowRoster(prev, next aggregate.ResetScheduleInput) bool {
	if len(prev.Accounts) != len(next.Accounts) {
		return false
	}
	for _, a := range prev.Accounts {
		if !slices.ContainsFunc(next.Accounts, func(b aggregate.ResetScheduleAccountInput) bool {
			return a.Key == b.Key && a.Multiplier == b.Multiplier
		}) {
			return false
		}
	}
	return true
}

// Use observed consumption only within a single epoch and roster. An empty
// portfolio censors offered demand, so don't learn apparent idleness from it.
func realisedDemandFactor(prev, next aggregate.ResetScheduleInput, rate float64) (float64, bool) {
	elapsed := next.Now.Sub(prev.Now)
	if elapsed < 5*time.Minute || elapsed > 15*time.Minute || rate <= 0 || len(prev.Accounts) != len(next.Accounts) {
		return 0, false
	}
	var used, remaining float64
	for _, a := range prev.Accounts {
		i := slices.IndexFunc(next.Accounts, func(b aggregate.ResetScheduleAccountInput) bool {
			return b.Key == a.Key && a.Multiplier == b.Multiplier
		})
		if i < 0 {
			return 0, false
		}
		before := a.Windows[quota.Window7Day]
		after := next.Accounts[i].Windows[quota.Window7Day]
		if !before.ResetAt.After(next.Now) || !after.ResetAt.Equal(before.ResetAt) || after.RemainingPct > before.RemainingPct {
			return 0, false
		}
		used += (before.RemainingPct - after.RemainingPct) * float64(a.Multiplier)
		remaining += max(0, after.RemainingPct-after.ReservePct)
	}
	ratio := used / (rate * elapsed.Seconds())
	return ratio, remaining > 0 && !math.IsNaN(ratio) && !math.IsInf(ratio, 0)
}

func (r *resetShadowRecord) anonymise(salt [32]byte) {
	alias := func(s string) string {
		if s == "" {
			return ""
		}
		mac := hmac.New(sha256.New, salt[:])
		mac.Write([]byte(s))
		return hex.EncodeToString(mac.Sum(nil)[:12])
	}
	keys := func(k []string) {
		for i := range k {
			k[i] = alias(k[i])
		}
	}
	workloads := func(list []aggregate.ResetWorkload) {
		for i := range list {
			list[i].AccountKey = alias(list[i].AccountKey)
			keys(list[i].EligibleAccounts)
		}
	}
	actions := func(list []aggregate.ResetScheduleFixedUse) {
		for i := range list {
			list[i].AccountKey = alias(list[i].AccountKey)
			list[i].CreditID = alias(list[i].CreditID)
		}
	}
	actions(r.Order)
	actions(r.Alternative)
	for i := range r.Input.Accounts {
		a := &r.Input.Accounts[i]
		a.Key, a.Email, a.AccountID = alias(a.Key), "", ""
		for _, w := range a.Windows {
			keys(w.EligibleAccounts)
		}
		for j := range a.Credits {
			a.Credits[j].ID = alias(a.Credits[j].ID)
		}
	}
	workloads(r.Input.Workloads)
	if c := r.Input.Constraints; c != nil {
		c.NextAccountKey = alias(c.NextAccountKey)
		actions(c.FixedUses)
		for i := range c.AllowedCredits {
			ref := &c.AllowedCredits[i]
			ref.AccountKey = alias(ref.AccountKey)
			ref.CreditID = alias(ref.CreditID)
		}
	}
	if h := r.Input.DemandHint; h != nil {
		workloads(h.Workloads)
		for _, rates := range []map[string]float64{h.AccountRates, h.OrdinaryAccountRates} {
			for key, v := range maps.Clone(rates) {
				delete(rates, key)
				rates[alias(key)] = v
			}
		}
	}
}
