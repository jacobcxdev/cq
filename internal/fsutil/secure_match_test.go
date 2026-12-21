package fsutil

import (
	"bytes"
	"errors"
	"io"
	"testing"
)

func TestMatchSecureFileContent(t *testing.T) {
	for _, test := range []struct {
		name, got, want string
		match           bool
	}{
		{name: "equal", got: "evidence", want: "evidence", match: true},
		{name: "empty", match: true},
		{name: "changed", got: "evidencf", want: "evidence"},
		{name: "short", got: "evidenc", want: "evidence"},
		{name: "long", got: "evidence!", want: "evidence"},
		{name: "unexpected", got: "!"},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := matchSecureFileContent(bytes.NewBufferString(test.got), []byte(test.want))
			if (err == nil) != test.match || (!test.match && !errors.Is(err, ErrUnsafeSecurePath)) {
				t.Fatalf("match result = %v, want match=%t", err, test.match)
			}
		})
	}
}

func TestMatchSecureFileContentPropagatesReadFailure(t *testing.T) {
	readErr := errors.New("read failed")
	if err := matchSecureFileContent(&failingSecureMatchReader{err: readErr}, []byte("x")); !errors.Is(err, readErr) {
		t.Fatalf("hidden read failure: %v", err)
	}
	if err := matchSecureFileContent(&failingSecureMatchReader{}, []byte("x")); !errors.Is(err, io.ErrNoProgress) {
		t.Fatalf("no-progress read did not fail: %v", err)
	}
}

type failingSecureMatchReader struct{ err error }

func (r *failingSecureMatchReader) Read([]byte) (int, error) { return 0, r.err }

func TestMatchSecureFileInDirectoryRetainsIdentityFences(t *testing.T) {
	for _, stage := range []string{"equal", "wrong_identity", "after_open", "after_read"} {
		t.Run(stage, func(t *testing.T) {
			fsys := NewMemFS()
			if err := EnsureSecureDirectory(fsys, "/state"); err != nil {
				t.Fatal(err)
			}
			if err := fsys.WriteFile("/state/value", []byte("trusted"), 0o600); err != nil {
				t.Fatal(err)
			}
			info, err := fsys.Stat("/state/value")
			if err != nil {
				t.Fatal(err)
			}
			identity, _ := fsys.FileIdentity(info)
			directory, err := fsys.OpenSecureDirectory("/state")
			if err != nil {
				t.Fatal(err)
			}
			defer directory.Close()
			if stage == "wrong_identity" {
				identity.Inode++
			}
			if stage == "after_open" {
				directory = &replaceAfterOpenDirectory{SecureDirectory: directory, fsys: fsys, path: "/state"}
			}
			if stage == "after_read" {
				directory = &replaceAfterReadDirectory{SecureDirectory: directory}
			}
			err = MatchSecureFileInDirectoryWithIdentity(fsys, directory, "value", []byte("trusted"), identity)
			if stage == "equal" && err != nil {
				t.Fatal(err)
			}
			if stage != "equal" && !errors.Is(err, ErrUnsafeSecurePath) {
				t.Fatalf("replacement match error=%v", err)
			}
		})
	}
}

func TestMatchSecureFileContentAllocationBound(t *testing.T) {
	data := bytes.Repeat([]byte("x"), 6<<20)
	allocations := testing.AllocsPerRun(1, func() {
		if err := matchSecureFileContent(bytes.NewReader(data), data); err != nil {
			t.Fatal(err)
		}
	})
	if allocations > 2 {
		t.Fatalf("stream comparison allocated %.0f objects, want <=2", allocations)
	}
}

func BenchmarkMatchSecureFileContent(b *testing.B) {
	data := bytes.Repeat([]byte("x"), 6<<20)
	b.SetBytes(int64(len(data)))
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if err := matchSecureFileContent(bytes.NewReader(data), data); err != nil {
			b.Fatal(err)
		}
	}
}
