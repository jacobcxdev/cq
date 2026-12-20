package proxy

import (
	"context"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"

	"github.com/jacobcxdev/cq/internal/fsutil"
	providerCodex "github.com/jacobcxdev/cq/internal/provider/codex"
)

// OpenCodexRefreshAuthority binds the two journal lanes to the credential
// endpoint owner. Both lanes must see the same reservations, even when the
// optional proxy resilience store is disabled.
func OpenCodexRefreshAuthority(ctx context.Context, owner providerCodex.CredentialOwnerCapability, fs fsutil.DurableFileSystem, stateDir string) (caps providerCodex.CredentialAuthorityCapabilities, closeAuthority func() error, err error) {
	if err := ctx.Err(); err != nil {
		return caps, nil, err
	}
	if owner == nil || !filepath.IsAbs(stateDir) {
		return caps, nil, providerCodex.ErrCredentialAuthorityUnavailable
	}
	if err := owner.AssertOwner(); err != nil {
		return caps, nil, err
	}
	inspector, ok := fs.(fsutil.SecurePathInspector)
	opener, canOpen := fs.(fsutil.SecureDirectoryOpener)
	if !ok || !canOpen {
		return caps, nil, fsutil.ErrSecureCapabilityUnavailable
	}
	root := filepath.Join(stateDir, "codex-refresh")
	if err := fsutil.EnsureSecureDirectory(fs, root); err != nil {
		return caps, nil, err
	}
	dir, err := opener.OpenSecureDirectory(root)
	if err != nil {
		return caps, nil, err
	}
	var locks []*SelectorCASLock
	closeAll := func() error {
		var err error
		for i := len(locks) - 1; i >= 0; i-- {
			err = errors.Join(err, locks[i].Close())
		}
		return errors.Join(err, dir.Close())
	}
	defer func() {
		if err != nil {
			clear(caps.RootKey)
			err = errors.Join(err, closeAll())
		}
	}()
	caps.RootKey, err = codexRefreshKey(inspector, dir)
	if err != nil {
		return caps, nil, err
	}
	for _, name := range []string{"refresh-mutation.lock", "refresh-selector.lock", "credential-mutation.lock", "credential-selector.lock"} {
		lock, err := AcquireSelectorCASLock(inspector, dir, name)
		if err != nil {
			return caps, nil, err
		}
		locks = append(locks, lock)
	}
	caps.RefreshMutationBackend, err = NewCredentialAuthorityFSBackend(inspector, dir, rand.Reader, locks[0], locks[1])
	if err != nil {
		return caps, nil, err
	}
	caps.CredentialOwnerBackend, err = NewCredentialAuthorityFSBackend(inspector, dir, rand.Reader, locks[2], locks[3])
	if err != nil {
		return caps, nil, err
	}
	caps.Role = providerCodex.CredentialAuthorityPrimary
	caps.LifecycleBound = true
	return caps, closeAll, nil
}

func codexRefreshKey(inspector fsutil.SecurePathInspector, dir fsutil.SecureDirectory) ([]byte, error) {
	const name = "authority.key"
	key, _, err := fsutil.ReadSecureFileInDirectoryWithIdentity(inspector, dir, name, 33)
	if errors.Is(err, os.ErrNotExist) {
		// A missing key in a populated journal must never silently start a new lineage.
		reader, ok := dir.(fsutil.SecureDirectoryReader)
		if !ok {
			return nil, fsutil.ErrSecureCapabilityUnavailable
		}
		entries, err := reader.ReadDir()
		if err != nil {
			return nil, err
		}
		if len(entries) != 0 {
			return nil, errors.New("Codex refresh journal key missing")
		}
		key = make([]byte, 32)
		rand.Read(key)
		if err := fsutil.SecureAtomicCreateInDirectory(inspector, dir, name, key); err != nil {
			clear(key)
			return nil, err
		}
		return key, nil
	}
	if err != nil {
		return nil, err
	}
	if len(key) != 32 {
		clear(key)
		return nil, errors.New("invalid Codex refresh journal key")
	}
	return key, nil
}

func (b *CredentialAuthorityFSBackend) ListRefreshFiles() ([]string, error) {
	reader, ok := b.directory.(fsutil.SecureDirectoryReader)
	if !ok {
		return nil, fsutil.ErrSecureCapabilityUnavailable
	}
	entries, err := reader.ReadDir()
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() {
			names = append(names, entry.Name())
		}
	}
	return names, nil
}

func (b *CredentialAuthorityFSBackend) RemoveRefreshFile(name string, prior providerCodex.CredentialAuthorityIdentity) error {
	remover, ok := b.directory.(fsutil.IdentityBoundRemover)
	if !ok {
		return fsutil.ErrSecureCapabilityUnavailable
	}
	stable := stableCodexAuthorityIdentity(prior)
	if err := b.publisher.requirePrior(b.directory, name, stable); err != nil {
		return err
	}
	if err := remover.RemoveChecked(name, stable.File); err != nil {
		return err
	}
	return b.directory.Sync()
}
