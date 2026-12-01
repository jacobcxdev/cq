package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"time"

	"github.com/jacobcxdev/cq/internal/fsutil"
	"github.com/jacobcxdev/cq/internal/httputil"
	codex "github.com/jacobcxdev/cq/internal/provider/codex"
	"github.com/jacobcxdev/cq/internal/quota"
)

const codexResetAnnouncementRefresh = 2 * time.Minute
const codexResetAnnouncementTimeout = 2 * time.Second

type codexResetAnnouncementCache struct {
	CheckedAt time.Time `json:"checked_at"`
	ResetAt   time.Time `json:"reset_at"`
}

func (c codexResetAnnouncementCache) fresh(now time.Time) bool {
	age := now.Sub(c.CheckedAt)
	return -codexResetAnnouncementRefresh < age && age < codexResetAnnouncementRefresh
}

func readCodexResetAnnouncement(fs fsutil.FileSystem, cacheDir string) codexResetAnnouncementCache {
	data, err := fsutil.ReadSecureFile(fs, filepath.Join(cacheDir, "codex-reset-announcement.json"), 1024)
	var cached codexResetAnnouncementCache
	if err != nil || json.Unmarshal(data, &cached) != nil {
		return codexResetAnnouncementCache{}
	}
	return cached
}

func codexResetAnnouncementSource(fs fsutil.FileSystem, cacheDir string, client codex.ResetAnnouncementClient) func(context.Context, time.Time) time.Time {
	return func(ctx context.Context, now time.Time) time.Time {
		cached := readCodexResetAnnouncement(fs, cacheDir)
		if !cached.fresh(now) {
			ctx, cancel := context.WithTimeout(ctx, codexResetAnnouncementTimeout)
			defer cancel()
			cached = refreshCodexResetAnnouncement(ctx, now, fs, cacheDir, client, cached)
		}
		if quota.UpcomingAnnouncedReset(now, cached.ResetAt) {
			return cached.ResetAt
		}
		return time.Time{}
	}
}

func refreshCodexResetAnnouncement(ctx context.Context, now time.Time, fs fsutil.FileSystem, cacheDir string, client codex.ResetAnnouncementClient, cached codexResetAnnouncementCache) codexResetAnnouncementCache {
	lockPath := filepath.Join(cacheDir, "codex-reset-announcement.lock")
	var lock fsutil.ExclusiveLock
	if fsutil.EnsureSecureDirectory(fs, cacheDir) == nil {
		for {
			var err error
			lock, err = fsutil.AcquireExclusiveLock(fs, lockPath)
			if !errors.Is(err, fsutil.ErrExclusiveLockHeld) {
				break
			}
			select {
			case <-ctx.Done():
				return readCodexResetAnnouncement(fs, cacheDir)
			case <-time.After(20 * time.Millisecond):
			}
		}
	}
	if lock != nil {
		defer lock.Close()
		// Another process may have finished while this caller was waiting.
		cached = readCodexResetAnnouncement(fs, cacheDir)
		if cached.fresh(now) {
			return cached
		}
	}
	at, err := client.ScheduledGlobalReset(ctx)
	if err == nil {
		cached.ResetAt = at
	}
	if lock != nil && ctx.Err() == nil {
		cached.CheckedAt = now
		data, _ := json.Marshal(cached)
		_ = fsutil.SecureAtomicWrite(fs, filepath.Join(cacheDir, "codex-reset-announcement.json"), data)
	}
	return cached
}

func localCodexResetAnnouncementSource(fs fsutil.FileSystem, cacheDir string) func(context.Context, time.Time) time.Time {
	httpClient := httputil.NewClient(codexResetAnnouncementTimeout, version)
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return codexResetAnnouncementSource(fs, cacheDir, codex.ResetAnnouncementClient{HTTP: httpClient})
}
