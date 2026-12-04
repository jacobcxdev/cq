package history

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	workloadInterval  = 5 * time.Minute
	workloadFreshness = 2 * time.Minute
	workloadRetention = 7 * 24 * time.Hour
)

// WorkloadTurn contains routing and activity metadata. Session and Turn are
// short-lived correlation keys and are never part of the on-disk schema.
type WorkloadTurn struct {
	Provider, Model, Pool, Account, Effort, Speed, Kind, Session, Turn string
	EligibleAccounts                                                   []string
}

type WorkloadClass struct {
	Provider       string              `json:"provider"`
	Model          string              `json:"model,omitempty"`
	Pool           string              `json:"pool,omitempty"`
	Account        string              `json:"account,omitempty"`
	Effort         string              `json:"requested_effort,omitempty"`
	Speed          string              `json:"requested_speed,omitempty"`
	ConfirmedSpeed string              `json:"confirmed_speed,omitempty"`
	Kind           string              `json:"kind,omitempty"`
	Eligibility    workloadEligibility `json:"eligible_accounts,omitempty"`
}

type WorkloadClassBucket struct {
	WorkloadClass
	Demand   uint64 `json:"demand,omitempty"`
	Served   uint64 `json:"served,omitempty"`
	Blocked  uint64 `json:"blocked,omitempty"`
	Failed   uint64 `json:"failed,omitempty"`
	ActiveMS int64  `json:"active_ms,omitempty"`
}

type WorkloadBucket struct {
	ObservedFrom    time.Time             `json:"observed_from,omitempty"`
	Start           time.Time             `json:"start"`
	Through         time.Time             `json:"through"`
	ActiveTurnMS    int64                 `json:"active_turn_ms"`
	ActiveSessionMS int64                 `json:"active_session_ms"`
	ActiveTurns     int                   `json:"active_turns"`
	ActiveSessions  int                   `json:"active_sessions"`
	Classes         []WorkloadClassBucket `json:"classes,omitempty"`
}

type WorkloadSnapshot struct {
	AsOf           time.Time        `json:"as_of,omitempty"`
	Coverage       string           `json:"coverage"`
	ActiveSessions int              `json:"active_sessions"`
	ActiveTurns    int              `json:"active_turns"`
	Buckets        []WorkloadBucket `json:"buckets,omitempty"`
}

type workloadIdentity struct{ session, turn, kind string }
type activeWorkload struct {
	class WorkloadClass
	id    workloadIdentity
}

type WorkloadRecorder struct {
	mu        sync.Mutex
	flushMu   sync.Mutex
	store     *Store
	writer    string
	last      time.Time
	lastPrune time.Time
	sequence  uint64
	active    map[uint64]activeWorkload
	seen      map[workloadIdentity]time.Time
	dirty     map[int64]*WorkloadBucket
}

func (s *Store) workloadDir() string { return filepath.Join(s.dir, "workload-v1") }

func (s *Store) NewWorkloadRecorder(now time.Time) *WorkloadRecorder {
	return &WorkloadRecorder{store: s, writer: rand.Text(), last: now.UTC(), active: make(map[uint64]activeWorkload),
		seen: make(map[workloadIdentity]time.Time), dirty: make(map[int64]*WorkloadBucket)}
}

func (r *WorkloadRecorder) bucket(at time.Time) *WorkloadBucket {
	start := at.UTC().Truncate(workloadInterval)
	b := r.dirty[start.Unix()]
	if b == nil {
		b = &WorkloadBucket{Start: start, ObservedFrom: at.UTC()}
		r.dirty[start.Unix()] = b
	}
	return b
}

func workloadField(s string) string {
	if len(s) > 160 || strings.ContainsAny(s, "\x00\r\n\t") {
		return ""
	}
	return s
}

func (b *WorkloadBucket) class(c WorkloadClass) *WorkloadClassBucket {
	// A caller may supply many model names; bound diagnostic cardinality.
	if len(b.Classes) >= 128 {
		for i := range b.Classes {
			if b.Classes[i].WorkloadClass == c {
				return &b.Classes[i]
			}
		}
		c = WorkloadClass{Provider: "unknown"}
	}
	for i := range b.Classes {
		if b.Classes[i].WorkloadClass == c {
			return &b.Classes[i]
		}
	}
	b.Classes = append(b.Classes, WorkloadClassBucket{WorkloadClass: c})
	return &b.Classes[len(b.Classes)-1]
}

func (r *WorkloadRecorder) counts() (int, int) {
	sessions := make(map[string]bool)
	turns := make(map[workloadIdentity]bool)
	unknown := 0
	for _, a := range r.active {
		if a.id.session != "" {
			sessions[a.id.session] = true
		}
		if a.id.turn == "" {
			unknown++
		} else {
			turns[a.id] = true
		}
	}
	return len(turns) + unknown, len(sessions)
}

func (r *WorkloadRecorder) advance(now time.Time) {
	now = now.UTC()
	if now.Before(r.last) {
		return
	}
	// A long host sleep has no intermediate observations.
	if now.Sub(r.last) > 2*workloadInterval {
		r.last = now
	}
	n, s := r.counts()
	for r.last.Before(now) {
		b := r.bucket(r.last)
		end := b.Start.Add(workloadInterval)
		if now.Before(end) {
			end = now
		}
		ms := end.Sub(r.last).Milliseconds()
		b.ActiveTurnMS += ms * int64(n)
		b.ActiveSessionMS += ms * int64(s)
		for _, a := range r.active {
			b.class(a.class).ActiveMS += ms
		}
		b.ActiveTurns = n
		b.ActiveSessions = s
		b.Through = end
		r.last = end
	}
}

func (r *WorkloadRecorder) Start(now time.Time, turn WorkloadTurn) uint64 {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.advance(now)
	r.sequence++
	id := workloadIdentity{turn.Session, turn.Turn, workloadField(turn.Kind)}
	c := WorkloadClass{Provider: workloadField(turn.Provider), Model: workloadField(turn.Model), Pool: workloadField(turn.Pool), Account: workloadField(turn.Account), Effort: workloadField(turn.Effort), Speed: workloadField(turn.Speed), Kind: workloadField(turn.Kind), Eligibility: newWorkloadEligibility(turn.EligibleAccounts)}
	if c.Provider == "" {
		c.Provider = "unknown"
	}
	b := r.bucket(r.last)
	last, seen := r.seen[id]
	if id.turn == "" || !seen || last.Before(r.last.Add(-time.Hour)) {
		b.class(c).Demand++
	}
	if id.turn != "" {
		r.seen[id] = r.last
	}
	r.active[r.sequence] = activeWorkload{class: c, id: id}
	return r.sequence
}

// ConfirmSpeed records an upstream service tier from the moment the proxy
// observes it. An earlier requested tier remains a separate observation.
func (r *WorkloadRecorder) ConfirmSpeed(now time.Time, handle uint64, tier string) {
	tier = workloadField(tier)
	if r == nil || tier == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	a, ok := r.active[handle]
	if !ok || a.class.ConfirmedSpeed == tier {
		return
	}
	r.advance(now)
	a.class.ConfirmedSpeed = tier
	r.active[handle] = a
}

func (r *WorkloadRecorder) Finish(now time.Time, handle uint64, outcome string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	a, ok := r.active[handle]
	if !ok {
		return
	}
	r.advance(now)
	c := r.bucket(r.last).class(a.class)
	switch outcome {
	case "served":
		c.Served++
	case "blocked":
		c.Blocked++
	default:
		c.Failed++
	}
	delete(r.active, handle)
}

// Flush publishes only short aggregate buckets. Writers have separate names
// during a graceful worker handover, so a draining worker cannot overwrite
// its successor. Incomplete temporary writes are invisible to readers.
func (r *WorkloadRecorder) Flush(now time.Time) error {
	if r == nil {
		return nil
	}
	r.flushMu.Lock()
	defer r.flushMu.Unlock()
	r.mu.Lock()
	r.advance(now)
	b := r.bucket(r.last)
	b.Through = r.last
	b.ActiveTurns, b.ActiveSessions = r.counts()
	pending := make([]WorkloadBucket, 0, len(r.dirty))
	for k, p := range r.dirty {
		if p.Start.Before(now.Add(-workloadRetention)) {
			delete(r.dirty, k)
			continue
		}
		v := *p
		v.Classes = append([]WorkloadClassBucket(nil), p.Classes...)
		pending = append(pending, v)
	}
	for k, seen := range r.seen {
		if seen.Before(now.Add(-time.Hour)) {
			delete(r.seen, k)
		}
	}
	r.mu.Unlock()
	dir := r.store.workloadDir()
	if err := r.store.fs.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	for _, v := range pending {
		data, err := json.Marshal(v)
		if err != nil {
			return err
		}
		path := filepath.Join(dir, fmt.Sprintf("%d-%s.json", v.Start.Unix(), r.writer))
		if err := r.store.fs.WriteFile(path+".tmp", data, 0o600); err != nil {
			return err
		}
		if err := r.store.fs.Rename(path+".tmp", path); err != nil {
			_ = r.store.fs.Remove(path + ".tmp")
			return err
		}
		if v.Start.Before(b.Start) {
			r.mu.Lock()
			delete(r.dirty, v.Start.Unix())
			r.mu.Unlock()
		}
	}
	if r.lastPrune.IsZero() || now.Sub(r.lastPrune) >= time.Hour {
		files, err := r.store.fs.ReadDir(dir)
		if err != nil {
			return err
		}
		for _, file := range files {
			at, _, ok := workloadFilename(file.Name())
			if ok && at.Before(now.Add(-workloadRetention)) {
				if err := r.store.fs.Remove(filepath.Join(dir, file.Name())); err != nil && !errors.Is(err, os.ErrNotExist) {
					return err
				}
			}
		}
		r.lastPrune = now
	}
	return nil
}

func workloadFilename(name string) (time.Time, string, bool) {
	prefix, writer, ok := strings.Cut(name, "-")
	if !ok || !strings.HasSuffix(writer, ".json") {
		return time.Time{}, "", false
	}
	epoch, err := strconv.ParseInt(prefix, 10, 64)
	return time.Unix(epoch, 0).UTC(), writer, err == nil
}

func (s *Store) ReadWorkload(now time.Time) (WorkloadSnapshot, error) {
	out := WorkloadSnapshot{Coverage: "unknown"}
	dir := s.workloadDir()
	files, err := s.fs.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	latest := make(map[string]WorkloadBucket)
	first := now.UTC().Truncate(workloadInterval).Add(-30 * time.Minute)
	for _, f := range files {
		start, writer, ok := workloadFilename(f.Name())
		if !ok || start.After(now) || start.Before(first) {
			continue
		}
		data, err := s.fs.ReadFile(filepath.Join(dir, f.Name()))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return out, err
		}
		var b WorkloadBucket
		if json.Unmarshal(data, &b) != nil || !b.Start.Equal(start) || b.Through.Before(start) || b.Through.After(now) || b.Through.After(start.Add(workloadInterval)) {
			continue
		}
		out.Buckets = append(out.Buckets, b)
		if prev, ok := latest[writer]; !ok || b.Through.After(prev.Through) || b.Through.Equal(prev.Through) && b.Start.After(prev.Start) {
			latest[writer] = b
		}
	}
	sort.SliceStable(out.Buckets, func(i, j int) bool { return out.Buckets[i].Start.Before(out.Buckets[j].Start) })
	for _, b := range latest {
		if b.Through.After(out.AsOf) {
			out.AsOf = b.Through
		}
		if now.Sub(b.Through) <= workloadFreshness {
			out.Coverage = "local_proxy"
			out.ActiveSessions += b.ActiveSessions
			out.ActiveTurns += b.ActiveTurns
		}
	}
	return out, nil
}
