package desktopnotify

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"testing/synctest"

	"github.com/jacobcxdev/cq/internal/fsutil"
)

func TestPublisherRetriesFailedDeliveryAndRemembersSuccessfulEvents(t *testing.T) {
	fsys := fsutil.NewMemFS()
	calls := 0
	submitErr := errors.New("notification transport failed")
	statePath := filepath.Join("/state", "notifications", "receipts.json")
	newPublisher := func() *Publisher {
		return &Publisher{
			fs:       fsys,
			path:     statePath,
			disabled: []string{ResetAnnounced},
			send: func(_ context.Context, id, _, _ string) error {
				if len(id) != 64 {
					t.Fatalf("unexpected notification ID %q", id)
				}
				calls++
				if calls == 1 {
					return submitErr
				}
				return nil
			},
		}
	}
	publisher := newPublisher()
	if err := publisher.Publish(t.Context(), Event{Kind: ResetAnnounced, Key: "1", Title: "Scheduled reset"}); err != nil || calls != 0 {
		t.Fatalf("mute triggered delivery: %v, %d", err, calls)
	}
	event := Event{Kind: ZCodeOffer, Key: "account/campaign/plan", Title: "Offer"}
	if err := publisher.Publish(t.Context(), event); !errors.Is(err, submitErr) {
		t.Fatalf("first delivery error = %v", err)
	}
	if err := publisher.Publish(t.Context(), event); err != nil || calls != 2 {
		t.Fatalf("failed submission was not retried: %v, %d", err, calls)
	}
	restarted := newPublisher()
	if err := restarted.Publish(t.Context(), event); err != nil || calls != 2 {
		t.Fatalf("delivery replayed after restart: %v, %d", err, calls)
	}
	event.Kind = CreditApplied
	if err := restarted.Publish(t.Context(), event); err != nil || calls != 3 {
		t.Fatalf("independent category was suppressed: %v, %d", err, calls)
	}
}

func TestPublisherSerialisesConcurrentEvents(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started, release := make(chan struct{}), make(chan struct{})
		publisher := &Publisher{
			fs:   fsutil.NewMemFS(),
			path: filepath.Join("/state", "notifications", "receipts.json"),
			send: func(_ context.Context, _, title, _ string) error {
				if title == "Offer" {
					close(started)
					<-release
				}
				return nil
			},
		}
		results := make(chan error, 2)
		go func() {
			results <- publisher.Publish(t.Context(), Event{Kind: ZCodeOffer, Key: "offer", Title: "Offer"})
		}()
		<-started
		go func() {
			results <- publisher.Publish(t.Context(), Event{Kind: CreditApplied, Key: "reset", Title: "Applied"})
		}()
		synctest.Wait()
		close(release)
		for range 2 {
			if err := <-results; err != nil {
				t.Fatal(err)
			}
		}
	})
}

func TestPublisherReplaysPendingEventsAfterFailureAndRestart(t *testing.T) {
	fsys := fsutil.NewMemFS()
	path := filepath.Join("/state", "notifications", "receipts.json")
	failure := errors.New("notification transport failed")
	attempts := make(map[string]int)
	newPublisher := func() *Publisher {
		return &Publisher{fs: fsys, path: path, send: func(_ context.Context, _, title, _ string) error {
			attempts[title]++
			if title == "Applied" && attempts[title] == 1 {
				return failure
			}
			return nil
		}}
	}
	publisher := newPublisher()
	applied := Event{Kind: CreditApplied, Key: "request", Title: "Applied"}
	exhausted := Event{Kind: AccountExhausted, Key: "window", Title: "Exhausted"}
	for _, event := range []Event{applied, exhausted} {
		if err := publisher.Enqueue(t.Context(), event); err != nil {
			t.Fatal(err)
		}
	}
	if len(attempts) != 0 {
		t.Fatalf("enqueue submitted notifications: %v", attempts)
	}
	if err := publisher.DeliverPending(t.Context()); !errors.Is(err, failure) {
		t.Fatalf("delivery error = %v", err)
	}
	if attempts["Applied"] != 1 || attempts["Exhausted"] != 1 {
		t.Fatalf("failure blocked another pending event: %v", attempts)
	}
	for range 2 {
		if err := newPublisher().DeliverPending(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if attempts["Applied"] != 2 || attempts["Exhausted"] != 1 {
		t.Fatalf("restart deliveries = %v", attempts)
	}
}

func TestPublisherCanEnqueueDuringNativeDelivery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started, release := make(chan struct{}), make(chan struct{})
		publisher := &Publisher{
			fs:   fsutil.NewMemFS(),
			path: filepath.Join("/state", "notifications", "receipts.json"),
			send: func(context.Context, string, string, string) error {
				close(started)
				<-release
				return nil
			},
		}
		if err := publisher.Enqueue(t.Context(), Event{Kind: CreditApplied, Key: "one", Title: "Credit applied"}); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- publisher.DeliverPending(t.Context()) }()
		<-started
		err := publisher.Enqueue(t.Context(), Event{Kind: FreeResetApplied, Key: "two", Title: "Refilled"})
		close(release)
		if err != nil {
			t.Fatalf("enqueue waited for native delivery: %v", err)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})
}
