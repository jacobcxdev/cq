package codex

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"path/filepath"
	"time"

	"github.com/jacobcxdev/cq/internal/fsutil"
	"github.com/jacobcxdev/cq/internal/quota"
)

const resetCreditDisplayMaxBytes = 1 << 16
const resetCreditDisplayDir = "codex-reset-credits"

// ResetCreditDisplayCache retains observations for display only. It stores
// expiry times, not credentials, credit identifiers, or redemption authority.
type ResetCreditDisplayCache struct {
	FS  fsutil.DurableFileSystem
	Dir string
}

type resetCreditDisplayObservation struct {
	At       time.Time   `json:"at"`
	Expiries []time.Time `json:"expiries"` // nil invalidates; empty is a verified zero
}

func (c ResetCreditDisplayCache) path(key AccountKey) string {
	if c.FS == nil || !filepath.IsAbs(c.Dir) || key == "" {
		return ""
	}
	hash := sha256.Sum256([]byte(key))
	return filepath.Join(c.Dir, resetCreditDisplayDir, hex.EncodeToString(hash[:])+".json")
}

func (c ResetCreditDisplayCache) scoped() (ResetCreditDisplayCache, error) {
	if native, ok := c.FS.(fsutil.OSFileSystem); ok {
		// The general quota cache need only be owner-controlled on Windows.
		// Keep its ACL and require private storage for the credit observations.
		fs, err := native.WithPrivateDestination(filepath.Join(c.Dir, resetCreditDisplayDir))
		if err != nil {
			return c, err
		}
		c.FS = fs
	}
	return c, nil
}

func (c ResetCreditDisplayCache) read(path string) resetCreditDisplayObservation {
	data, err := fsutil.ReadSecureFile(c.FS, path, resetCreditDisplayMaxBytes)
	if err != nil {
		return resetCreditDisplayObservation{}
	}
	var observed resetCreditDisplayObservation
	if json.Unmarshal(data, &observed) != nil {
		return resetCreditDisplayObservation{}
	}
	return observed
}

func (c ResetCreditDisplayCache) observe(key AccountKey, at time.Time, inventory *ResetCreditInventory) {
	path := c.path(key)
	if path == "" || at.IsZero() {
		return
	}
	c, err := c.scoped()
	if err != nil || fsutil.EnsureSecureDirectory(c.FS, filepath.Dir(path)) != nil {
		return
	}
	lock, err := fsutil.AcquireExclusiveLock(c.FS, path+".lock")
	if err != nil {
		return
	}
	defer lock.Close()
	existing := c.read(path)
	if at.Before(existing.At) || (at.Equal(existing.At) && existing.Expiries == nil) {
		return
	}
	observed := resetCreditDisplayObservation{At: at}
	if inventory != nil && len(inventory.EntryErrors) == 0 {
		observed.Expiries = make([]time.Time, 0, len(inventory.Credits))
		seen := make(map[string]bool, len(inventory.Credits))
		for _, credit := range inventory.Credits {
			if credit.Status != ResetCreditAvailable || credit.ResetType != ResetTypeCodexRateLimits || credit.GrantedAt.After(at) {
				continue
			}
			if credit.ID == "" || seen[credit.ID] {
				observed.Expiries = nil
				break
			}
			seen[credit.ID] = true
			if credit.ExpiresAt == nil {
				observed.Expiries = append(observed.Expiries, time.Time{})
			} else if credit.ExpiresAt.After(at) {
				observed.Expiries = append(observed.Expiries, credit.ExpiresAt.UTC())
			}
		}
	}
	data, err := json.Marshal(observed)
	if err == nil && len(data) <= resetCreditDisplayMaxBytes {
		_ = fsutil.SecureAtomicWrite(c.FS, path, data)
	}
}

// Get returns a current provider observation, including a verified zero count.
func (c ResetCreditDisplayCache) Get(key AccountKey, now time.Time) *quota.ResetCreditInventorySummary {
	path := c.path(key)
	if path == "" {
		return nil
	}
	c, err := c.scoped()
	if err != nil {
		return nil
	}
	record := c.read(path)
	if record.Expiries == nil || record.At.IsZero() || now.Before(record.At) || !now.Before(record.At.Add(quota.ResetCreditDisplayLifetime)) {
		return nil
	}
	var count int
	summary := &quota.ResetCreditInventorySummary{Count: &count, ObservedAt: record.At}
	for _, at := range record.Expiries {
		if !at.IsZero() && !at.After(now) {
			continue
		}
		count++
		if !at.IsZero() && (summary.NextExpiry.IsZero() || at.Before(summary.NextExpiry)) {
			summary.NextExpiry = at
		}
	}
	return summary
}
