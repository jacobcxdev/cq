//go:build darwin || linux || freebsd || openbsd || netbsd || dragonfly

package codex

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

type failingOnceCredentialListener struct {
	net.Listener
	failure error
	calls   atomic.Int32
}

func (listener *failingOnceCredentialListener) Accept() (net.Conn, error) {
	if listener.calls.Add(1) == 1 {
		return nil, listener.failure
	}
	return listener.Listener.Accept()
}

func TestCredentialEndpointAcceptRecoversFromFileDescriptorExhaustion(t *testing.T) {
	for _, failure := range []error{syscall.EMFILE, syscall.ENFILE} {
		t.Run(failure.Error(), func(t *testing.T) {
			listener, err := net.Listen("unix", shortControlPath(t))
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			flaky := &failingOnceCredentialListener{Listener: listener, failure: failure}
			accepted := make(chan error, 1)
			go func() {
				conn, acceptErr := acceptCredentialConnection(flaky)
				if conn != nil {
					_ = conn.Close()
				}
				accepted <- acceptErr
			}()
			client, err := net.DialTimeout("unix", listener.Addr().String(), time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			select {
			case err := <-accepted:
				if err != nil || flaky.calls.Load() != 2 {
					t.Fatalf("accept after %v = %v, calls=%d", failure, err, flaky.calls.Load())
				}
			case <-time.After(time.Second):
				t.Fatal("credential listener stopped accepting after temporary failure")
			}
		})
	}
}

func TestCredentialEndpointAcceptStopsOnPermanentError(t *testing.T) {
	for _, failure := range []error{net.ErrClosed, syscall.EPERM} {
		t.Run(failure.Error(), func(t *testing.T) {
			listener := &failingOnceCredentialListener{failure: failure}
			conn, err := acceptCredentialConnection(listener)
			if conn != nil || !errors.Is(err, failure) || listener.calls.Load() != 1 {
				t.Fatalf("permanent accept failure = %v, %v, calls=%d", conn, err, listener.calls.Load())
			}
		})
	}
}

func TestCredentialControlPreparedInitializesBeforeAccept(t *testing.T) {
	coordinator, _ := testCoordinator(t)
	path := shortControlPath(t)
	var initializerDone atomic.Bool
	var acceptReached atomic.Bool
	owner, err := openCredentialControlPrepared(context.Background(), path, coordinator, false, nil, func(_ context.Context, _ *CredentialCoordinator, capability CredentialOwnerCapability) error {
		if acceptReached.Load() {
			t.Fatal("accept hook ran before owner initializer")
		}
		if err := capability.AssertOwner(); err != nil {
			return err
		}
		initializerDone.Store(true)
		return nil
	}, func() {
		if !initializerDone.Load() {
			t.Fatal("accept hook ran before owner initializer completed")
		}
		acceptReached.Store(true)
	})
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	if !acceptReached.Load() {
		t.Fatal("owner did not reach accept hook")
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("socket mode = %o, want 600", info.Mode().Perm())
	}
	delegate, err := OpenCredentialControl(path, coordinator)
	if err != nil {
		t.Fatal(err)
	}
	defer delegate.Close()
	if !owner.Owner() || delegate.Owner() {
		t.Fatalf("owner/delegate authority = %t/%t", owner.Owner(), delegate.Owner())
	}
}

func assertFailedCredentialEndpointReleased(t *testing.T, path string) {
	t.Helper()
	for _, artifact := range []string{path, credentialEndpointSidecarPath(path)} {
		if _, statErr := os.Lstat(artifact); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("initializer retained %s: %v", filepath.Base(artifact), statErr)
		}
	}
	assertSecureRegularFile(t, credentialEndpointLockPath(path), 0o600)
}

func TestCredentialControlStaleEndpointFailsClosed(t *testing.T) {
	path := shortControlPath(t)
	if err := os.WriteFile(path, []byte("stale"), 0o600); err != nil {
		t.Fatal(err)
	}
	control, err := OpenCredentialControl(path, nil)
	if control != nil || !errors.Is(err, ErrCredentialOwnerStale) {
		t.Fatalf("OpenCredentialControl = %v, %v, want stale-owner error", control, err)
	}
}
