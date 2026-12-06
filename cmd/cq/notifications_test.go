package main

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jacobcxdev/cq/internal/desktopnotify"
	"github.com/jacobcxdev/cq/internal/quota"
)

func TestCQNotificationPollChecksAtStartupAndEveryMinute(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := make(chan time.Time)
		stop := startCQNotificationPoll(t.Context(), time.Minute, func(ctx context.Context, now time.Time) error {
			select {
			case calls <- now:
			case <-ctx.Done():
			}
			return nil
		})
		defer stop()
		first, second := <-calls, <-calls
		if delay := second.Sub(first); delay != time.Minute {
			t.Fatalf("poll interval = %s", delay)
		}
	})
}

func TestCQQuotaNotificationsRequireFreshTransitionsAndObservedRefills(t *testing.T) {
	var tracker cqQuotaNotificationTracker
	now := time.Unix(1_800_000_000, 0)
	refill := now.Add(5 * time.Minute)
	sample := func(at, resetAt time.Time, exact float64, status quota.Status) []desktopnotify.Event {
		return tracker.observe("Codex", "account", quota.Result{
			Email: "example", Status: status, Windows: map[quota.WindowName]quota.Window{
				quota.Window7Day: {RemainingPct: int(exact), RemainingPctExact: &exact, ResetAtUnix: resetAt.Unix()},
			},
		}, at)
	}
	if events := sample(now, refill, .5, quota.StatusOK); len(events) != 0 {
		t.Fatalf("first sample alerted: %+v", events)
	}
	if events := sample(now.Add(time.Minute), refill, 0, quota.StatusError); len(events) != 0 {
		t.Fatalf("error sample alerted: %+v", events)
	}
	exhausted := sample(now.Add(2*time.Minute), refill, 0, quota.StatusExhausted)
	if len(exhausted) != 1 || exhausted[0].Kind != desktopnotify.AccountExhausted {
		t.Fatalf("expected exhaustion event, got %+v", exhausted)
	}
	if events := sample(refill.Add(time.Second), refill, 0, quota.StatusExhausted); len(events) != 0 {
		t.Fatalf("clock crossing alone alerted: %+v", events)
	}
	// A fresh observation of a matching natural rollover confirms the refill.
	events := sample(refill.Add(2*time.Second), refill.Add(7*24*time.Hour), 100, quota.StatusOK)
	if len(events) != 1 || events[0].Kind != desktopnotify.FreeResetApplied {
		t.Fatalf("expected observed refill event, got %+v", events)
	}
}
