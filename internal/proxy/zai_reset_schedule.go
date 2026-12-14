package proxy

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/jacobcxdev/cq/internal/desktopnotify"
	"github.com/jacobcxdev/cq/internal/fsutil"
	"github.com/jacobcxdev/cq/internal/history"
	zaiprov "github.com/jacobcxdev/cq/internal/provider/zai"
	"github.com/jacobcxdev/cq/internal/quota"
)

// ZAIResetScheduleEntry binds one accepted date to one account and exact card.
// It never contains credentials, and terminal entries remain inspectable.
type ZAIResetScheduleEntry struct {
	ID            string     `json:"id"`
	AccountID     string     `json:"account_id"`
	CreditID      string     `json:"credit_id"`
	Window        string     `json:"window"`
	Adaptive      bool       `json:"adaptive,omitempty"`
	At            time.Time  `json:"scheduled_at"`
	ExpiresAt     *time.Time `json:"expires_at,omitempty"`
	NextAttemptAt *time.Time `json:"next_attempt_at,omitempty"`
	State         string     `json:"state"`
	LastError     string     `json:"last_error,omitempty"`
}

type ZAIResetScheduleState struct {
	SchemaVersion   int                     `json:"schema_version"`
	Enabled         bool                    `json:"enabled"`
	Adaptive        bool                    `json:"adaptive,omitempty"`
	AdaptivePlan    *ZAIAdaptiveResetPlan   `json:"adaptive_plan,omitempty"`
	Entries         []ZAIResetScheduleEntry `json:"entries"`
	AdaptiveEntries []ZAIResetScheduleEntry `json:"adaptive_entries,omitempty"`
}

// Keep adaptive claims in their own field so older CQ versions cannot
// interpret them as approved fixed entries.
func (state *ZAIResetScheduleState) executionEntries() []*ZAIResetScheduleEntry {
	entries := make([]*ZAIResetScheduleEntry, 0, len(state.Entries)+len(state.AdaptiveEntries))
	for i := range state.Entries {
		entries = append(entries, &state.Entries[i])
	}
	for i := range state.AdaptiveEntries {
		entries = append(entries, &state.AdaptiveEntries[i])
	}
	return entries
}

type ZAIResetScheduleStore struct {
	FS   fsutil.FileSystem
	Path string
}

func (s *ZAIResetScheduleStore) Load() (ZAIResetScheduleState, error) {
	state := ZAIResetScheduleState{SchemaVersion: 1, Entries: []ZAIResetScheduleEntry{}}
	if s == nil || s.FS == nil || s.Path == "" {
		return state, errors.New("Z.ai reset schedule unavailable")
	}
	data, err := s.FS.ReadFile(s.Path)
	if errors.Is(err, os.ErrNotExist) {
		return state, nil
	}
	if err != nil {
		return state, errors.New("read Z.ai reset schedule")
	}
	if len(data) > 1<<20 || json.Unmarshal(data, &state) != nil || state.SchemaVersion != 1 || state.Entries == nil {
		return ZAIResetScheduleState{}, errors.New("invalid Z.ai reset schedule")
	}
	for _, entry := range state.Entries {
		if entry.Adaptive {
			return ZAIResetScheduleState{}, errors.New("invalid Z.ai reset schedule")
		}
	}
	for _, entry := range state.AdaptiveEntries {
		if !entry.Adaptive {
			return ZAIResetScheduleState{}, errors.New("invalid Z.ai reset schedule")
		}
	}
	seen := make(map[string]bool)
	cards := make(map[string]bool)
	for _, entry := range state.executionEntries() {
		key := entry.AccountID + "\x00" + entry.CreditID
		if !validZAIResetScheduleEntry(*entry) || seen[entry.ID] || cards[key] {
			return ZAIResetScheduleState{}, errors.New("invalid Z.ai reset schedule")
		}
		seen[entry.ID], cards[key] = true, true
	}
	return state, nil
}

func validZAIResetScheduleEntry(entry ZAIResetScheduleEntry) bool {
	if !zaiPrimerAccountID(entry.AccountID) || !safeZAIResetScheduleText(entry.ID, 80) || !safeZAIResetScheduleText(entry.CreditID, 300) || entry.At.IsZero() || (entry.Window != "5h" && entry.Window != "7d") || !strings.HasPrefix(entry.CreditID, entry.Window+":") {
		return false
	}
	if entry.ExpiresAt != nil && !entry.At.Before(*entry.ExpiresAt) {
		return false
	}
	switch entry.State {
	case "pending", "running", "accepted", "rejected", "ambiguous", "unavailable", "cancelled":
		return len(entry.LastError) <= 160
	}
	return false
}

func safeZAIResetScheduleText(value string, limit int) bool {
	if value == "" || len(value) > limit || value != strings.TrimSpace(value) {
		return false
	}
	for _, r := range value {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

func (s *ZAIResetScheduleStore) save(state ZAIResetScheduleState) error {
	data, err := json.Marshal(state)
	if err != nil || fsutil.SecureAtomicWrite(s.FS, s.Path, append(data, '\n')) != nil {
		return errors.New("save Z.ai reset schedule")
	}
	return nil
}

func (s *ZAIResetScheduleStore) change(change func(*ZAIResetScheduleState) error) (ZAIResetScheduleState, error) {
	if err := fsutil.EnsureSecureDirectory(s.FS, filepath.Dir(s.Path)); err != nil {
		return ZAIResetScheduleState{}, errors.New("prepare Z.ai reset schedule directory")
	}
	lock, err := fsutil.AcquireExclusiveLock(s.FS, s.Path+".lock")
	if err != nil {
		return ZAIResetScheduleState{}, errors.New("Z.ai reset schedule busy or storage unavailable")
	}
	defer lock.Close()
	state, err := s.Load()
	if err != nil {
		return state, err
	}
	if err := change(&state); err != nil {
		return state, err
	}
	return state, s.save(state)
}

func (s *ZAIResetScheduleStore) Add(accountID string, credit zaiprov.ResetCredit, at, now time.Time, acceptedEnabled bool) (ZAIResetScheduleState, error) {
	entry := ZAIResetScheduleEntry{ID: rand.Text(), AccountID: accountID, CreditID: credit.ID, Window: credit.Window, At: at.UTC(), ExpiresAt: credit.ExpiresAt, State: "pending"}
	if !credit.Available || !at.After(now) || !validZAIResetScheduleEntry(entry) {
		return ZAIResetScheduleState{}, errors.New("Z.ai reset schedule needs an available card and a future date before expiry")
	}
	return s.change(func(state *ZAIResetScheduleState) error {
		if state.Enabled && !acceptedEnabled {
			return errors.New("Z.ai reset schedule is enabled; confirm the new entry")
		}
		for i, prior := range state.AdaptiveEntries {
			if prior.AccountID == accountID && prior.CreditID == credit.ID && prior.State == "pending" {
				state.AdaptiveEntries = slices.Delete(state.AdaptiveEntries, i, i+1)
				break
			}
		}
		for _, existing := range state.executionEntries() {
			if existing.AccountID == accountID && existing.CreditID == credit.ID {
				return errors.New("Z.ai reset card already has a schedule entry")
			}
		}
		state.Entries = append(state.Entries, entry)
		state.AdaptivePlan = nil
		return nil
	})
}

func (s *ZAIResetScheduleStore) SetEnabled(enabled bool) (ZAIResetScheduleState, error) {
	return s.change(func(state *ZAIResetScheduleState) error {
		state.Enabled = enabled
		if !enabled {
			state.AdaptivePlan = nil
		}
		return nil
	})
}

// EnableReviewed binds confirmation to the exact displayed entries. A card
// added while a user considers the prompt must not become enabled unseen.
func (s *ZAIResetScheduleStore) EnableReviewed(reviewed ZAIResetScheduleState) (ZAIResetScheduleState, error) {
	return s.EnableReviewedMode(reviewed, false)
}

func (s *ZAIResetScheduleStore) EnableReviewedMode(reviewed ZAIResetScheduleState, adaptive bool) (ZAIResetScheduleState, error) {
	return s.change(func(state *ZAIResetScheduleState) error {
		// Polling may update the display snapshot while the prompt is open.
		// Only control settings and exact entries are inputs to consent.
		if state.SchemaVersion != reviewed.SchemaVersion || state.Enabled != reviewed.Enabled || state.Adaptive != reviewed.Adaptive || !reflect.DeepEqual(state.Entries, reviewed.Entries) {
			return errors.New("Z.ai reset schedule changed during review; inspect it and enable again")
		}
		state.Enabled = true
		state.Adaptive = adaptive
		state.AdaptivePlan = nil
		return nil
	})
}

func (s *ZAIResetScheduleStore) Remove(id string) (ZAIResetScheduleState, error) {
	return s.change(func(state *ZAIResetScheduleState) error {
		for _, entry := range state.executionEntries() {
			if entry.ID != id {
				continue
			}
			if entry.State != "pending" {
				return errors.New("only a pending Z.ai reset entry can be cancelled")
			}
			entry.State = "cancelled"
			state.AdaptivePlan = nil
			return nil
		}
		return errors.New("Z.ai reset schedule entry not found")
	})
}

func (s *ZAIResetScheduleStore) Cancel() (ZAIResetScheduleState, error) {
	return s.change(func(state *ZAIResetScheduleState) error {
		state.Enabled = false
		state.AdaptivePlan = nil
		for _, entry := range state.executionEntries() {
			if entry.State == "pending" {
				entry.State = "cancelled"
			}
		}
		return nil
	})
}

type ZAIResetScheduler struct {
	Store              *ZAIResetScheduleStore
	Accounts           func() ([]zaiprov.Account, error)
	Executor           zaiprov.ResetExecutor
	OnError            func(error)
	Notify             func(context.Context, desktopnotify.Event)
	Invalidate         func()
	HoldDuringPeak     func() bool
	ReadUsageEstimates func(map[string][]quota.Result, int64) (history.RateEstimates, error)

	routingRates zaiRoutingRates
	runMu        sync.Mutex
	mu           sync.Mutex
	lastError    string
}

func NewZAIResetScheduler(fsys fsutil.FileSystem, stateDir string, accounts func() ([]zaiprov.Account, error), executor zaiprov.ResetExecutor) (*ZAIResetScheduler, error) {
	if fsys == nil || stateDir == "" || accounts == nil {
		return nil, errors.New("Z.ai reset scheduler dependencies unavailable")
	}
	scheduler := &ZAIResetScheduler{Store: &ZAIResetScheduleStore{FS: fsys, Path: filepath.Join(stateDir, "zai-reset-schedule.json")}, Accounts: accounts, Executor: executor}
	if _, err := scheduler.Store.Load(); err != nil {
		return nil, err
	}
	return scheduler, nil
}

type ZAIResetSchedulerHealth struct {
	State     ZAIResetScheduleState `json:"schedule"`
	LastError string                `json:"last_error,omitempty"`
}

func (s *ZAIResetScheduler) Health() ZAIResetSchedulerHealth {
	if s == nil || s.Store == nil {
		return ZAIResetSchedulerHealth{LastError: "unavailable"}
	}
	state, err := s.Store.Load()
	s.mu.Lock()
	defer s.mu.Unlock()
	health := ZAIResetSchedulerHealth{State: state, LastError: s.lastError}
	if err != nil {
		health.LastError = "read_schedule_failed"
	}
	return health
}

// Run reloads the disabled-by-default schedule. Controls apply without restart.
func (s *ZAIResetScheduler) Run(ctx context.Context) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := s.RunOnce(ctx, time.Now()); err != nil && ctx.Err() == nil && s.OnError != nil {
			s.OnError(err)
		}
		timer := time.NewTimer(15 * time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

// RunOnce serialises workers and persists the dispatch claim before execution.
// A stale running claim is ambiguous and is never sent automatically again.
func (s *ZAIResetScheduler) RunOnce(ctx context.Context, now time.Time) (runErr error) {
	if s == nil || s.Store == nil || s.Accounts == nil {
		return errors.New("Z.ai reset scheduler unavailable")
	}
	s.runMu.Lock()
	defer s.runMu.Unlock()
	defer func() {
		if recover() != nil {
			runErr = errors.New("Z.ai reset scheduler failed")
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		s.lastError = ""
		if runErr != nil {
			s.lastError = "execution_failed"
		}
	}()
	state, err := s.Store.Load()
	if err != nil || !state.Enabled {
		return err
	}
	var observations map[string]zaiAdaptiveObservation
	if zaiAdaptiveRefreshDue(state, now) {
		accounts, err := s.Accounts()
		if err != nil {
			return errors.New("read Z.ai scheduled reset accounts")
		}
		observations, err = s.observeAdaptive(ctx, accounts, now)
		if err != nil {
			return err
		}
	}
	var notifications []desktopnotify.Event
	defer func() {
		for _, event := range notifications {
			s.Notify(ctx, event)
		}
	}()
	lock, err := fsutil.AcquireExclusiveLock(s.Store.FS, s.Store.Path+".lock")
	if errors.Is(err, fsutil.ErrExclusiveLockHeld) {
		return nil
	}
	if err != nil {
		return errors.New("lock Z.ai reset schedule")
	}
	defer lock.Close()
	state, err = s.Store.Load()
	if err != nil || !state.Enabled {
		return err
	}
	accounts, err := s.Accounts()
	if err != nil {
		return errors.New("read Z.ai scheduled reset accounts")
	}
	byID := make(map[string]zaiprov.Account, len(accounts))
	for _, account := range accounts {
		byID[account.ID] = account
	}
	var failures []error
	due, err := s.planAdaptive(&state, accounts, observations, now)
	if err != nil {
		return err
	}
	for _, entry := range state.executionEntries() {
		if err := ctx.Err(); err != nil {
			return err
		}
		if entry.State == "running" {
			entry.State, entry.LastError = "ambiguous", "previous_execution_unresolved"
			if err := s.Store.save(state); err != nil {
				return err
			}
			continue
		}
		waiting := entry.At.After(now) || entry.NextAttemptAt != nil && entry.NextAttemptAt.After(now)
		if entry.State != "pending" || !entry.Adaptive && waiting {
			continue
		}
		account, exists := byID[entry.AccountID]
		if !exists || entry.ExpiresAt != nil && !entry.ExpiresAt.After(now) {
			entry.State, entry.LastError = "unavailable", "account_or_card_unavailable"
			entry.NextAttemptAt = nil
			if err := s.Store.save(state); err != nil {
				return err
			}
			continue
		}
		if waiting || entry.Adaptive && due[entry.AccountID] != entry.CreditID {
			continue
		}
		entry.State, entry.LastError = "running", ""
		if err := s.Store.save(state); err != nil {
			return err
		}
		result, err := s.execute(ctx, account, *entry)
		entry.NextAttemptAt = nil
		if err == nil && result.Accepted {
			entry.State = "accepted"
			state.AdaptivePlan = nil
			if s.Notify != nil && !result.AlreadyAccepted {
				notifications = append(notifications, ZAIResetCreditAppliedEvent(account, result.Window, result.CreditID))
			}
			if s.Invalidate != nil {
				s.Invalidate()
			}
		} else if err != nil && !result.Dispatched {
			// The shared executor proves that no reset POST began. Transient
			// inventory reads or manual-operation locks may recover safely.
			entry.State, entry.LastError = "pending", "pre_dispatch_failed"
			next := now.Add(5 * time.Minute)
			entry.NextAttemptAt = &next
			if errors.Is(err, errZAIAdaptiveQuotaChanged) {
				entry.State, entry.LastError, entry.NextAttemptAt = "pending", "", nil
			} else {
				failures = append(failures, errors.New("Z.ai scheduled reset deferred before dispatch"))
			}
			if entry.Adaptive {
				state.AdaptivePlan = nil
			}
		} else {
			entry.State, entry.LastError = "ambiguous", "reset_outcome_unresolved"
			state.AdaptivePlan = nil
			var resetErr *zaiprov.ResetError
			if errors.As(err, &resetErr) && !resetErr.Ambiguous {
				entry.State, entry.LastError = "rejected", "reset_rejected"
			}
			failures = append(failures, errors.New("Z.ai scheduled reset failed; inspect schedule status"))
		}
		if err := s.Store.save(state); err != nil {
			return err
		}
	}
	return errors.Join(failures...)
}

func (s *ZAIResetScheduler) execute(ctx context.Context, account zaiprov.Account, entry ZAIResetScheduleEntry) (result zaiprov.ResetUseResult, err error) {
	defer func() {
		if recover() != nil {
			result.Dispatched = true
			err = errors.New("Z.ai scheduled reset failed")
		}
	}()
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	if entry.Adaptive {
		return s.Executor.UseAdaptive(ctx, account, entry.Window, entry.CreditID, s.checkAdaptiveQuota)
	}
	return s.Executor.UseScheduled(ctx, account, entry.Window, entry.CreditID)
}
