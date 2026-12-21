//go:build !windows

package proxy

import (
	"net"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"golang.org/x/sys/unix"
)

func TestReleaseDescendantOpenFlagsAreNonblocking(t *testing.T) {
	if releaseDescendantOpenFlagsV1()&unix.O_NONBLOCK == 0 {
		t.Fatal("release descendant open can block on an untrusted FIFO or device")
	}
}

func requireDarwinReleaseFilesystemForTest(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "darwin" {
		t.Skip("requires Darwin APFS release filesystem")
	}
}

func TestReleaseBundleDarwinDescriptors(t *testing.T) {
	requireDarwinReleaseFilesystemForTest(t)
	graph := signedFloorReleaseGraph(t)
	for name, mutate := range map[string]func(*testing.T, string){
		"symlink": func(t *testing.T, root string) {
			if err := os.Symlink("worker", filepath.Join(root, "payloads", "link")); err != nil {
				t.Fatal(err)
			}
		},
		"group-readable file": func(t *testing.T, root string) {
			if err := os.Chmod(filepath.Join(root, "payloads", "worker"), 0o640); err != nil {
				t.Fatal(err)
			}
		},
		"group-searchable directory": func(t *testing.T, root string) {
			if err := os.Chmod(filepath.Join(root, "payloads"), 0o750); err != nil {
				t.Fatal(err)
			}
		},
		"hard-linked file": func(t *testing.T, root string) {
			if err := os.Link(filepath.Join(root, "payloads", "worker"), filepath.Join(t.TempDir(), "held-worker")); err != nil {
				t.Fatal(err)
			}
		},
		"FIFO": func(t *testing.T, root string) {
			if err := unix.Mkfifo(filepath.Join(root, "payloads", "pipe"), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"socket": func(t *testing.T, root string) {
			shortRoot, err := os.MkdirTemp("/tmp", "cq-socket-")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(shortRoot) })
			alias := filepath.Join(shortRoot, "r")
			if err := os.Symlink(root, alias); err != nil {
				t.Fatal(err)
			}
			listener, err := net.Listen("unix", filepath.Join(alias, "payloads", "socket"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = listener.Close() })
		},
	} {
		t.Run(name, func(t *testing.T) {
			root := materialiseFloorReleaseBundle(t, graph)
			mutate(t, root)
			if err := verifyReleaseBundleDirectoryStructureV1(root, graph); err == nil {
				t.Fatal("accepted substituted physical bundle")
			}
		})
	}
}
