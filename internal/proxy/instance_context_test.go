package proxy

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/jacobcxdev/cq/internal/fsutil"
	"github.com/jacobcxdev/cq/internal/testutil"
)

func TestInstanceContextOpensValidatedRootAndExpectedIdentity(t *testing.T) {
	root := makeInstanceRoot(t, "candidate")
	fs := testutil.PrivateFS(t, filepath.Dir(root))
	reader := staticInstanceIdentityReader{identity: ProxyInstanceIdentity{ProxyInstanceID: "candidate-1", Role: ProxyInstanceCandidate}}
	instance, err := OpenInstanceContext(root, "candidate-1", WithInstanceIdentityReader(reader), WithInstanceFileSystem(fs))
	if err != nil {
		t.Fatal(err)
	}
	defer instance.Close()
	if instance.Root != root || instance.Basename != "candidate" || instance.Identity.ProxyInstanceID != "candidate-1" {
		t.Fatalf("context = %#v", instance)
	}
}

func TestInstanceContextRejectsTraversalSymlinkAndUnsafeMode(t *testing.T) {
	root := makeInstanceRoot(t, "instance")
	fs := testutil.PrivateFS(t, filepath.Dir(root))
	reader := staticInstanceIdentityReader{identity: ProxyInstanceIdentity{ProxyInstanceID: "instance-1", Role: ProxyInstancePrimary}}
	if _, err := OpenInstanceContext(root+string(filepath.Separator)+".."+string(filepath.Separator)+"instance", "instance-1", WithInstanceIdentityReader(reader), WithInstanceFileSystem(fs)); err == nil {
		t.Fatal("lexically unclean root accepted")
	}
	link := filepath.Join(filepath.Dir(root), "link")
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenInstanceContext(link, "instance-1", WithInstanceIdentityReader(reader), WithInstanceFileSystem(fs)); err == nil {
		t.Fatal("symlink root accepted")
	}
	testutil.SetMode(t, root, 0o755)
	if _, err := OpenInstanceContext(root, "instance-1", WithInstanceIdentityReader(reader), WithInstanceFileSystem(fs)); err == nil {
		t.Fatal("unsafe root mode accepted")
	}
}

func TestInstanceContextRejectsIdentityAndPrimaryCandidateConfusion(t *testing.T) {
	root := makeInstanceRoot(t, "default")
	fs := testutil.PrivateFS(t, filepath.Dir(root))
	reader := staticInstanceIdentityReader{identity: ProxyInstanceIdentity{ProxyInstanceID: "candidate-1", Role: ProxyInstanceCandidate}}
	if _, err := OpenInstanceContext(root, "other", WithInstanceIdentityReader(reader), WithInstanceFileSystem(fs)); !errors.Is(err, ErrProxyInstanceMismatch) {
		t.Fatalf("identity mismatch error = %v", err)
	}
	if _, err := OpenInstanceContext(root, "candidate-1", WithInstanceIdentityReader(reader), WithInstanceFileSystem(fs), WithReservedPrimaryRoot(root)); !errors.Is(err, ErrProxyInstanceRoleConfusion) {
		t.Fatalf("role confusion error = %v", err)
	}
}

func TestInstanceContextCandidateAllowsAbsentReservedPrimaryChild(t *testing.T) {
	parent := testutil.PrivateRoot(t)
	testutil.SetPrivateDir(t, parent)
	if err := os.Chmod(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	candidateRoot := filepath.Join(parent, "candidate")
	if err := os.Mkdir(candidateRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	testutil.SetPrivateDir(t, candidateRoot)
	reservedRoot := filepath.Join(parent, "default")
	fs := testutil.PrivateFS(t, parent)
	reader := staticInstanceIdentityReader{identity: ProxyInstanceIdentity{ProxyInstanceID: "candidate-1", Role: ProxyInstanceCandidate}}
	instance, err := OpenInstanceContext(candidateRoot, "candidate-1", WithInstanceIdentityReader(reader), WithInstanceFileSystem(fs), WithReservedPrimaryRoot(reservedRoot))
	if err != nil {
		t.Fatal(err)
	}
	defer instance.Close()
	if _, err := os.Lstat(reservedRoot); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("reserved primary child was created: %v", err)
	}
}

func TestInstanceContextRejectsReservedPrimaryAlias(t *testing.T) {
	base := testutil.PrivateRoot(t)
	if err := os.Chmod(base, 0o700); err != nil {
		t.Fatal(err)
	}
	parent := filepath.Join(base, "instances")
	if err := os.Mkdir(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	testutil.SetPrivateDir(t, parent)
	root := filepath.Join(parent, "default")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	testutil.SetPrivateDir(t, root)
	// Unix opens the final parent without following links. Exercise an
	// ancestor alias, so the different paths reach the same directory.
	alias := filepath.Join(filepath.Dir(base), "redirect")
	source, suffix := base, filepath.Join("instances", "default")
	if runtime.GOOS == "windows" {
		// Keep the reparse point inside the pinned fixture root.
		alias, source, suffix = filepath.Join(base, "redirect"), parent, "default"
	}
	if err := os.Symlink(source, alias); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(alias) })
	reservedAlias := filepath.Join(alias, suffix)
	fs := testutil.PrivateFS(t, filepath.Dir(root))
	reader := staticInstanceIdentityReader{identity: ProxyInstanceIdentity{ProxyInstanceID: "candidate-1", Role: ProxyInstanceCandidate}}
	if runtime.GOOS == "windows" {
		// Windows secure directory opens reject reparse points before role checks.
		if _, err := OpenInstanceContext(root, "candidate-1", WithInstanceIdentityReader(reader), WithInstanceFileSystem(fs), WithReservedPrimaryRoot(reservedAlias)); !errors.Is(err, fsutil.ErrUnsafeSecurePath) {
			t.Fatalf("reserved reparse point error = %v", err)
		}
		reservedAlias = filepath.Join(base, "INSTANCES", "default")
	}
	if _, err := OpenInstanceContext(root, "candidate-1", WithInstanceIdentityReader(reader), WithInstanceFileSystem(fs), WithReservedPrimaryRoot(reservedAlias)); !errors.Is(err, ErrProxyInstanceRoleConfusion) {
		t.Fatalf("reserved alias error = %v", err)
	}
}

func TestInstanceContextCloseReleasesRetainedCapabilities(t *testing.T) {
	filesystem := fsutil.NewMemFS()
	if err := filesystem.MkdirAll(testutil.Abs("/parent/root"), 0o700); err != nil {
		t.Fatal(err)
	}
	reader := staticInstanceIdentityReader{identity: ProxyInstanceIdentity{ProxyInstanceID: "instance-1", Role: ProxyInstancePrimary}}
	instance, err := OpenInstanceContext(testutil.Abs("/parent/root"), "instance-1", WithInstanceFileSystem(filesystem), WithInstanceIdentityReader(reader))
	if err != nil {
		t.Fatal(err)
	}
	if err := instance.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := instance.RootDirectory.Stat(); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("root descriptor remains usable: %v", err)
	}
}

func TestInstanceContextRejectsReplacedParent(t *testing.T) {
	root := makeInstanceRoot(t, "instance")
	filesystem := &replacingInstanceFileSystem{OSFileSystem: testutil.PrivateFS(t, filepath.Dir(root)), parent: filepath.Dir(root)}
	reader := staticInstanceIdentityReader{identity: ProxyInstanceIdentity{ProxyInstanceID: "instance-1", Role: ProxyInstancePrimary}}
	if _, err := OpenInstanceContext(root, "instance-1", WithInstanceFileSystem(filesystem), WithInstanceIdentityReader(reader)); !errors.Is(err, fsutil.ErrUnsafeSecurePath) {
		t.Fatalf("replaced parent error = %v", err)
	}
}

type staticInstanceIdentityReader struct {
	identity ProxyInstanceIdentity
	err      error
}

type replacingInstanceFileSystem struct {
	fsutil.OSFileSystem
	parent string
	opens  int
}

func (filesystem *replacingInstanceFileSystem) OpenSecureDirectory(name string) (fsutil.SecureDirectory, error) {
	filesystem.opens++
	if filesystem.opens == 2 && name == filesystem.parent {
		replaced := filesystem.parent + ".replaced"
		if err := os.Rename(filesystem.parent, replaced); err != nil {
			return nil, err
		}
		if err := os.Mkdir(filesystem.parent, 0o700); err != nil {
			return nil, err
		}
		opened, err := filesystem.OSFileSystem.OpenSecureDirectory(name)
		if err != nil {
			return nil, err
		}
		if err := os.Remove(filesystem.parent); err != nil {
			_ = opened.Close()
			return nil, err
		}
		if err := os.Rename(replaced, filesystem.parent); err != nil {
			_ = opened.Close()
			return nil, err
		}
		return opened, nil
	}
	return filesystem.OSFileSystem.OpenSecureDirectory(name)
}

func (reader staticInstanceIdentityReader) ReadProxyInstanceIdentity(_ context.Context, _ fsutil.SecureDirectory) (ProxyInstanceIdentity, error) {
	return reader.identity, reader.err
}

func makeInstanceRoot(t *testing.T, basename string) string {
	t.Helper()
	parent := testutil.PrivateRoot(t)
	testutil.SetPrivateDir(t, parent)
	if err := os.Chmod(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(parent, basename)
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	testutil.SetPrivateDir(t, root)
	return root
}
