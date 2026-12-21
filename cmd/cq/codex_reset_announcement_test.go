package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/desktopnotify"
	codex "github.com/jacobcxdev/cq/internal/provider/codex"
	"github.com/jacobcxdev/cq/internal/testutil"
)

type resetAnnouncementTestHTTP func(*http.Request) (*http.Response, error)

func (f resetAnnouncementTestHTTP) Do(req *http.Request) (*http.Response, error) { return f(req) }

func resetAnnouncementTestResponse(code int, at time.Time) *http.Response {
	body := `{"data":{"scheduled_reset":null}}`
	if !at.IsZero() {
		body = fmt.Sprintf(`{"data":{"scheduled_reset":{"status":"scheduled","reset_type":"regular","scheduled_for":%q,"source":{"type":"x_post","author":"thsottiaux"}}}}`, at.Format(time.RFC3339))
	}
	return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(body))}
}

func TestAnnouncedResetCacheRetainsKnownTimeDuringOutageAndClearsOnWithdrawal(t *testing.T) {
	now := time.Date(2026, 12, 1, 19, 0, 0, 0, time.UTC)
	at := now.Add(5 * time.Hour)
	calls := 0
	client := codex.ResetAnnouncementClient{HTTP: resetAnnouncementTestHTTP(func(*http.Request) (*http.Response, error) {
		calls++
		switch calls {
		case 1:
			return resetAnnouncementTestResponse(http.StatusOK, at), nil
		case 2:
			return resetAnnouncementTestResponse(http.StatusServiceUnavailable, time.Time{}), nil
		default:
			return resetAnnouncementTestResponse(http.StatusOK, time.Time{}), nil
		}
	})}
	cacheDir := filepath.Join(testutil.PrivateRoot(t), "cache")
	source := codexResetAnnouncementSource(testutil.PrivateFS(t, cacheDir), cacheDir, client)
	for _, after := range []time.Duration{0, time.Second, 2 * time.Minute, 3 * time.Minute} {
		if got := source(context.Background(), now.Add(after)); !got.Equal(at) {
			t.Fatalf("after %s got %v, want %v", after, got, at)
		}
	}
	if calls != 2 {
		t.Fatalf("refreshes = %d, want two", calls)
	}
	if got := source(context.Background(), now.Add(4*time.Minute)); !got.IsZero() || calls != 3 {
		t.Fatalf("withdrawn event = %v, refreshes = %d", got, calls)
	}
}

func TestAnnouncedResetCacheCoalescesConcurrentRefreshesAndIgnoresPastTime(t *testing.T) {
	now := time.Date(2026, 12, 1, 19, 0, 0, 0, time.UTC)
	at := now.Add(time.Minute)
	cacheDir := filepath.Join(testutil.PrivateRoot(t), "cache")
	fs := testutil.PrivateFS(t, cacheDir)
	var calls atomic.Int32
	client := codex.ResetAnnouncementClient{HTTP: resetAnnouncementTestHTTP(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return resetAnnouncementTestResponse(http.StatusOK, at), nil
	})}
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			source := codexResetAnnouncementSource(fs, cacheDir, client)
			if got := source(context.Background(), now); !got.Equal(at) {
				t.Errorf("reset = %v, want %v", got, at)
			}
		})
	}
	wg.Wait()
	source := codexResetAnnouncementSource(fs, cacheDir, client)
	if got := source(context.Background(), at); !got.IsZero() || calls.Load() != 1 {
		t.Fatalf("past reset = %v, refreshes = %d", got, calls.Load())
	}
}

func TestGlobalResetNotificationsUseFeedConfirmationAndSuppressOlderHistory(t *testing.T) {
	dir := filepath.Join(testutil.PrivateRoot(t), "cache")
	fs := testutil.PrivateFS(t, dir)
	now := time.Date(2026, 12, 3, 6, 0, 0, 0, time.UTC)
	scheduledAt := now.Add(time.Minute)
	reportedAt := scheduledAt.Add(30 * time.Second)
	const executedID = "2128395632465576043"
	calls := 0
	client := codex.ResetAnnouncementClient{HTTP: resetAnnouncementTestHTTP(func(*http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			return resetAnnouncementTestResponse(http.StatusOK, scheduledAt), nil
		}
		body := fmt.Sprintf(`{"data":{"scheduled_reset":null,"latest_reset":{"id":%q,"reset_type":"regular","announced_at":%q,"source":{"type":"x_post","author":"thsottiaux"}}}}`, executedID, reportedAt.Format(time.RFC3339))
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	forecast := codexResetAnnouncementSource(fs, dir, client)
	source := codexResetNotificationSource(fs, dir, client)
	if got := forecast(t.Context(), now); !got.Equal(scheduledAt) {
		t.Fatalf("forecast = %v, want %v", got, scheduledAt)
	}
	if got := source(t.Context(), now); len(got) != 1 || got[0].Kind != desktopnotify.ResetAnnounced ||
		got[0].Key != scheduledAt.Format(time.RFC3339Nano) || calls != 1 {
		t.Fatalf("announcement = %+v, requests = %d", got, calls)
	}
	if got := source(t.Context(), scheduledAt); len(got) != 0 || calls != 1 {
		t.Fatalf("clock alone produced notification %+v, requests = %d", got, calls)
	}
	observedAt := now.Add(codexResetAnnouncementRefresh)
	if got := source(t.Context(), observedAt); len(got) != 1 || got[0].Kind != desktopnotify.FreeResetApplied ||
		got[0].Key != executedID || calls != 2 {
		t.Fatalf("confirmed reset = %+v, requests = %d", got, calls)
	}
	restarted := codexResetNotificationSource(fs, dir, client)
	if got := restarted(t.Context(), observedAt); len(got) != 1 || got[0].Key != executedID || calls != 2 {
		t.Fatalf("restart lost cached reset identity, events = %+v, requests = %d", got, calls)
	}
	if got := restarted(t.Context(), reportedAt.Add(codexExecutedResetNotificationAge+time.Second)); len(got) != 0 {
		t.Fatalf("stale reset produced notifications %+v", got)
	}
}
