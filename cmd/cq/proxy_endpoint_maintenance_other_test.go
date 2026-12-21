//go:build !darwin && !linux && !freebsd && !openbsd && !netbsd && !dragonfly

package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	codexprov "github.com/jacobcxdev/cq/internal/provider/codex"
	"github.com/jacobcxdev/cq/internal/testutil"
)

// These platforms have no Unix credential owner. Keep exercising the real
// command parser, proof files, confirmations and lifecycle with a file-backed
// stand-in for the provider, and check the native unsupported result separately.
func createCLIRefusedLegacyEndpoint(t *testing.T) (proxyEndpointMaintenanceDependencies, string) {
	t.Helper()
	state := testutil.PrivateRoot(t)
	testutil.SetPrivateDir(t, state)
	path := codexprov.DefaultCredentialControlPath(state)
	if err := os.WriteFile(path, []byte("endpoint"), 0o600); err != nil {
		t.Fatal(err)
	}
	deps := endpointCLIFixture(t, state)
	before := readDirectoryInventory(t, state)
	if err := runProxyEndpointWithDependencies(t.Context(), []string{"inspect-legacy"}, deps); !errors.Is(err, codexprov.ErrCredentialEndpointMaintenanceUnsupported) {
		t.Fatalf("native endpoint inspection = %v", err)
	}
	if after := readDirectoryInventory(t, state); !slices.Equal(before, after) {
		t.Fatalf("unsupported inspection changed inventory: %v", after)
	}
	snapshot := codexprov.LegacyCredentialEndpointSnapshot{Version: 1, Path: path, State: codexprov.LegacyCredentialEndpointRefused,
		Directory: codexprov.LegacyCredentialEndpointIdentity{Inode: 1, Links: 1, Type: "directory", Mode: 0o700},
		Socket:    codexprov.LegacyCredentialEndpointIdentity{Inode: 2, Links: 1, Type: "socket", Mode: 0o600}}
	id := strings.Repeat("1", 32)
	tx := &fixtureEndpointTransition{ticket: codexprov.LegacyCredentialEndpointTransitionTicket{Version: 1, ID: id, Path: path, Directory: snapshot.Directory, Socket: snapshot.Socket,
		Lock:           codexprov.LegacyCredentialEndpointIdentity{Inode: 3, Links: 1, Type: "regular", Mode: 0o600},
		QuarantineName: "." + filepath.Base(path) + ".legacy-" + id + ".quarantine"}}
	deps.inspect = func(ctx context.Context, got string) (codexprov.LegacyCredentialEndpointSnapshot, error) {
		if got != path {
			t.Fatalf("inspection path %q", got)
		}
		return snapshot, ctx.Err()
	}
	deps.prepare = func(ctx context.Context, got string, s codexprov.LegacyCredentialEndpointSnapshot, authority codexprov.DrainAuthority) (endpointTransition, error) {
		if s != snapshot || got != path || tx.state != "" {
			t.Fatal("unexpected endpoint preparation")
		}
		if err := authority.AssertStoppedAndDrained(ctx, got); err != nil {
			return nil, err
		}
		if err := os.WriteFile(path+".lock", nil, 0o600); err != nil {
			return nil, err
		}
		if err := os.Rename(path, tx.quarantine()); err != nil {
			return nil, err
		}
		tx.state = codexprov.CredentialEndpointMaintenanceQuarantined
		return tx, nil
	}
	deps.resume = func(ctx context.Context, got string, ticket codexprov.LegacyCredentialEndpointTransitionTicket, authority codexprov.DrainAuthority) (endpointTransition, error) {
		if got != path || ticket != tx.ticket {
			t.Fatal("unexpected endpoint resume")
		}
		return tx, authority.AssertStoppedAndDrained(ctx, got)
	}
	return deps, path
}

type fixtureEndpointTransition struct {
	ticket codexprov.LegacyCredentialEndpointTransitionTicket
	state  codexprov.CredentialEndpointMaintenanceState
}

func (f *fixtureEndpointTransition) Ticket() codexprov.LegacyCredentialEndpointTransitionTicket {
	return f.ticket
}
func (f *fixtureEndpointTransition) State() codexprov.CredentialEndpointMaintenanceState {
	return f.state
}
func (f *fixtureEndpointTransition) Close() error { return nil }
func (f *fixtureEndpointTransition) quarantine() string {
	return filepath.Join(filepath.Dir(f.ticket.Path), f.ticket.QuarantineName)
}
func (f *fixtureEndpointTransition) Activate(ctx context.Context) error {
	if f.state != codexprov.CredentialEndpointMaintenanceQuarantined {
		return codexprov.ErrCredentialEndpointMaintenanceConflict
	}
	if err := os.WriteFile(f.ticket.Path+".maintenance.rollback.json", []byte(f.ticket.ID), 0o600); err != nil {
		return err
	}
	f.state = codexprov.CredentialEndpointMaintenanceActivated
	return ctx.Err()
}
func (f *fixtureEndpointTransition) Rollback(ctx context.Context) error {
	if f.state != codexprov.CredentialEndpointMaintenanceActivated {
		return codexprov.ErrCredentialEndpointMaintenanceConflict
	}
	if err := os.Rename(f.quarantine(), f.ticket.Path); err != nil {
		return err
	}
	if err := os.Remove(f.ticket.Path + ".maintenance.rollback.json"); err != nil {
		return err
	}
	f.state = codexprov.CredentialEndpointMaintenanceRolledBack
	return ctx.Err()
}
