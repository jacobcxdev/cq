//go:build darwin || linux || freebsd || openbsd || netbsd || dragonfly || windows

package codex

import (
	"context"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jacobcxdev/cq/internal/auth"
)

// Use the host lock for this synthetic writer, even where live CodexBar flock is unavailable.
func initialiseRenewalTestOwner(ctx context.Context, c *CredentialCoordinator, owner CredentialOwnerCapability) error {
	if err := initialiseCredentialOwner(ctx, c, owner); err != nil {
		return err
	}
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		c.initCodexBarRenewal()
		c.codexBarRenewal.beginOwnerOperation = owner.(*CredentialControl).BeginOwnerOperation
	}
	return nil
}

func TestCodexBarRenewalStalledExchangeKeepsOwnerRPCResponsive(t *testing.T) {
	c, source, now := newCodexBarRenewalTest(t)
	home, _ := c.Store.FS.UserHomeDir()
	makeCodexBarFixtureDir(t, filepath.Join(home, ".codex"), 0o700)
	writeCodexBarFixtureFile(t, filepath.Join(home, ".codex", "auth.json"), inventoryAuth(fakeCodexJWTWithExpiry("two@example.test", "acct-2", "user-2", "plus", now.Add(time.Hour).Unix()), "acct-2", fakeCodexJWT("two@example.test", "acct-2", "user-2", "plus"), 0), 0o600)
	started := make(chan struct{})
	stall, release := context.WithCancel(t.Context())
	var calls atomic.Int32
	c.RefreshExchange = func(ctx context.Context, _ string) (*auth.CodexTokenResponse, error) {
		calls.Add(1)
		close(started)
		select {
		case <-stall.Done():
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		response := codexBarRenewalTestResponse(now)
		response.IDToken = "" // Retained older ID token must not govern access expiry.
		return response, nil
	}
	path := shortControlPath(t)
	owner, err := OpenCredentialControlPrepared(context.Background(), path, c, initialiseRenewalTestOwner)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	defer release()
	delegate, err := OpenCredentialControlPrepared(context.Background(), path, c, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer delegate.Close()
	for i := 0; i < 5; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		inventory, err := delegate.List(ctx)
		cancel()
		if err != nil {
			t.Fatalf("responsive inventory %d: %v", i, err)
		}
		healthy := false
		for _, account := range inventory.Accounts {
			for _, candidate := range account.Candidates {
				if account.Identity.AccountID == "acct-2" && CandidateAvailabilityAt(candidate, now) == CandidateReady {
					healthy = true
				}
			}
		}
		if !healthy {
			t.Fatal("healthy account was unavailable during unrelated renewal")
		}
	}
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("renewal did not start")
	}
	renewal := c.codexBarRenewal
	renewal.runMu.Lock()
	done := renewal.done
	renewal.runMu.Unlock()
	closed := make(chan error, 1)
	go func() { closed <- owner.Close() }()
	waitForCredentialControlCloseStart(owner)
	owner.ownerMu.Lock()
	waiting := !owner.ownerRevoked && owner.ownerOps > 0
	owner.ownerMu.Unlock()
	if !waiting || done == nil {
		t.Fatal("owner did not wait for the stalled renewal")
	}
	// The exchange and durable publication are part of the renewal. Only
	// start the close deadline once that operation has finished.
	release()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("renewal did not finish after exchange release")
	}
	select {
	case err := <-closed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("owner did not close after renewal")
	}
	if calls.Load() != 1 {
		t.Fatalf("exchanges = %d", calls.Load())
	}
	candidates, err := source.List(context.Background())
	if err != nil || len(candidates) != 1 || !candidates[0].AccessExpiresAt.After(now) {
		t.Fatal("new access expiry was not published")
	}
}

func TestCodexBarRenewalSafetyWindow(t *testing.T) {
	for _, lifetime := range []time.Duration{30 * time.Second, 2 * time.Minute} {
		t.Run(lifetime.String(), func(t *testing.T) {
			c, source, now := newCodexBarRenewalTest(t)
			writeCodexBarAuthAndFingerprint(t, source.root, inventoryAuth(fakeCodexJWTWithExpiry("one@example.test", "acct-1", "user-1", "plus", now.Add(lifetime).Unix()), "acct-1", fakeCodexJWT("one@example.test", "acct-1", "user-1", "plus"), 0))
			calls := 0
			c.RefreshExchange = func(context.Context, string) (*auth.CodexTokenResponse, error) {
				calls++
				return codexBarRenewalTestResponse(now), nil
			}
			owner, err := OpenCredentialControlPrepared(context.Background(), shortControlPath(t), c, initialiseRenewalTestOwner)
			if err != nil {
				t.Fatal(err)
			}
			_, err = owner.List(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			err = owner.Close()
			if err != nil {
				t.Fatal(err)
			}
			expected := 0
			if lifetime < time.Minute {
				expected = 1
			}
			if calls != expected {
				t.Fatalf("calls=%d, want %d", calls, expected)
			}
		})
	}
}
