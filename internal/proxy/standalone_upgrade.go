package proxy

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
)

// Standalone Windows tasks serve requests directly. Fence the public listener
// before waiting for the same turn and background gates as a private worker.
// The MSI must keep its control connection open until it stops this exact PID.
func (s *Server) standaloneUpgrade(ctx context.Context, tcp *net.TCPListener, serving net.Listener, srv *http.Server) (*RuntimeUpgradeListener, func(), error) {
	gate, compatible := s.installUpgradeAdmission()
	if !compatible {
		return nil, nil, ErrRuntimeUpgradeUnsupported
	}
	connections := NewRuntimeUpgradeConnections()
	listener := NewRuntimeUpgradeListener(tcp)
	listener.acceptTCP = serving.Accept // retain listener attestation
	listener.SetConnectionTracker(connections)
	srv.ConnState = connections.ConnState
	srv.Handler = RuntimeUpgradeHTTPHandler(srv.Handler, gate)
	resume := func() {
		gate.Resume()
		srv.SetKeepAlivesEnabled(true)
		listener.Resume()
	}
	pause := func(ctx context.Context) error {
		if err := listener.Pause(ctx); err != nil {
			return err
		}
		srv.SetKeepAlivesEnabled(false)
		// Existing HTTP connections include accepted requests still reading
		// headers. Wait for these before sampling the final handler count.
		err := gate.Pause(ctx)
		if err == nil {
			err = connections.Admission.AwaitQuiescence(ctx)
		}
		if err == nil {
			err = gate.AwaitQuiescence(ctx)
		}
		if err != nil {
			resume()
		}
		return err
	}
	lifetime, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() {
			if recover() != nil {
				resume()
				fmt.Fprintln(os.Stderr, "cq: proxy upgrade watcher failed")
			}
		}()
		s.WatchUpgrade(lifetime, os.Getpid(), pause, resume)
	}()
	return listener, func() { stop(); <-done }, nil
}
