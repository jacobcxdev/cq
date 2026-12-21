package proxy

import (
	"os"
	"path/filepath"
	"testing"
)

func TestFindPython3_WindowsInterpreterBeforeStoreAlias(t *testing.T) {
	dir := t.TempDir()
	store := filepath.Join(dir, "WindowsApps")
	if err := os.Mkdir(store, 0o700); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(dir, "python.exe")
	if err := os.WriteFile(exe, nil, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+store)
	for _, tc := range []struct{ name, path, want string }{
		{"installer only", "", exe},
		{"store alias", filepath.Join(store, "python3.exe"), exe},
		{"explicit python3", filepath.Join(dir, "python3.exe"), filepath.Join(dir, "python3.exe")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.path != "" {
				if err := os.WriteFile(tc.path, nil, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			if got, err := findPython3(); err != nil || got != tc.want {
				t.Fatalf("findPython3 = %q, %v, want %q", got, err, tc.want)
			}
		})
	}
}
