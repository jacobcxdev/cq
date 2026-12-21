package proxy

import (
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/jacobcxdev/cq/internal/fsutil"
)

func (backend *ProductionLifecycleBackend) retainLifecycleDescription(directory fsutil.SecureDirectory, name string, mode LifecycleLockMode, file lifecycleDescriptionFile, afterLock func() error) (LifecycleLockDescription, error) {
	closeFile := true
	defer func() {
		if closeFile {
			_ = file.Close()
		}
	}()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	identity, err := stableAuthorityLockIdentity(backend.inspector, info)
	if err != nil {
		return nil, err
	}
	fd := file.Fd()
	if err := lockLifecycleFile(fd, mode); err != nil {
		return nil, err
	}
	if afterLock != nil {
		if err := afterLock(); err != nil {
			_ = unlockLifecycleFile(fd, mode)
			return nil, err
		}
	}
	pathHandle, err := directory.OpenNoFollow(name)
	if err != nil {
		_ = unlockLifecycleFile(fd, mode)
		return nil, err
	}
	pathInfo, pathErr := pathHandle.Stat()
	pathCloseErr := pathHandle.Close()
	var pathIdentity fsutil.SecureFileIdentity
	var identityErr error
	if pathErr == nil {
		pathIdentity, identityErr = stableAuthorityLockIdentity(backend.inspector, pathInfo)
	}
	if pathErr != nil || pathCloseErr != nil || identityErr != nil || pathIdentity != identity {
		_ = unlockLifecycleFile(fd, mode)
		return nil, fmt.Errorf("%w: lifecycle lock path identity", fsutil.ErrUnsafeSecurePath)
	}
	if err := validateAuthorityDirectory(backend.inspector, directory); err != nil {
		_ = unlockLifecycleFile(fd, mode)
		return nil, err
	}
	descriptionRandom := make([]byte, 16)
	if _, err := io.ReadFull(backend.random, descriptionRandom); err != nil {
		_ = unlockLifecycleFile(fd, mode)
		return nil, err
	}
	closeFile = false
	return &productionLifecycleDescription{file: file, fd: fd, identity: identity, id: hex.EncodeToString(descriptionRandom), mode: mode}, nil
}

type productionLifecycleDescription struct {
	mu       sync.Mutex
	file     lifecycleDescriptionFile
	fd       uintptr
	identity fsutil.SecureFileIdentity
	id       string
	mode     LifecycleLockMode
	closed   bool
}

func (description *productionLifecycleDescription) Identity() fsutil.SecureFileIdentity {
	return description.identity
}
func (description *productionLifecycleDescription) DescriptionID() string { return description.id }
func (description *productionLifecycleDescription) Mode() LifecycleLockMode {
	description.mu.Lock()
	defer description.mu.Unlock()
	return description.mode
}
func (description *productionLifecycleDescription) DowngradeToShared() error {
	description.mu.Lock()
	defer description.mu.Unlock()
	if description.closed || description.mode != LifecycleExclusive {
		return ErrLifecycleLockMode
	}
	if err := downgradeLifecycleFile(description.fd); err != nil {
		return err
	}
	description.mode = LifecycleShared
	return nil
}
func (description *productionLifecycleDescription) Close() error {
	description.mu.Lock()
	defer description.mu.Unlock()
	if description.closed {
		return nil
	}
	description.closed = true
	return errors.Join(unlockLifecycleFile(description.fd, description.mode), description.file.Close())
}
