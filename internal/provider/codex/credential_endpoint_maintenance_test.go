package codex

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func TestParseLegacyCredentialEndpointSnapshotRejectsDuplicateAndUnknownFields(t *testing.T) {
	t.Parallel()
	snapshot, _, _ := testCredentialMaintenanceProof(t)
	data, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if parsed, err := ParseLegacyCredentialEndpointSnapshot(data); err != nil || parsed != snapshot {
		t.Fatalf("valid snapshot = %+v, %v", parsed, err)
	}
	duplicate := append([]byte(`{"version":1,`), data[1:]...)
	if _, err := ParseLegacyCredentialEndpointSnapshot(duplicate); err == nil {
		t.Fatal("duplicate version error = nil")
	}
	unknown := append(data[:len(data)-1], []byte(`,"unknown":true}`)...)
	if _, err := ParseLegacyCredentialEndpointSnapshot(unknown); err == nil {
		t.Fatal("unknown field error = nil")
	}
}

func TestParseLegacyCredentialEndpointTransitionTicketRejectsNonCanonicalProofs(t *testing.T) {
	t.Parallel()
	_, ticket, _ := testCredentialMaintenanceProof(t)
	data, err := json.Marshal(ticket)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ParseLegacyCredentialEndpointTransitionTicket(data); err != nil {
		t.Fatalf("parse valid ticket: %v", err)
	}
	invalid := [][]byte{
		append([]byte(`{"version":1,`), data[1:]...),
		append(data[:len(data)-1:len(data)-1], []byte(`,"unknown":true}`)...),
		append(append([]byte(nil), data...), []byte(` {}`)...),
	}
	for index, candidate := range invalid {
		if _, err := ParseLegacyCredentialEndpointTransitionTicket(candidate); err == nil {
			t.Fatalf("invalid ticket %d parsed successfully", index)
		}
	}
}

func TestCredentialEndpointMaintenanceJournalAcceptsReversibleStates(t *testing.T) {
	t.Parallel()
	_, _, data := testCredentialMaintenanceProof(t)
	journal, err := decodeCredentialEndpointMaintenanceJournal(data)
	if err != nil {
		t.Fatal(err)
	}
	for _, state := range []CredentialEndpointMaintenanceState{"activating", "activated", "finalising"} {
		candidate := journal
		candidate.Generation++
		candidate.State = state
		if state == CredentialEndpointMaintenanceFinalising {
			candidate.Owner = &credentialEndpointMaintenanceOwnerProof{
				Generation:    strings.Repeat("a", 32),
				Socket:        journal.Ticket.Socket,
				SidecarFile:   journal.Ticket.Lock,
				SidecarSHA256: strings.Repeat("b", 64),
			}
		}
		encoded, err := encodeCredentialEndpointMaintenanceJournal(candidate)
		if err != nil {
			t.Fatalf("encode state %q: %v", state, err)
		}
		decoded, err := decodeCredentialEndpointMaintenanceJournal(encoded)
		if err != nil {
			t.Fatalf("decode state %q: %v", state, err)
		}
		if !reflect.DeepEqual(decoded, candidate) {
			t.Fatalf("decoded state %q = %#v, want %#v", state, decoded, candidate)
		}
	}
}

func TestCredentialEndpointMaintenanceRecordRequiresStrictOwnerField(t *testing.T) {
	t.Parallel()
	_, _, data := testCredentialMaintenanceProof(t)
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatal(err)
	}
	if owner, exists := fields["owner"]; !exists || string(owner) != "null" {
		t.Fatalf("prepared owner field = %s, exists=%t; want required null", owner, exists)
	}

	delete(fields, "owner")
	missingOwner, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := decodeCredentialEndpointMaintenanceJournal(missingOwner); err == nil {
		t.Fatal("record without owner field decoded successfully")
	}

	journal, err := decodeCredentialEndpointMaintenanceJournal(data)
	if err != nil {
		t.Fatal(err)
	}
	socket, err := json.Marshal(journal.Ticket.Socket)
	if err != nil {
		t.Fatal(err)
	}
	sidecarFile, err := json.Marshal(journal.Ticket.Lock)
	if err != nil {
		t.Fatal(err)
	}
	fields["state"] = json.RawMessage(`"activated"`)
	fields["generation"] = json.RawMessage(`3`)
	fields["owner"] = json.RawMessage(fmt.Sprintf(
		`{"generation":"%s","socket":%s,"sidecar_file":%s,"sidecar_sha256":"%s"}`,
		strings.Repeat("a", 32), socket, sidecarFile, strings.Repeat("b", 64),
	))
	boundOwner, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := decodeCredentialEndpointMaintenanceJournal(boundOwner); err != nil {
		t.Fatalf("strict bound-owner record rejected: %v", err)
	}

	fields["owner"] = append(fields["owner"][:len(fields["owner"])-1], []byte(`,"unknown":true}`)...)
	unknownOwner, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := decodeCredentialEndpointMaintenanceJournal(unknownOwner); err == nil {
		t.Fatal("record with unknown owner field decoded successfully")
	}
}
