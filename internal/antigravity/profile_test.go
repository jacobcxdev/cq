package antigravity

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jacobcxdev/cq/internal/fsutil"
)

func profileWorkspace(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(profileAnchor(t), "workspace")
	fsys, err := fsutil.NewPrivateDestinationFileSystem(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := fsutil.EnsureSecureDirectory(fsys, dir); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestCodexProfile(t *testing.T) {
	dir := profileWorkspace(t)
	if _, err := Models(t.Context(), os.Args[0], dir); err != nil {
		t.Fatal(err)
	}
	req := Request{Dir: dir, Model: testModel, Prompt: "ready"}
	if _, err := Run(t.Context(), os.Args[0], req, func(string) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(dir, ".agents")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("discovery or an ordinary ACP turn wrote a profile")
	}
	req.CodexProfile, req.Prompt = true, "profile"
	req.Instructions, req.MCPServers = "follow project rules", projectServer()
	path := filepath.Join(dir, ".agents", "agents", "cq-codex.md")
	var original os.FileInfo
	for _, id := range []string{"", "active"} {
		req.SessionID = id
		var reply string
		sid, err := Run(t.Context(), os.Args[0], req, func(s string) error { reply += s; return nil })
		if err != nil || sid != "active" || reply != "profile active" {
			t.Fatalf("profile session %q: %q %v", id, reply, err)
		}
		info, err := os.Stat(path)
		if err != nil || original != nil && !os.SameFile(original, info) {
			t.Fatalf("missing or replaced profile: %v", err)
		}
		original = info
	}
	fsys, err := fsutil.NewPrivateDestinationFileSystem(dir)
	if err != nil {
		t.Fatal(err)
	}
	data, err := fsutil.ReadSecureFile(fsys, path, 1024)
	if err != nil || !strings.HasPrefix(string(data), "---\nname: cq-codex\ndescription: ") ||
		!strings.Contains(string(data), "\nmainAgent: true\nsubagent: false\nexcludeDefaultComponents: true\ntools: []\n---\n") ||
		strings.Contains(string(data), req.Instructions) {
		t.Fatalf("missing private, static Codex profile: %v", err)
	}
	if err := fsutil.SecureAtomicWrite(fsys, path, []byte("existing profile")); err != nil {
		t.Fatal(err)
	}
	if _, err := Run(t.Context(), os.Args[0], req, func(string) error { return nil }); err == nil {
		t.Fatal("accepted another profile")
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "existing profile" {
		t.Fatal("overwrote another profile")
	}
}

func TestCodexProfileConcurrentCreation(t *testing.T) {
	dir := profileWorkspace(t)
	for range 4 {
		t.Run("create", func(t *testing.T) {
			t.Parallel()
			if err := ensureCodexProfile(dir); err != nil {
				t.Fatal(err)
			}
		})
	}
}
