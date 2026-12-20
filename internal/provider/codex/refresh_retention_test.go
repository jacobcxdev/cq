package codex

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"testing"
)

type refreshRetentionBackend struct {
	*memoryCredentialAuthorityBackend
	replaceAt int
	removed   int
}

func (b *refreshRetentionBackend) ListRefreshFiles() ([]string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Sorted(maps.Keys(b.entries)), nil
}

func (b *refreshRetentionBackend) RemoveRefreshFile(name string, prior CredentialAuthorityIdentity) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	entry, ok := b.entries[name]
	if b.replaceAt == b.removed+1 {
		entry.identity.Inode++
		b.entries[name] = entry
		b.replaceAt = 0
	}
	if !ok || prior != entry.identity {
		return errors.New("file changed before retirement")
	}
	delete(b.entries, name)
	b.removed++
	return nil
}

func openRetentionStores(t *testing.T, b *refreshRetentionBackend) (*RefreshMutationStore, *CredentialOwnerStore) {
	t.Helper()
	m, err := OpenRefreshMutationStore(t.Context(), b, make([]byte, 32), nil)
	if err != nil {
		t.Fatal(err)
	}
	o, err := OpenCredentialOwnerStore(t.Context(), newMemoryCredentialAuthorityBackendSharing(b.memoryCredentialAuthorityBackend), make([]byte, 32), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = m.Close()
		_ = o.Close()
	})
	return m, o
}

func completeRetentionRefresh(t *testing.T, m *RefreshMutationStore, o *CredentialOwnerStore, op string) RefreshMutationRecovery {
	t.Helper()
	_, err := m.SelectRefreshMutation(op, CandidateRef{AccountKey: "account", CandidateID: "candidate"}, "revision", fullRefreshMutationCapacity())
	if err != nil {
		t.Fatal(err)
	}
	r, ok, err := m.RecoverSelectedRefreshMutation()
	if err != nil || !ok {
		t.Fatalf("missing selection: %v", err)
	}
	commit, err := o.PublishCommit(op, r.Selection.ReservationDigest, r.Selection.CapacityLeaseDigest)
	if err != nil {
		t.Fatal(err)
	}
	if err := o.PublishRefreshAttempt(op, commit); err != nil {
		t.Fatal(err)
	}
	if err := o.PublishRefreshResult(op, commit, CredentialOwnerRefreshResult{ExpiresIn: 123}); err != nil {
		t.Fatal(err)
	}
	receipt, err := o.PublishReceipt(op, commit)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.CompleteRefreshMutation(op, receipt); err != nil {
		t.Fatal(err)
	}
	return r
}

func TestPruneCompletedRefreshBoundsJournalAndPreservesRecovery(t *testing.T) {
	b := &refreshRetentionBackend{memoryCredentialAuthorityBackend: newMemoryCredentialAuthorityBackend()}
	m, o := openRetentionStores(t, b)
	foreign := []string{"owner.lock", "refresh-mutation-object-unknown.json", "commit-receipt-unknown.json", "refresh-reservation-unknown.json"}
	for _, name := range foreign {
		if _, err := b.PublishImmutable(t.Context(), name, []byte("unrelated")); err != nil {
			t.Fatal(err)
		}
	}
	var latest RefreshMutationRecovery
	for i := range 64 {
		latest = completeRetentionRefresh(t, m, o, fmt.Sprintf("op%d", i))
		if err := pruneCompletedRefresh(m, o); err != nil {
			t.Fatal(err)
		}
		if len(b.entries) != 12+len(foreign) {
			t.Fatalf("after op %d: %d files", i, len(b.entries))
		}
	}
	for _, name := range foreign {
		if _, ok := b.entries[name]; !ok {
			t.Fatalf("removed unrelated file %s", name)
		}
	}
	_, reopened := openRetentionStores(t, b)
	got, err := reopened.RecoverRefresh(latest)
	if err != nil || got.Result == nil || got.Result.ExpiresIn != 123 {
		t.Fatalf("current rotation no longer recoverable: %v", err)
	}
}

func TestPruneCompletedRefreshRequiresMatchedTerminalHeads(t *testing.T) {
	for _, tc := range []string{"selected", "missing receipt", "invalid prior receipt", "stale heads", "different operations", "wrong receipt"} {
		t.Run(tc, func(t *testing.T) {
			b := &refreshRetentionBackend{memoryCredentialAuthorityBackend: newMemoryCredentialAuthorityBackend()}
			m, o := openRetentionStores(t, b)
			completeRetentionRefresh(t, m, o, "old")
			completeRetentionRefresh(t, m, o, "latest")
			switch tc {
			case "invalid prior receipt":
				b.entries[o.chain.receiptName("old")].body[1] ^= 1
			case "stale heads":
				newerM, newerO := openRetentionStores(t, b)
				completeRetentionRefresh(t, newerM, newerO, "newer")
			case "missing receipt":
				delete(b.entries, o.chain.receiptName("latest"))
			case "selected", "different operations", "wrong receipt":
				sel, err := m.SelectRefreshMutation("new", CandidateRef{CandidateID: "candidate"}, "revision", fullRefreshMutationCapacity())
				if err != nil {
					t.Fatal(err)
				}
				if tc == "wrong receipt" {
					commit, err := o.PublishCommit("new", sel.ReservationDigest, sel.CapacityLeaseDigest)
					if err != nil {
						t.Fatal(err)
					}
					if _, err := o.PublishReceipt("new", commit); err != nil {
						t.Fatal(err)
					}
				}
				if tc != "selected" {
					if _, err := m.CompleteRefreshMutation("new", "wrong"); err != nil {
						t.Fatal(err)
					}
				}
			}
			_ = pruneCompletedRefresh(m, o)
			if b.removed != 0 {
				t.Fatalf("removed %d files", b.removed)
			}
		})
	}
}

func TestPruneCompletedRefreshRetriesChangedIdentity(t *testing.T) {
	for i := 1; i <= 10; i++ {
		b := &refreshRetentionBackend{memoryCredentialAuthorityBackend: newMemoryCredentialAuthorityBackend(), replaceAt: i}
		m, o := openRetentionStores(t, b)
		completeRetentionRefresh(t, m, o, "old")
		completeRetentionRefresh(t, m, o, "latest")
		if err := pruneCompletedRefresh(m, o); err == nil || b.removed != i-1 {
			t.Fatalf("deletion %d did not stop on changed identity", i)
		}
		m, o = openRetentionStores(t, b)
		if err := pruneCompletedRefresh(m, o); err != nil || len(b.entries) != 12 {
			t.Fatalf("retry after file %d left %d files: %v", i, len(b.entries), err)
		}
	}
}
