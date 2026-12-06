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
