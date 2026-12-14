package proxy

import (
	"context"
	"fmt"
	"time"

	"github.com/jacobcxdev/cq/internal/keyring"
	"github.com/jacobcxdev/cq/internal/quota"
)

// ClaudeDiscoverer abstracts keyring discovery for testability.
type ClaudeDiscoverer func() []keyring.ClaudeOAuth

// ActiveEmailFunc returns the email of the currently active Claude account.
type ActiveEmailFunc func() string

// ClaudeSelector picks the best account for a request.
type ClaudeSelector interface {
	Select(ctx context.Context, exclude ...string) (*keyring.ClaudeOAuth, error)
}

type accountSelector struct {
	discover    ClaudeDiscoverer
	activeEmail ActiveEmailFunc
	quota       QuotaReader
}

// NewAccountSelector creates a ClaudeSelector backed by the given discovery function.
// Select prioritises earlier allowance refills, then remaining quota and active preference.
func NewAccountSelector(discover ClaudeDiscoverer, activeEmail ActiveEmailFunc, quota QuotaReader) ClaudeSelector {
	return &accountSelector{discover: discover, activeEmail: activeEmail, quota: quota}
}

func (s *accountSelector) Select(_ context.Context, exclude ...string) (*keyring.ClaudeOAuth, error) {
	accounts := s.discover()
	if len(accounts) == 0 {
		return nil, fmt.Errorf("no claude accounts available")
	}

	excludeSet := make(map[string]bool, len(exclude))
	for _, e := range exclude {
		excludeSet[e] = true
	}

	var activeEmail string
	if s.activeEmail != nil {
		activeEmail = s.activeEmail()
	}

	now := time.Now()
	var valid, refreshable []claudeCandidate

	for i := range accounts {
		a := &accounts[i]
		if isExcluded(a, excludeSet) || a.AccessToken == "" {
			continue
		}

		if a.ExpiresAt == 0 || a.ExpiresAt > now.UnixMilli() {
			valid = append(valid, s.candidate(a, now))
		} else if a.RefreshToken != "" {
			refreshable = append(refreshable, s.candidate(a, now))
		}
	}

	if len(valid) == 0 {
		valid = refreshable
	}
	if len(valid) == 0 {
		return nil, fmt.Errorf("no claude accounts available")
	}

	// A short-only clock is not comparable to a weekly one. Decide once for
	// the whole group so discovery order cannot change the comparison rule.
	compareDeadlines := true
	var period quota.WindowName
	for _, c := range valid {
		if c.deadline.IsZero() {
			continue
		}
		if period != "" && period != c.period {
			compareDeadlines = false
			break
		}
		period = c.period
	}
	best := valid[0]
	for _, c := range valid[1:] {
		if c.betterThan(best, activeEmail, compareDeadlines) {
			best = c
		}
	}
	result := *best.account
	return &result, nil
}

type claudeCandidate struct {
	account   *keyring.ClaudeOAuth
	remaining int
	deadline  time.Time
	period    quota.WindowName
}

func (s *accountSelector) candidate(a *keyring.ClaudeOAuth, now time.Time) claudeCandidate {
	c := claudeCandidate{account: a, remaining: -1}
	if s.quota == nil {
		return c
	}
	snap, ok := s.quota.Snapshot(acctIdentifier(a))
	if !ok {
		return c
	}
	c.remaining = snap.Result.MinRemainingPct()
	if age := now.Sub(snap.FetchedAt); c.remaining > 0 && age >= 0 && age <= quotaSnapshotMaxAge {
		c.deadline = quota.NaturalSpendDeadline(snap.Result, now, quota.Window7Day, quota.Window5Hour)
		c.period = quota.Window5Hour
		if _, ok := snap.Result.Windows[quota.Window7Day]; ok {
			c.period = quota.Window7Day
		}
	}
	return c
}

func (candidate claudeCandidate) betterThan(current claudeCandidate, activeEmail string, compareDeadlines bool) bool {
	if compareDeadlines && !candidate.deadline.Equal(current.deadline) {
		return quota.SpendDeadlineBefore(candidate.deadline, current.deadline)
	}
	// Unknown quota beats confirmed exhaustion, but never known positive quota.
	if candidate.remaining != current.remaining {
		if candidate.remaining == 0 && current.remaining < 0 {
			return false
		}
		if current.remaining == 0 && candidate.remaining < 0 {
			return true
		}
		return candidate.remaining > current.remaining
	}

	// Active account preference.
	if activeEmail != "" {
		candidateActive := candidate.account.Email == activeEmail
		currentActive := current.account.Email == activeEmail
		if candidateActive != currentActive {
			return candidateActive
		}
	}

	// Latest expiry.
	return candidate.account.ExpiresAt > current.account.ExpiresAt
}

func isExcluded(a *keyring.ClaudeOAuth, excludeSet map[string]bool) bool {
	return (a.Email != "" && excludeSet[a.Email]) ||
		(a.AccountUUID != "" && excludeSet[a.AccountUUID]) ||
		(a.AccessToken != "" && excludeSet[a.AccessToken])
}
