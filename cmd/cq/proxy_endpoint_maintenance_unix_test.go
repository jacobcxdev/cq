//go:build darwin || linux || freebsd || openbsd || netbsd || dragonfly

package main

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"

	codexprov "github.com/jacobcxdev/cq/internal/provider/codex"
)

func createCLIRefusedLegacyEndpoint(t *testing.T) (proxyEndpointMaintenanceDependencies, string) {
	t.Helper()
	home, err := os.MkdirTemp("/tmp", "cq-endpoint-cli-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(home); err != nil {
			t.Error(err)
		}
	})
	state := filepath.Join(home, ".config", "cq", "state")
	if err := os.MkdirAll(state, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(state, 0o700); err != nil {
		t.Fatal(err)
	}
	path := codexprov.DefaultCredentialControlPath(state)
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	listener.SetUnlinkOnClose(false)
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(errors.Join(err, listener.Close()))
	}
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	return endpointCLIFixture(t, state), path
}
