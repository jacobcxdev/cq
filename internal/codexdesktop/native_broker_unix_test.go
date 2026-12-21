//go:build !windows

package codexdesktop

import (
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func nativeBrokerTestPath(root string) string {
	return filepath.Join(root, nativeSocketName)
}

func nativeEndpointClosed(root string) bool {
	_, err := os.Lstat(nativeBrokerTestPath(root))
	return os.IsNotExist(err)
}

func makeNativeEndpointPublic(t *testing.T, root string) {
	t.Helper()
	path := nativeBrokerTestPath(root)
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatal("socket not private")
	}
	if err := os.Chmod(path, 0o666); err != nil {
		t.Fatal(err)
	}
}

func abandonedNativeSocket(t *testing.T, root string) string {
	t.Helper()
	path := nativeBrokerTestPath(root)
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	listener.SetUnlinkOnClose(false)
	if err := os.Chmod(path, 0o600); err != nil {
		listener.Close()
		t.Fatal(err)
	}
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestNativeBrokerPreservesLiveLegacyListener(t *testing.T) {
	root := nativeTestRoot(t)
	path := nativeBrokerTestPath(root)
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	before, _ := os.Lstat(path)
	if b, err := newNativeBroker(root); err == nil {
		b.close()
		t.Fatal("replaced live listener without a broker lock")
	}
	after, err := os.Lstat(path)
	if err != nil || !os.SameFile(before, after) {
		t.Fatal("live listener path changed")
	}
	conn, err := net.DialTimeout("unix", path, time.Second)
	if err != nil {
		t.Fatal("live listener became unreachable")
	}
	conn.Close()
}

func TestNativeBrokerRejectsUnsafeLockWithoutChangingSocket(t *testing.T) {
	root := nativeTestRoot(t)
	path := abandonedNativeSocket(t, root)
	before, _ := os.Lstat(path)
	lock := filepath.Join(root, "native-debug.lock")
	if err := os.Symlink(filepath.Join(root, "elsewhere"), lock); err != nil {
		t.Fatal(err)
	}
	if b, err := newNativeBroker(root); err == nil {
		b.close()
		t.Fatal("unsafe broker lock accepted")
	}
	after, err := os.Lstat(path)
	if err != nil || !os.SameFile(before, after) {
		t.Fatal("socket changed without a verified lock")
	}
}

func nativeLifetimeSettings(t *testing.T) Settings {
	t.Helper()
	_, s := installationFixture(t)
	executable := nativeAppExecutable(&s)
	if err := os.MkdirAll(filepath.Dir(executable), 0o700); err != nil {
		t.Fatal(err)
	}
	source, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	input, err := os.Open(source)
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	output, err := os.OpenFile(executable, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o700)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = io.Copy(output, input); err != nil {
		t.Fatal(err)
	}
	if err = output.Close(); err != nil {
		t.Fatal(err)
	}
	return s
}

func nativeLifetimeInput(*testing.T) *os.File { return os.NewFile(3, "cdp-input") }

func startLifetimeChild(executable string, args, env []string, input, output *os.File) (*os.Process, error) {
	return startNativeApp(executable, args, env, input, output)
}
