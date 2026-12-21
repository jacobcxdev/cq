package codex

import (
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/fsutil"
	"github.com/jacobcxdev/cq/internal/testutil"
)

func TestResetCreditDisplayTracksAvailableInventory(t *testing.T) {
	now := time.Date(2026, 12, 5, 15, 0, 0, 0, time.UTC)
	first, later := now.Add(time.Minute), now.Add(time.Hour)
	expired := now.Add(-time.Minute)
	store := ResetCreditDisplayCache{FS: fsutil.OSFileSystem{}, Dir: testutil.PrivateRoot(t)}
	inventory := ResetCreditInventory{Credits: []ResetCredit{
		{ID: "held", Status: ResetCreditAvailable, ResetType: ResetTypeCodexRateLimits, ExpiresAt: &later},
		{ID: "scheduled", Status: ResetCreditAvailable, ResetType: ResetTypeCodexRateLimits, ExpiresAt: &first},
		{ID: "no-expiry", Status: ResetCreditAvailable, ResetType: ResetTypeCodexRateLimits},
		{ID: "expired", Status: ResetCreditAvailable, ResetType: ResetTypeCodexRateLimits, ExpiresAt: &expired},
		{ID: "spent", Status: ResetCreditRedeemed, ResetType: ResetTypeCodexRateLimits, ExpiresAt: &later},
	}}
	store.observe("account-a", now, &inventory)

	got := store.Get("account-a", now)
	if got == nil || got.Count == nil || *got.Count != 3 || !got.NextExpiry.Equal(first) {
		t.Fatalf("available inventory = %+v", got)
	}
	got = store.Get("account-a", first)
	if got == nil || got.Count == nil || *got.Count != 2 || !got.NextExpiry.Equal(later) {
		t.Fatalf("expired credit remained in the count: %+v", got)
	}
	if got := store.Get("other-account", now); got != nil {
		t.Fatalf("unobserved account reported an inventory: %+v", got)
	}
	if got := store.Get("account-a", now.Add(5*time.Minute)); got != nil {
		t.Fatalf("stale account reported an inventory: %+v", got)
	}
	store.observe("account-a", now.Add(2*time.Minute), nil)
	store.observe("account-a", now.Add(time.Minute), &inventory)
	if got := store.Get("account-a", now.Add(2*time.Minute)); got != nil {
		t.Fatalf("older observation restored an invalidated count: %+v", got)
	}
	store.observe("account-a", now.Add(3*time.Minute), &ResetCreditInventory{})
	got = store.Get("account-a", now.Add(3*time.Minute))
	if got == nil || got.Count == nil || *got.Count != 0 || !got.NextExpiry.IsZero() {
		t.Fatalf("verified empty inventory = %+v", got)
	}
}
