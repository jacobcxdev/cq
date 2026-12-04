package history

import (
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jacobcxdev/cq/internal/quota"
)

// Persist independent observation intervals. The anchor includes only features
// available at the start, so a later balance cannot leak into its own forecast.
type workloadSampleHistory struct {
	Route            string                   `json:"route,omitempty"`
	Epoch            int64                    `json:"epoch"`
	Anchor           WorkloadForecastSample   `json:"anchor"`
	Samples          []WorkloadForecastSample `json:"samples,omitempty"`
	Precise          bool                     `json:"precise"`
	AwaitingCoverage bool                     `json:"awaiting_coverage,omitempty"`
}

// coversInterval establishes continuous local observation from timestamped
// writer buckets. An unmapped Codex attempt could belong to any account.
func (s WorkloadSnapshot) coversInterval(start, end time.Time) bool {
	if !end.After(start) || end.After(s.AsOf) {
		return false
	}
	type span struct{ start, end time.Time }
	var spans []span
	for _, b := range s.Buckets {
		if b.ObservedFrom.IsZero() || !b.Through.After(start) || !b.ObservedFrom.Before(end) || !b.Through.After(b.ObservedFrom) {
			continue
		}
		for _, c := range b.Classes {
			if (c.Provider == "unknown" || (c.Provider == "codex" && c.Account == "")) && (c.ActiveMS > 0 || c.Served > 0) {
				return false
			}
		}
		spans = append(spans, span{b.ObservedFrom, b.Through})
	}
	slices.SortFunc(spans, func(a, b span) int { return a.start.Compare(b.start) })
	cursor := start
	for _, span := range spans {
		if span.start.After(cursor) {
			return false
		}
		if span.end.After(cursor) {
			cursor = span.end
		}
		if !cursor.Before(end) {
			return true
		}
	}
	return false
}

func (s WorkloadSnapshot) classAt(account string, at time.Time) string {
	if s.Coverage != "local_proxy" || s.AsOf.After(at) || at.Sub(s.AsOf) > workloadFreshness || account == "" {
		return ""
	}
	var active, total float64
	var class string
	byClass := map[string]float64{}
	cutoff := s.AsOf.Add(-workloadInterval)
	if !s.coversInterval(cutoff, s.AsOf) {
		return ""
	}
	for _, b := range s.Buckets {
		if !b.Through.After(cutoff) || !b.Through.After(b.ObservedFrom) || b.ObservedFrom.IsZero() {
			continue
		}
		share := min(1.0, float64(b.Through.Sub(cutoff))/float64(b.Through.Sub(b.ObservedFrom)))
		for _, c := range b.Classes {
			if c.Account != account || c.Provider != "codex" || c.ActiveMS <= 0 {
				continue
			}
			ms := float64(c.ActiveMS) * share
			total += ms
			if c.Model == "" {
				continue
			}
			key := strings.Join([]string{c.Model, c.Effort, c.Speed, c.ConfirmedSpeed, c.Pool, c.Kind}, "\x00")
			byClass[key] += ms
		}
	}
	for k, v := range byClass {
		if v > active {
			active = v
			class = k
		}
	}
	// Mixed/unknown traffic has no single labelled class.
	if total == 0 || active/total < 0.8 {
		return ""
	}
	return class + "\x00" + strconv.Itoa(int(math.Ceil(total/float64(workloadInterval.Milliseconds()))))
}

func (ws *WindowState) observeWorkloadWindow(key string, snap WorkloadSnapshot, w quota.Window, at time.Time) {
	if !at.After(time.Unix(ws.LastSeenUnix, 0)) || w.ResetAtUnix <= at.Unix() {
		return
	}
	remaining := w.RemainingPercent()
	if !(remaining >= 0 && remaining <= 100) {
		return
	}
	h := ws.Workload
	precise := w.RemainingPctExact != nil
	if h == nil || h.Epoch != w.ResetAtUnix || h.Precise != precise || remaining > ws.LastRemainingPctAsFloat() {
		h = &workloadSampleHistory{Route: key, Epoch: w.ResetAtUnix, Precise: precise}
		ws.Workload = h
	}
	if h.AwaitingCoverage && len(h.Samples) > 0 {
		last := &h.Samples[len(h.Samples)-1]
		if !snap.AsOf.Before(last.End) {
			last.Covered = snap.coversInterval(last.Start, last.End)
			h.AwaitingCoverage = false
		}
	}
	if !h.Anchor.Start.IsZero() {
		elapsed := at.Sub(h.Anchor.Start)
		if elapsed < workloadInterval*95/100 {
			return
		}
		if elapsed <= 2*workloadInterval && h.Anchor.StartRemaining > 0 && remaining > 0 && remaining <= h.Anchor.StartRemaining {
			v := h.Anchor
			v.End = at
			v.EndRemaining = remaining
			h.AwaitingCoverage = v.Covered && snap.AsOf.Before(at)
			v.Covered = v.Covered && snap.coversInterval(v.Start, v.End)
			h.Samples = append(h.Samples, v)
			if len(h.Samples) > 96 {
				h.Samples = slices.Clone(h.Samples[len(h.Samples)-96:])
			}
		}
	}
	c := snap.classAt(key, at)
	h.Anchor = WorkloadForecastSample{Start: at, StartRemaining: remaining, Class: c, BaselineRate: ws.EWMARatePctPerS}
	// A recent-rate baseline must exist at cutoff for comparing alternatives.
	if ws.Recent != nil && ws.Recent.SampleAtUnix-ws.Recent.StartedAtUnix >= recentWarmupSeconds && at.Unix()-ws.Recent.SampleAtUnix <= recentFreshSeconds && w.ResetAtUnix == ws.LastResetAtUnix {
		h.Anchor.BaselineRate = ws.Recent.RatePctPerS
		h.Anchor.Covered = c != ""
	}
}

func (ws *WindowState) LastRemainingPctAsFloat() float64 {
	if ws.LastRemainingPctExact != nil {
		return *ws.LastRemainingPctExact
	}
	return float64(ws.LastRemainingPct)
}

func (s *Store) workloadSamples(key BurnRateKey, now time.Time) *workloadSampleHistory {
	if s == nil {
		return nil
	}
	state, err := s.load()
	if err != nil {
		return nil
	}
	a := state.Accounts[key.ProviderID+"\x00"+key.AccountKey]
	if a == nil {
		return nil
	}
	w := a.Windows[key.Window]
	if w == nil || w.Workload == nil || w.Workload.Epoch <= now.Unix() || w.LastSeenUnix > now.Unix() || now.Unix()-w.LastSeenUnix > recentFreshSeconds {
		return nil
	}
	return w.Workload
}

// OrdinaryWorkloadRate estimates typical own percentage points per second from
// several earlier, non-overlapping weekly quota intervals in the same epoch.
// The recent half-hour is withheld so a current burst does not set both rates.
func (s *Store) OrdinaryWorkloadRate(key BurnRateKey, now time.Time) (float64, bool) {
	h := s.workloadSamples(key, now)
	if h == nil {
		return 0, false
	}
	cutoff := now.Add(-30 * time.Minute)
	var rates []float64
	for _, v := range h.Samples {
		seconds := v.End.Sub(v.Start).Seconds()
		if seconds > 0 && !v.End.After(cutoff) && v.Start.After(now.Add(-24*time.Hour)) {
			rates = append(rates, (v.StartRemaining-v.EndRemaining)/seconds)
		}
	}
	if len(rates) < 3 {
		return 0, false
	}
	slices.Sort(rates)
	mid := len(rates) / 2
	if len(rates)%2 != 0 {
		return rates[mid], true
	}
	return (rates[mid-1] + rates[mid]) / 2, true
}

// PlanningWorkloadRate returns an independently validated rate in own points
// per second for the current class and the next short observation interval.
func (s *Store) PlanningWorkloadRate(key BurnRateKey, now time.Time, baseline float64) (float64, bool) {
	h := s.workloadSamples(key, now)
	if h == nil {
		return baseline, false
	}
	snap, err := s.ReadWorkload(now)
	if err != nil {
		return baseline, false
	}
	if forecast := h.forecast(snap, now, baseline); forecast != nil {
		return forecast.Rate, true
	}
	return baseline, false
}

// forecast operates on the account's quota history and the one workload
// snapshot shared by the reporting or planning batch.
func (h *workloadSampleHistory) forecast(snap WorkloadSnapshot, now time.Time, baseline float64) *quota.WorkloadForecast {
	if h == nil || h.Epoch <= now.Unix() {
		return nil
	}
	class := snap.classAt(h.Route, now)
	if class == "" {
		return nil
	}
	estimate := CalibrateWorkloadForecast(h.Samples, now, class, workloadInterval, baseline, true)
	if !estimate.Applied {
		return nil
	}
	until := now.Add(workloadInterval)
	if refill := time.Unix(h.Epoch, 0).UTC(); refill.Before(until) {
		until = refill
	}
	return &quota.WorkloadForecast{Rate: estimate.RatePctPerS, Until: until}
}
