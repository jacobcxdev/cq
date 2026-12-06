package main

import (
	"context"
	"fmt"
	"math"
	"os"
	"sync"
	"time"

	"github.com/jacobcxdev/cq/internal/desktopnotify"
	"github.com/jacobcxdev/cq/internal/fsutil"
	"github.com/jacobcxdev/cq/internal/proxy"
	"github.com/jacobcxdev/cq/internal/quota"
	"github.com/jacobcxdev/cq/internal/userdirs"
)

func publishManualCQNotification(ctx context.Context, event desktopnotify.Event) {
	roots, err := userdirs.Default()
	if err != nil {
		return
	}
	cfg, err := proxy.LoadExistingConfig()
	if err != nil {
		return
	}
	publisher := desktopnotify.NewPublisher(fsutil.OSFileSystem{}, roots.State, cfg.DisabledNotifications)
	if event.Durable() {
		if err := publisher.Enqueue(context.WithoutCancel(ctx), event); err != nil {
			fmt.Fprintf(os.Stderr, "cq: save desktop notification: %v\n", err)
		}
		return
	}
	if err := publisher.Publish(ctx, event); err != nil {
		fmt.Fprintf(os.Stderr, "cq: desktop notification: %v\n", err)
	}
}

func startCQNotificationDispatcher(parent context.Context, publisher *desktopnotify.Publisher) (func(context.Context, desktopnotify.Event), func()) {
	if publisher == nil {
		return func(context.Context, desktopnotify.Event) {}, func() {}
	}
	ctx, cancel := context.WithCancel(parent)
	done := make(chan struct{})
	queue := make(chan desktopnotify.Event, 128)
	go func() {
		defer close(done)
		defer func() {
			if recover() != nil {
				fmt.Fprintln(os.Stderr, "cq: desktop notification worker panic")
			}
		}()
		retry := time.NewTicker(10 * time.Second)
		defer retry.Stop()
		deliverPending := func() {
			if err := publisher.DeliverPending(ctx); err != nil && ctx.Err() == nil {
				fmt.Fprintf(os.Stderr, "cq: desktop notification: %v\n", err)
			}
		}
		deliverPending()
		for {
			select {
			case <-ctx.Done():
				return
			case <-retry.C:
				deliverPending()
			case event := <-queue:
				if err := publisher.Publish(ctx, event); err != nil && ctx.Err() == nil {
					fmt.Fprintf(os.Stderr, "cq: desktop notification: %v\n", err)
				}
			}
		}
	}()
	return func(eventCtx context.Context, event desktopnotify.Event) {
			if !publisher.Enabled(event.Kind) {
				return
			}
			if event.Durable() {
				if err := publisher.Enqueue(context.WithoutCancel(eventCtx), event); err != nil {
					fmt.Fprintf(os.Stderr, "cq: save desktop notification: %v\n", err)
				}
				return
			}
			if eventCtx.Err() != nil || ctx.Err() != nil {
				return
			}
			select {
			case queue <- event:
			default:
				fmt.Fprintln(os.Stderr, "cq: desktop notification queue is full")
			}
		}, func() {
			cancel()
			<-done
		}
}

func startCQNotificationPoll(parent context.Context, interval time.Duration, poll func(context.Context, time.Time) error) func() {
	ctx, cancel := context.WithCancel(parent)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() {
			if recover() != nil {
				fmt.Fprintln(os.Stderr, "cq: notification poll panic")
			}
		}()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for ctx.Err() == nil {
			if err := poll(ctx, time.Now()); err != nil && ctx.Err() == nil {
				fmt.Fprintf(os.Stderr, "cq: notification poll: %v\n", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}

type cqQuotaNotificationTracker struct {
	mu      sync.Mutex
	windows map[string]cqQuotaNotificationWindow
}

type cqQuotaNotificationWindow struct {
	observed  time.Time
	resetAt   int64
	remaining float64
}

func (t *cqQuotaNotificationTracker) observe(provider, account string, result quota.Result, now time.Time) []desktopnotify.Event {
	if account == "" || !result.IsUsable() || result.CacheAge > 0 {
		return nil
	}
	label := result.Email
	if label == "" {
		label = account
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	if t.windows == nil {
		t.windows = make(map[string]cqQuotaNotificationWindow)
	}
	var events []desktopnotify.Event
	for name, window := range result.Windows {
		if quota.WindowBucket(name) != "" {
			continue
		}
		remaining := float64(window.RemainingPct)
		if window.RemainingPctExact != nil {
			remaining = *window.RemainingPctExact
		}
		if math.IsNaN(remaining) || remaining < 0 || remaining > 100 {
			continue
		}
		key := provider + "\x00" + account + "\x00" + string(name)
		previous, found := t.windows[key]
		if found && !now.After(previous.observed) {
			continue
		}
		t.windows[key] = cqQuotaNotificationWindow{observed: now, resetAt: window.ResetAtUnix, remaining: remaining}
		if !found {
			continue
		}
		if previous.remaining > 0 && remaining == 0 {
			windowID := window.ResetAtUnix
			if windowID <= now.Unix() {
				windowID = now.Unix()
			}
			events = append(events, desktopnotify.Event{
				Kind: desktopnotify.AccountExhausted, Key: fmt.Sprintf("%s\x00%d", key, windowID),
				Title: provider + " account quota exhausted",
				Body:  fmt.Sprintf("%s · %s quota", label, name),
			})
		}
		period := quota.PeriodFor(name)
		if period > 0 && previous.resetAt > 0 && now.Unix() >= previous.resetAt &&
			now.Unix()-previous.resetAt <= int64(10*time.Minute/time.Second) &&
			window.ResetAtUnix == previous.resetAt+int64(period/time.Second) && remaining > previous.remaining {
			events = append(events, desktopnotify.Event{
				Kind: desktopnotify.FreeResetApplied, Key: fmt.Sprintf("%s\x00%d", key, previous.resetAt),
				Title: provider + " quota refilled",
				Body:  fmt.Sprintf("%s · %s quota", label, name),
			})
		}
	}
	return events
}
