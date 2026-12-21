package codexdesktop

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Microsoft/go-winio"
	"github.com/jacobcxdev/cq/internal/testutil"
	"golang.org/x/sys/windows"
)

// Named pipes disappear with the last handle. The persistent ownership
// record on Windows is the adjacent lock file.
func nativeBrokerTestPath(root string) string {
	return filepath.Join(root, "native-debug.lock")
}

func nativeEndpointClosed(root string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	conn, err := nativeDial(ctx, root)
	if err == nil {
		conn.Close()
	}
	return errors.Is(err, windows.ERROR_FILE_NOT_FOUND) || errors.Is(err, os.ErrNotExist)
}

func makeNativeEndpointPublic(t *testing.T, root string) {
	t.Helper()
	if err := nativeRoot(root); err != nil {
		t.Fatal(err)
	}
	// Each request validates the private runtime ACL before opening a pipe.
	testutil.SetMode(t, root, 0o777)
	if err := nativeRoot(root); err == nil {
		t.Fatal("public pipe root accepted")
	}
}

func abandonedNativeSocket(t *testing.T, root string) string {
	t.Helper()
	b, err := newNativeBroker(root)
	if err != nil {
		t.Fatal(err)
	}
	b.close()
	if !nativeEndpointClosed(root) {
		t.Fatal("named pipe survived owner exit")
	}
	return nativeBrokerTestPath(root)
}

func TestNativeBrokerPreservesLiveLegacyListener(t *testing.T) {
	root := nativeTestRoot(t)
	path, sid, err := dotsPipePath(root, "native-debug")
	if err != nil {
		t.Fatal(err)
	}
	listener, err := winio.ListenPipe(path, &winio.PipeConfig{SecurityDescriptor: dotsPipeSDDL(sid)})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	if b, err := newNativeBroker(root); err == nil {
		b.close()
		t.Fatal("replaced live listener without a broker lock")
	}
	done := make(chan nativeAcceptResult, 1)
	go func() {
		defer func() {
			if recover() != nil {
				done <- nativeAcceptResult{err: os.ErrInvalid}
			}
		}()
		conn, err := listener.Accept()
		done <- nativeAcceptResult{conn: conn, err: err}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	conn, err := nativeDial(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	accepted := <-done
	if accepted.err != nil {
		t.Fatal(accepted.err)
	}
	defer accepted.conn.Close()
}

func TestNativeBrokerRejectsUnsafeLockWithoutChangingSocket(t *testing.T) {
	root := nativeTestRoot(t)
	lock := nativeBrokerTestPath(root)
	if err := os.Symlink(filepath.Join(root, "elsewhere"), lock); err != nil {
		t.Fatal(err)
	}
	before, _ := os.Lstat(lock)
	if b, err := newNativeBroker(root); err == nil {
		b.close()
		t.Fatal("unsafe broker lock accepted")
	}
	after, err := os.Lstat(lock)
	if err != nil || !os.SameFile(before, after) || !nativeEndpointClosed(root) {
		t.Fatal("lock or pipe changed without a verified lock")
	}
}

func nativeLifetimeSettings(t *testing.T) Settings {
	t.Helper()
	s, _, err := QualifyWindowsApp(windowsAppFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func nativeLifetimeInput(t *testing.T) *os.File {
	t.Helper()
	for _, arg := range os.Args {
		if handles, ok := strings.CutPrefix(arg, "--remote-debugging-io-pipes="); ok {
			read, _, _ := strings.Cut(handles, ",")
			handle, err := strconv.ParseUint(read, 10, 64)
			if err != nil {
				t.Fatal(err)
			}
			return os.NewFile(uintptr(handle), "cdp-input")
		}
	}
	t.Fatal("missing inherited CDP handle")
	return nil
}

// The validated Store package name would launch the registered app alias.
// Exercise Chromium's inherited handles with the test binary instead.
func startLifetimeChild(_ string, args, env []string, input, output *os.File) (*os.Process, error) {
	executable, err := os.Executable()
	if err != nil {
		return nil, err
	}
	return startNativeApp(executable, args, env, input, output)
}
