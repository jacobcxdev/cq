//go:build unix

package antigravity

import (
	"os"
	"path/filepath"
	"testing"
)

func profileAnchor(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestCodexProfileRefusesUnsafePaths(t *testing.T) {
	for _, sub := range []string{".", ".agents", ".agents/agents", ".agents/agents/cq-codex.md"} {
		t.Run(sub, func(t *testing.T) {
			dir := profileWorkspace(t)
			path := filepath.Join(dir, sub)
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if sub == "." {
				if err := os.Remove(dir); err != nil {
					t.Fatal(err)
				}
			}
			target := profileWorkspace(t)
			if filepath.Ext(sub) == ".md" {
				target = filepath.Join(target, "original.md")
				if err := os.WriteFile(target, []byte(codexAgent), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Symlink(target, path); err != nil {
				t.Fatal(err)
			}
			if err := ensureCodexProfile(dir); err == nil {
				t.Fatal("accepted a linked path")
			}
			if filepath.Ext(sub) != ".md" {
				if entries, err := os.ReadDir(target); err != nil || len(entries) != 0 {
					t.Fatal("wrote through a directory symlink")
				}
			}
		})
	}
	dir := profileWorkspace(t)
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := ensureCodexProfile(dir); err == nil {
		t.Fatal("accepted a non-private workspace")
	}
}
