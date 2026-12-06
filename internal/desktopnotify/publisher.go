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
	maxStateBytes    = 1 << 20
)

type Event struct {
	Kind  string
	Key   string
	Title string
	Body  string
}

// Durable reports whether the event would be lost without a local record.
func (event Event) Durable() bool {
	switch event.Kind {
	case AccountExhausted, FreeResetApplied, CreditApplied:
		return true
	default:
		return false
	}
}

func (event Event) sameIdentity(other Event) bool {
	return event.Kind == other.Kind && event.Key == other.Key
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

// Enqueue persists a one-shot event without waiting for an OS notification.
func (p *Publisher) Enqueue(ctx context.Context, event Event) error {
	if !p.Enabled(event.Kind) {
		return nil
	}
	if !event.Durable() || event.Key == "" || event.Title == "" {
		return errors.New("invalid durable notification event")
	}
	return p.updatePending(ctx, func(pending []Event) ([]Event, bool) {
		if slices.ContainsFunc(pending, event.sameIdentity) {
			return pending, false
		}
		return append(pending, event), true
	})
}

// DeliverPending attempts each saved event once. Failed submissions remain
// pending for the next pass, including after a process restart.
func (p *Publisher) DeliverPending(ctx context.Context) error {
	if !p.Enabled(AccountExhausted) && !p.Enabled(FreeResetApplied) && !p.Enabled(CreditApplied) {
		return nil
	}
	pending, err := p.readPending()
	if err != nil {
		return err
	}
	var failures error
	for _, event := range pending {
		if err := ctx.Err(); err != nil {
			return errors.Join(failures, err)
		}
		failures = errors.Join(failures, p.Publish(ctx, event))
	}
	return failures
}

func (p *Publisher) Publish(ctx context.Context, event Event) error {
	if !p.Enabled(event.Kind) {
		return nil
	}
	if err := p.submit(ctx, event); err != nil {
		return err
	}
	if !event.Durable() {
		return nil
	}
	return p.updatePending(ctx, func(pending []Event) ([]Event, bool) {
		before := len(pending)
		pending = slices.DeleteFunc(pending, event.sameIdentity)
		return pending, len(pending) != before
	})
}

func (p *Publisher) pendingPath() string { return p.path + ".pending" }

func (p *Publisher) readPending() ([]Event, error) {
	data, err := fsutil.ReadSecureFile(p.fs, p.pendingPath(), maxStateBytes)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read pending notifications: %w", err)
	}
	var pending []Event
	if err := json.Unmarshal(data, &pending); err != nil {
		return nil, errors.New("invalid pending notifications")
	}
	return pending, nil
}

func (p *Publisher) updatePending(ctx context.Context, update func([]Event) ([]Event, bool)) error {
	// This lock covers only durable queue updates. Native submission holds a
	// separate receipt lock, so it cannot delay enqueuing on a routing path.
	lock, err := p.lock(ctx, p.pendingPath())
	if err != nil {
		return err
	}
	defer lock.Close()
	pending, err := p.readPending()
	if err != nil {
		return err
	}
	pending, changed := update(pending)
	if !changed {
		return nil
	}
	data, err := json.Marshal(pending)
	if err != nil {
		return err
	}
	if len(data) > maxStateBytes {
		return errors.New("pending notifications exceed state limit")
	}
	if err := fsutil.SecureAtomicWrite(p.fs, p.pendingPath(), data); err != nil {
		return fmt.Errorf("save pending notifications: %w", err)
	}
	return nil
}

func (p *Publisher) lock(ctx context.Context, path string) (fsutil.ExclusiveLock, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := fsutil.EnsureSecureDirectory(p.fs, filepath.Dir(path)); err != nil {
		return nil, fmt.Errorf("prepare notification state: %w", err)
	}
	lockCtx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	lock, err := fsutil.AcquireExclusiveLock(p.fs, path+".lock")
	for errors.Is(err, fsutil.ErrExclusiveLockHeld) {
		select {
		case <-lockCtx.Done():
			return nil, fmt.Errorf("lock notification state: %w", lockCtx.Err())
		case <-time.After(25 * time.Millisecond):
		}
		lock, err = fsutil.AcquireExclusiveLock(p.fs, path+".lock")
	}
	if err != nil {
		return nil, fmt.Errorf("lock notification state: %w", err)
	}
	return lock, nil
}

func (p *Publisher) submit(ctx context.Context, event Event) error {
	if event.Key == "" || event.Title == "" {
		return errors.New("notification needs an event key and title")
	}
	lock, err := p.lock(ctx, p.path)
	if err != nil {
		return err
	}
	defer lock.Close()
	var receipts []string
	switch data, readErr := fsutil.ReadSecureFile(p.fs, p.path, maxStateBytes); {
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
