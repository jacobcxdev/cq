package desktopnotify

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"time"

	"github.com/jacobcxdev/cq/internal/fsutil"
)

const (
	ZCodeOffer       = "zcode_offers"
	AccountExhausted = "account_exhausted"
	ResetAnnounced   = "reset_announced"
	ResetAvailable   = "reset_available"
	FreeResetApplied = "free_reset_applied"
	CreditApplied    = "reset_credit_applied"
	maxReceipts      = 8192
)

type Event struct {
	Kind  string
	Key   string
	Title string
	Body  string
}

type Publisher struct {
	fs       fsutil.FileSystem
	path     string
	disabled []string
	send     func(context.Context, string, string, string) error
}

// NewPublisher uses a common state file so foreground commands and the proxy
// agree about which events have already been submitted on this device.
func NewPublisher(fsys fsutil.FileSystem, stateDir string, disabled []string) *Publisher {
	if runtime.GOOS != "darwin" && runtime.GOOS != "windows" {
		return nil
	}
	return &Publisher{
		fs:       fsys,
		path:     filepath.Join(stateDir, "desktop-notifications.json"),
		disabled: slices.Clone(disabled),
		send:     Send,
	}
}

func (p *Publisher) Enabled(kind string) bool {
	return p != nil && !slices.Contains(p.disabled, kind)
}

func (p *Publisher) Publish(ctx context.Context, event Event) error {
	if !p.Enabled(event.Kind) {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if event.Key == "" || event.Title == "" {
		return errors.New("notification needs an event key and title")
	}
	if err := fsutil.EnsureSecureDirectory(p.fs, filepath.Dir(p.path)); err != nil {
		return fmt.Errorf("prepare notification state: %w", err)
	}
	lockCtx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	lock, err := fsutil.AcquireExclusiveLock(p.fs, p.path+".lock")
	for errors.Is(err, fsutil.ErrExclusiveLockHeld) {
		select {
		case <-lockCtx.Done():
			return fmt.Errorf("lock notification state: %w", lockCtx.Err())
		case <-time.After(25 * time.Millisecond):
		}
		lock, err = fsutil.AcquireExclusiveLock(p.fs, p.path+".lock")
	}
	if err != nil {
		return fmt.Errorf("lock notification state: %w", err)
	}
	defer lock.Close()
	var receipts []string
	switch data, readErr := fsutil.ReadSecureFile(p.fs, p.path, 1<<20); {
	case readErr == nil:
		if err := json.Unmarshal(data, &receipts); err != nil {
			return errors.New("invalid desktop notification state")
		}
	case !errors.Is(readErr, os.ErrNotExist):
		return fmt.Errorf("read notification state: %w", readErr)
	}
	digest := sha256.Sum256([]byte(event.Kind + "\x00" + event.Key))
	id := hex.EncodeToString(digest[:])
	if slices.Contains(receipts, id) {
		return nil
	}
	if err := p.send(ctx, id, event.Title, event.Body); err != nil {
		return err
	}
	receipts = append(receipts, id)
	if len(receipts) > maxReceipts {
		receipts = receipts[len(receipts)-maxReceipts:]
	}
	data, err := json.Marshal(receipts)
	if err != nil {
		return err
	}
	if err := fsutil.SecureAtomicWrite(p.fs, p.path, data); err != nil {
		return fmt.Errorf("save notification receipt: %w", err)
	}
	return nil
}
