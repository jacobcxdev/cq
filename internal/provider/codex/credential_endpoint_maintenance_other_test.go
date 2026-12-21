//go:build !darwin && !linux && !freebsd && !openbsd && !netbsd && !dragonfly

package codex

import (
	"path/filepath"
	"strings"
	"testing"
)

// Hosts without Unix socket transitions still parse the same on-disk format.
func testCredentialMaintenanceProof(t *testing.T) (LegacyCredentialEndpointSnapshot, LegacyCredentialEndpointTransitionTicket, []byte) {
	t.Helper()
	snapshot := LegacyCredentialEndpointSnapshot{
		Version: legacyCredentialEndpointSnapshotVersion, State: LegacyCredentialEndpointRefused,
		Path:      filepath.Join(t.TempDir(), "credential.sock"),
		Directory: LegacyCredentialEndpointIdentity{Device: 1, Inode: 1, UID: 1000, Links: 2, Type: "directory", Mode: 0o700},
		Socket:    LegacyCredentialEndpointIdentity{Device: 1, Inode: 2, UID: 1000, Links: 1, Type: "socket", Mode: 0o600},
	}
	id := strings.Repeat("1", 32)
	ticket := LegacyCredentialEndpointTransitionTicket{
		Version: legacyCredentialEndpointTransitionVersion, ID: id,
		Path: snapshot.Path, Directory: snapshot.Directory, Socket: snapshot.Socket,
		Lock:           LegacyCredentialEndpointIdentity{Device: 1, Inode: 3, UID: 1000, Links: 1, Type: "regular", Mode: 0o600},
		QuarantineName: ".credential.sock.legacy-" + id + ".quarantine",
	}
	hash, err := credentialEndpointMaintenanceTicketHash(ticket)
	if err != nil {
		t.Fatal(err)
	}
	data, err := encodeCredentialEndpointMaintenanceJournal(credentialEndpointMaintenanceJournal{
		Version: credentialEndpointMaintenanceJournalVersion, Generation: 1,
		State: CredentialEndpointMaintenanceQuarantined, Ticket: ticket, TicketHash: hash,
	})
	if err != nil {
		t.Fatal(err)
	}
	return snapshot, ticket, data
}
