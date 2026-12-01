package codex

import (
	"testing"
	"time"
)

func TestResetAutomationNextResetAccount(t *testing.T) {
	now := time.Unix(1800000000, 0)
	earlier, later := now.Add(time.Minute), now.Add(2*time.Minute)
	last, next := now.Add(-time.Minute), now.Add(4*time.Minute)
	expired := now.Add(-time.Second)
	base := ResetAutomationState{
		Enabled: true, Mode: ResetAutomationAdaptive, PlanValid: true,
		LastReplanAt: &last, NextReplanAt: &next,
		Entries: []ResetAutomationEntry{
			{AccountKey: "other", At: &later, State: ResetAutomationPending},
			{AccountKey: "system", At: &earlier, State: ResetAutomationPending},
		},
	}
	for _, test := range []struct {
		name string
		edit func(*ResetAutomationState)
		want AccountKey
	}{
		{"earliest", nil, "system"},
		{"stable tie", func(s *ResetAutomationState) { s.Entries[0].At = &earlier }, "other"},
		{"disabled", func(s *ResetAutomationState) { s.Enabled = false }, ""},
		{"invalid adaptive", func(s *ResetAutomationState) { s.PlanValid = false }, ""},
		{"stale adaptive", func(s *ResetAutomationState) { s.NextReplanAt = &expired }, ""},
		{"old forecast with distant retry", func(s *ResetAutomationState) {
			old, distant := now.Add(-time.Hour), now.Add(time.Hour)
			s.LastReplanAt, s.NextReplanAt = &old, &distant
		}, ""},
		{"future observation", func(s *ResetAutomationState) { s.LastReplanAt = &later }, ""},
		{"missing observation", func(s *ResetAutomationState) { s.LastReplanAt = nil }, ""},
		{"fixed needs no forecast", func(s *ResetAutomationState) {
			s.Mode = ResetAutomationFixed
			s.PlanValid = false
			s.LastReplanAt = nil
			s.NextReplanAt = nil
		}, "system"},
		{"running blocks", func(s *ResetAutomationState) { s.Entries[0].State = ResetAutomationRunning }, ""},
		{"retrying blocks", func(s *ResetAutomationState) { s.Entries[0].State = ResetAutomationRetrying }, ""},
		{"quota recovery claim blocks", func(s *ResetAutomationState) {
			s.Entries[0].State = ResetAutomationBlocked
			s.Entries[0].Source = "quota_recovery:adaptive"
		}, ""},
		{"completed ignored", func(s *ResetAutomationState) { s.Entries[1].State = ResetAutomationCompleted }, "other"},
		{"expired ignored", func(s *ResetAutomationState) { s.Entries[1].ExpiresAt = &expired }, "other"},
		{"undated ignored", func(s *ResetAutomationState) { s.Entries[1].At = nil }, "other"},
		{"blocked first is a barrier", func(s *ResetAutomationState) { s.Entries[1].State = ResetAutomationBlocked }, ""},
		{"blocked other cannot be skipped", func(s *ResetAutomationState) {
			s.Mode = ResetAutomationFixed
			s.Entries[0].State = ResetAutomationBlocked
			s.Entries[0].At = &expired
			s.Entries[0].NextAttemptAt = &expired
		}, ""},
		{"pending retry cannot be promised", func(s *ResetAutomationState) { s.Entries[1].NextAttemptAt = &later }, ""},
		{"no accepted entries", func(s *ResetAutomationState) { s.Entries = nil }, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			state := base
			state.Entries = append([]ResetAutomationEntry(nil), base.Entries...)
			if test.edit != nil {
				test.edit(&state)
			}
			got, ok := state.NextResetAccount(now)
			if got != test.want || ok != (test.want != "") {
				t.Fatalf("next = %q, %t; want %q", got, ok, test.want)
			}
		})
	}
}

func TestAdaptiveCreditExpiryExcludesQuotaRecoveryAccount(t *testing.T) {
	now := time.Unix(1800000000, 0)
	next, at, expiry := now.Add(5*time.Minute), now.Add(time.Hour), now.Add(2*time.Hour)
	state := ResetAutomationState{
		Enabled: true, Mode: ResetAutomationAdaptive, PlanValid: true, LastReplanAt: &now, NextReplanAt: &next,
		Entries: []ResetAutomationEntry{
			{AccountKey: "claimed", At: &at, ExpiresAt: &expiry, State: ResetAutomationBlocked, Source: "quota_recovery:adaptive"},
			{AccountKey: "claimed", At: &at, ExpiresAt: &expiry, State: ResetAutomationPending},
			{AccountKey: "other", At: &at, ExpiresAt: &expiry, State: ResetAutomationPending},
		},
	}
	got := state.AdaptiveCreditExpiries(now)
	if len(got) != 1 || !got["other"].Equal(expiry) {
		t.Fatalf("expiry priority = %v, want only unrelated account", got)
	}
}

func TestAnnouncedResetKeepsOnlyExpiringCreditsInCurrentRoutingPriority(t *testing.T) {
	now := time.Date(2026, 12, 1, 19, 0, 0, 0, time.UTC)
	announcement := now.Add(5 * time.Hour)
	pin, early, late := announcement.Add(time.Hour), now.Add(30*time.Minute), announcement.Add(2*time.Hour)
	replan := now.Add(5 * time.Minute)
	state := ResetAutomationState{
		Enabled: true, Mode: ResetAutomationAdaptive, PlanValid: true, LastReplanAt: &now, NextReplanAt: &replan,
		Entries: []ResetAutomationEntry{
			{AccountKey: "later-pin", At: &pin, ExpiresAt: &late, Pinned: true, State: ResetAutomationPending},
			{AccountKey: "untimed", ExpiresAt: &late, State: ResetAutomationPending, LastError: "not_yet_useful"},
			{AccountKey: "expiring", At: &early, ExpiresAt: &announcement, State: ResetAutomationPending},
		},
	}
	projected := state.WithAnnouncedReset(now, announcement)
	if key, ok := projected.NextResetAccount(now); !ok || key != "expiring" {
		t.Fatalf("reserve authority = %q, %v, want expiring credit", key, ok)
	}
	if got := projected.AdaptiveCreditExpiries(now); len(got) != 1 || !got["expiring"].Equal(announcement) {
		t.Fatalf("routing priority = %v, want only expiring credit", got)
	}
	if got := projected.Entries[0].At; got == nil || !got.Equal(pin) {
		t.Fatalf("post-announcement pin disappeared: %v", got)
	}
	projected.Entries[2].State = ResetAutomationCompleted
	if key, ok := projected.NextResetAccount(now); ok || key != "" {
		t.Fatalf("post-announcement pin released the reserve before the free refill: %q", key)
	}
}
