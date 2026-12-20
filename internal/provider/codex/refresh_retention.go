package codex

import (
	"errors"
	"os"
	"strings"
)

type refreshFileRetirer interface {
	ListRefreshFiles() ([]string, error)
	RemoveRefreshFile(name string, prior CredentialAuthorityIdentity) error
}

// pruneCompletedRefresh runs under the exclusive credential owner lock, before
// selecting another rotation. Retain both heads and the entire current rotation.
func pruneCompletedRefresh(mutation *RefreshMutationStore, owner *CredentialOwnerStore) error {
	m, o := mutation.chain, owner.chain
	fs, ok := m.backend.(refreshFileRetirer)
	if !ok {
		return nil
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, c := range []*credentialAuthorityChain{m, o} {
		if c.release != nil || c.anchor == nil || c.anchor.Phase != "terminal" {
			return nil
		}
		// A cached terminal head cannot authorise cleanup after another
		// process has selected a new operation or a receipt has disappeared.
		head := &credentialAuthorityChain{ctx: c.ctx, backend: c.backend, kind: c.kind, key: c.key}
		if err := head.reopenUnderGate(); err != nil {
			return err
		}
		if head.anchor == nil || *head.anchor != *c.anchor || head.anchorID != c.anchorID || head.receipt == nil ||
			head.receipt.ValueDigest != head.selected.ValueDigest || head.receiptDigest != c.receiptDigest {
			return nil
		}
	}
	if m.anchor.OperationID != o.anchor.OperationID || m.selected.ValueDigest != o.receiptDigest ||
		o.selected.ValueDigest != o.selected.PreviousDigest {
		return nil
	}

	names, err := fs.ListRefreshFiles()
	if err != nil {
		return err
	}
	for _, name := range names {
		if !strings.HasPrefix(name, m.kind+"-object-") || len(name) != len(m.objectName(""))+64 {
			continue
		}
		body, id, err := m.backend.Read(m.ctx, name, 512<<10)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		terminal, digest, err := m.openObject(body)
		if err != nil || m.objectName(digest) != name || terminal.Phase != "terminal" || terminal.Kind != m.kind+"_object_v1" || terminal.OperationID == m.anchor.OperationID {
			continue
		}
		if err := retireRefreshFiles(m, owner, fs, terminal); err != nil {
			return err
		}
		// Keep the authenticated terminal marker until all its dependencies
		// are retired so that an interrupted cleanup can resume.
		if err := fs.RemoveRefreshFile(name, id); err != nil {
			return err
		}
	}
	return nil
}

func retireRefreshFiles(m *credentialAuthorityChain, owner *CredentialOwnerStore, fs refreshFileRetirer, terminal credentialAuthorityObject) error {
	op, o := terminal.OperationID, owner.chain
	// Check the complete set before unlinking anything. Dependencies are
	// removed first so that the remaining records still identify their children.
	type file struct {
		name  string
		prior CredentialAuthorityIdentity
	}
	var obsolete []file
	collect := func(name string, verify func([]byte) bool) error {
		body, id, err := m.backend.Read(m.ctx, name, credentialOwnerRefreshResultEnvelopeMaxBytes)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if !verify(body) {
			return errors.New("refresh retirement record mismatch")
		}
		obsolete = append(obsolete, file{name, id})
		return nil
	}
	continuationName := owner.continuationName(op)
	body, id, err := m.backend.Read(m.ctx, continuationName, 64<<10)
	if err == nil {
		cont, err := owner.openContinuation(body)
		if err != nil || cont.OperationID != op {
			return errors.New("refresh retirement continuation mismatch")
		}
		for _, child := range []struct{ kind, digest string }{{"reservation", cont.ReservationDigest}, {"capacity-lease", cont.CapacityLeaseDigest}} {
			if err := collect("refresh-"+child.kind+"-"+child.digest+".json", func(body []byte) bool {
				return framedSHA256("cq/credential-owner/refresh-mutation/"+child.kind+"/v1\x00", body) == child.digest
			}); err != nil {
				return err
			}
		}
		obsolete = append(obsolete, file{continuationName, id})
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	collectObject := func(c *credentialAuthorityChain, digest string) error {
		return collect(c.objectName(digest), func(body []byte) bool {
			obj, d, err := c.openObject(body)
			return err == nil && obj.OperationID == op && d == digest && obj.Kind == c.kind+"_object_v1"
		})
	}
	if err := collectObject(m, terminal.PreviousDigest); err != nil {
		return err
	}
	if err := collect(m.receiptName(op), func(body []byte) bool {
		receipt, _, err := m.openObject(body)
		return err == nil && receipt.OperationID == op && receipt.Phase == "receipt" && receipt.ValueDigest == terminal.ValueDigest && receipt.PreviousDigest == terminal.PreviousDigest
	}); err != nil {
		return err
	}

	name := o.receiptName(op)
	body, id, err = m.backend.Read(m.ctx, name, 64<<10)
	if errors.Is(err, os.ErrNotExist) && len(obsolete) == 0 {
		// Only the terminal marker remains after an interrupted retirement.
		return nil
	}
	if err != nil {
		return err
	}
	receipt, digest, err := o.openObject(body)
	if err != nil || digest != terminal.ValueDigest || receipt.OperationID != op || receipt.Phase != "receipt" || receipt.ValueDigest != receipt.PreviousDigest {
		return errors.New("refresh retirement receipt mismatch")
	}
	commit := receipt.ValueDigest
	if err := collect(owner.resultName(op), func(body []byte) bool {
		if _, err := owner.openRefreshAttempt(body, op, commit); err == nil {
			return true
		}
		_, err := owner.openRefreshResult(body, op, commit)
		return err == nil
	}); err != nil {
		return err
	}
	if err := collectObject(o, commit); err != nil {
		return err
	}
	// The terminal and receipt objects have the same signed bindings.
	// Reconstruct the exact terminal filename without matching by prefix.
	receipt.Kind, receipt.Phase, receipt.MAC = o.kind+"_object_v1", "terminal", ""
	_, _, digest, err = o.sealObject(receipt)
	if err != nil {
		return err
	}
	if err := collectObject(o, digest); err != nil {
		return err
	}
	for _, f := range append(obsolete, file{name, id}) {
		if err := fs.RemoveRefreshFile(f.name, f.prior); err != nil {
			return err
		}
	}
	return nil
}
