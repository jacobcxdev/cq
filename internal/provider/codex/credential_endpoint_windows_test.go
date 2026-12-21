package codex

import (
	"context"
	"errors"
	"net"
	"net/rpc"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Microsoft/go-winio"
)

func TestCredentialEndpointPathRequiresAbsoluteName(t *testing.T) {
	if _, _, err := windowsCredentialPipePath(filepath.Join("state", "credential.sock")); err == nil {
		t.Fatal("relative endpoint path accepted")
	}
}

type credentialStartupListener struct {
	net.Listener
	ready    atomic.Bool
	accepted chan bool
}

func (listener *credentialStartupListener) Accept() (net.Conn, error) {
	select {
	case listener.accepted <- listener.ready.Load():
	default:
	}
	return listener.Listener.Accept()
}

func TestCredentialControlPreparedInitializesBeforeAccept(t *testing.T) {
	coordinator, _ := testCoordinator(t)
	path, pipe := listenCredentialTestPipe(t)
	listener := &credentialStartupListener{Listener: pipe, accepted: make(chan bool, 1)}
	owner, err := serveWindowsCredentialOwner(t.Context(), listener, coordinator, func(_ context.Context, _ *CredentialCoordinator, capability CredentialOwnerCapability) error {
		if err := capability.AssertOwner(); err != nil {
			return err
		}
		listener.ready.Store(true)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	select {
	case ready := <-listener.accepted:
		if !ready {
			t.Fatal("accepted before owner initialization")
		}
	case <-time.After(time.Second):
		t.Fatal("owner did not start accepting")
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

func TestCredentialControlStaleEndpointFailsClosed(t *testing.T) {
	// A named pipe cannot outlive its process. Simulate a peer dropping
	// every connection before the ownership handshake completes.
	path, pipe := listenCredentialTestPipe(t)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() { _ = recover() }()
		for {
			conn, err := pipe.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()
	defer func() { _ = pipe.Close(); <-done }()
	coordinator, _ := testCoordinator(t)
	control, err := OpenCredentialControl(path, coordinator)
	if control != nil {
		defer control.Close()
	}
	if control != nil || !errors.Is(err, ErrCredentialOwnerStale) {
		t.Fatalf("OpenCredentialControl = %v, %v, want stale-owner error", control, err)
	}
}

func listenCredentialTestPipe(t *testing.T) (string, net.Listener) {
	t.Helper()
	path := shortControlPath(t)
	pipe, sid, err := windowsCredentialPipePath(path)
	if err != nil {
		t.Fatal(err)
	}
	listener, err := winio.ListenPipe(pipe, &winio.PipeConfig{SecurityDescriptor: windowsCredentialPipeSDDL(sid)})
	if err != nil {
		t.Fatal(err)
	}
	return path, listener
}

func listenCredentialEndpointPingFixture(t *testing.T, fixture *credentialEndpointPingFixture) (string, net.Listener, func() error) {
	t.Helper()
	path, listener := listenCredentialTestPipe(t)
	fixture.generation = "generation-1"
	return path, listener, listener.Close
}

func testProbeCredentialOwner(t *testing.T, path string, timeout time.Duration) (*rpc.Client, error) {
	t.Helper()
	pipe, _, err := windowsCredentialPipePath(path)
	if err != nil {
		t.Fatal(err)
	}
	return dialWindowsCredentialOwner(t.Context(), pipe, timeout)
}

func TestCredentialEndpointProbeSharesDialAndPingDeadline(t *testing.T) {
	// go-winio opens the first connectable pipe instance when Accept runs.
	path := serveCredentialEndpointPingFixture(t, &credentialEndpointPingFixture{acceptDelay: 75 * time.Millisecond, delay: 75 * time.Millisecond})
	client, err := testProbeCredentialOwner(t, path, 100*time.Millisecond)
	if client != nil {
		defer client.Close()
		t.Fatal("dial and Ping exceeded their shared deadline")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Ping error = %v, want shared deadline timeout", err)
	}
}
