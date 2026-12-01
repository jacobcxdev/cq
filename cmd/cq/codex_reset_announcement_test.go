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

	"github.com/jacobcxdev/cq/internal/fsutil"
	codex "github.com/jacobcxdev/cq/internal/provider/codex"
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
	source := codexResetAnnouncementSource(fsutil.OSFileSystem{}, filepath.Join(t.TempDir(), "cache"), client)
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
	cacheDir := filepath.Join(t.TempDir(), "cache")
	var calls atomic.Int32
	client := codex.ResetAnnouncementClient{HTTP: resetAnnouncementTestHTTP(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return resetAnnouncementTestResponse(http.StatusOK, at), nil
	})}
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			source := codexResetAnnouncementSource(fsutil.OSFileSystem{}, cacheDir, client)
			if got := source(context.Background(), now); !got.Equal(at) {
				t.Errorf("reset = %v, want %v", got, at)
			}
		})
	}
	wg.Wait()
	source := codexResetAnnouncementSource(fsutil.OSFileSystem{}, cacheDir, client)
	if got := source(context.Background(), at); !got.IsZero() || calls.Load() != 1 {
		t.Fatalf("past reset = %v, refreshes = %d", got, calls.Load())
	}
}
