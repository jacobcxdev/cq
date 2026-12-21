package agentfiles

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jacobcxdev/cq/internal/antigravity"
)

func toolset(t *testing.T, p Project) map[string]func(context.Context, json.RawMessage) (string, error) {
	t.Helper()
	got := make(map[string]func(context.Context, json.RawMessage) (string, error))
	for _, tool := range p.Tools() {
		if tool.Name == "" || tool.Description == "" || tool.InputSchema["type"] != "object" || tool.Call == nil {
			t.Fatalf("invalid definition for %q", tool.Name)
		}
		got[tool.Name] = tool.Call
	}
	return got
}

func write(t *testing.T, path string, data string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestProjectScope(t *testing.T) {
	root := t.TempDir()
	cwd := filepath.Join(root, "src")
	if err := os.Mkdir(cwd, 0o700); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(cwd, "main.go"), "hello\nworld\n")
	write(t, filepath.Join(cwd, ".env.local"), "private")
	write(t, filepath.Join(root, "hidden"), "private")
	tools := toolset(t, Project{Root: root, CWD: cwd})
	if len(tools) != 2 || tools["list_directory"] == nil || tools["read_file"] == nil {
		t.Fatal("only project reads and listings should be exposed")
	}
	list, err := tools["list_directory"](t.Context(), []byte(`{}`))
	if err != nil || strings.TrimSpace(list) != "main.go" {
		t.Fatalf("listing %q, %v", list, err)
	}
	text, err := tools["read_file"](t.Context(), []byte(`{"path":"main.go","start_line":2,"max_lines":1}`))
	if err != nil || text != "world\n" {
		t.Fatalf("read %q, %v", text, err)
	}
	for _, bad := range []string{"../hidden", "../../src/main.go", "main.go/../main.go", "/etc/passwd", "C:/Users/name", "a\\b", ".git/config", ".ENV.local", "id_ed25519", "auth.json", "private.pem", "file:stream"} {
		args, _ := json.Marshal(map[string]string{"path": bad})
		if out, err := tools["read_file"](t.Context(), args); err == nil || out != "" || strings.Contains(err.Error(), root) {
			t.Errorf("allowed or exposed %q", bad)
		}
	}
	if got := (Project{Root: cwd, CWD: root}).Tools(); len(got) > 0 {
		t.Fatal("escaped CWD")
	}
}

func TestReadReportsPageBoundary(t *testing.T) {
	root := t.TempDir()
	body := strings.Repeat("α", 30<<10)
	first := "START" + body + "\nMIDDLE" + body + "\n"
	last := body + "END\n"
	write(t, filepath.Join(root, "brief"), first+last)
	read := toolset(t, Project{Root: root})["read_file"]
	text, err := read(t.Context(), []byte(`{"path":"brief","max_lines":2}`))
	if err != nil || !strings.HasPrefix(text, first) || !strings.Contains(text, "start_line=3") {
		t.Fatalf("missing continuation (%d bytes), %v", len(text), err)
	}
	text, err = read(t.Context(), []byte(`{"path":"brief","start_line":3,"max_lines":1}`))
	if err != nil || text != last {
		t.Fatalf("unexpected final page (%d bytes), %v", len(text), err)
	}
}

func TestReadWithScopedInstructions(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "pkg", "nested", "tool.go")
	rules := "Use package tool."
	tools := toolset(t, Project{Root: root, CWD: root, Instructions: func(path string) (string, error) {
		if path != file {
			t.Fatalf("unexpected target %q", path)
		}
		return rules, nil
	}})
	input := []byte(`{"path":"pkg/nested/tool.go"}`)
	text, err := tools["read_file"](t.Context(), input)
	if err != nil || !strings.Contains(text, rules) || !strings.Contains(text, "File does not exist.") {
		t.Fatalf("read rules %q %v", text, err)
	}
	if _, err := os.Stat(filepath.Join(root, "pkg")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("missing file read created directories")
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		t.Fatal(err)
	}
	write(t, file, "package tools")
	rules = "Use package tools now."
	text, err = tools["read_file"](t.Context(), input)
	if err != nil || !strings.Contains(text, rules) || !strings.Contains(text, "package tools") {
		t.Fatalf("updated rules %q %v", text, err)
	}
}

func TestReadRefusesUnavailableInstructions(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "main.go"), "private file")
	tools := toolset(t, Project{Root: root, Instructions: func(string) (string, error) { return "", errors.New("private detail") }})
	for name, input := range map[string]string{"read_file": `{"path":"main.go"}`, "list_directory": `{}`} {
		if out, err := tools[name](t.Context(), []byte(input)); err == nil || out != "" || strings.Contains(err.Error(), "private") {
			t.Errorf("%s allowed read or leaked details", name)
		}
	}
}

func TestUnsafeFiles(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	write(t, filepath.Join(outside, "secret"), "private")
	write(t, filepath.Join(root, "binary"), "data\x00")
	write(t, filepath.Join(root, "invalid"), "\xff")
	write(t, filepath.Join(root, "big"), strings.Repeat("x", 1<<20+1))
	write(t, filepath.Join(root, "file"), "-----BEGIN PRIVATE KEY-----")
	tools := toolset(t, Project{Root: root})
	for _, path := range []string{"binary", "invalid", "big", "file"} {
		if _, err := tools["read_file"](t.Context(), []byte(`{"path":"`+path+`"}`)); err == nil {
			t.Fatal(path)
		}
	}
	if err := os.Symlink(outside, filepath.Join(root, "link")); err != nil {
		t.Skip(err)
	}
	for name, arg := range map[string]string{"list_directory": `{"path":"link"}`, "read_file": `{"path":"link/secret"}`} {
		text, err := tools[name](t.Context(), []byte(arg))
		var safe antigravity.ToolError
		if err == nil || !errors.As(err, &safe) || strings.Contains(text, "private") {
			t.Errorf("%s allowed link", name)
		}
	}
}

func TestBoundedResultsAndArguments(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "long"), strings.Repeat("🐈\n", maxResult))
	tools := toolset(t, Project{Root: root})
	text, err := tools["read_file"](t.Context(), []byte(`{"path":"long"}`))
	if err != nil || !strings.Contains(text, "start_line=") || len(text) > maxResult {
		t.Fatalf("range result %d, %v", len(text), err)
	}
	for _, input := range []string{`{"path":"long","start_line":-1}`, `{"path":"long","max_lines":0}`, `{"path":"long"}{}`, `{"path":"long"}` + strings.Repeat(" ", maxFile)} {
		if _, err := tools["read_file"](t.Context(), []byte(input)); err == nil {
			t.Fatal("accepted invalid request")
		}
	}
}

func TestRejectAliasedFiles(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, ".env"), "private")
	if err := os.Link(filepath.Join(root, ".env"), filepath.Join(root, "alias")); err != nil {
		t.Skip(err)
	}
	tools := toolset(t, Project{Root: root})
	if text, err := tools["read_file"](t.Context(), []byte(`{"path":"alias"}`)); err == nil || text != "" {
		t.Fatal("read aliased file")
	}
}

func TestListingIncludesScopedInstructions(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "pkg")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	rules := "Use plain Python."
	tools := toolset(t, Project{Root: root, Instructions: func(string) (string, error) { return rules, nil }})
	if text, err := tools["list_directory"](t.Context(), []byte(`{"path":"pkg"}`)); err != nil || !strings.Contains(text, rules) {
		t.Fatalf("listing missed rules: %s, %v", text, err)
	}
}

func TestProjectDocumentsBesideCredentials(t *testing.T) {
	root := t.TempDir()
	files := []string{".env.example", ".config/theme.txt", ".codex/rules.md", "slides.key", "sample~notes.txt"}
	private := []string{
		".env", ".env.local", ".ENV.EXAMPLE.LOCAL", ".codex/auth.json", ".codex/config.toml",
		".codex/sessions/day.txt", ".config/cq/proxy.json", ".config/gh/hosts.yml", ".config/credentials.txt",
		"server.key", "opaque.key",
	}
	for _, path := range append(files, private...) {
		name := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(name), 0700); err != nil {
			t.Fatal(err)
		}
		write(t, name, "ordinary project text")
	}
	write(t, filepath.Join(root, "server.key"), "-----BEGIN OPENSSH PRIVATE KEY-----\nexample")
	write(t, filepath.Join(root, "opaque.key"), strings.Repeat("X", 48))
	tools := toolset(t, Project{Root: root})
	call := func(tool, path string) (string, error) {
		t.Helper()
		args, _ := json.Marshal(map[string]string{"path": path})
		return tools[tool](t.Context(), args)
	}
	for _, path := range files {
		if text, err := call("read_file", path); err != nil || text != "ordinary project text" {
			t.Errorf("failed to read %s: %v", path, err)
		}
	}
	for _, path := range private {
		if text, err := call("read_file", path); err == nil || text != "" {
			t.Errorf("exposed %s", path)
		}
	}
	for dir, want := range map[string]string{".codex": "rules.md\n", ".config": "theme.txt\n"} {
		if text, err := call("list_directory", dir); err != nil || text != want {
			t.Errorf("unexpected %s listing: %q %v", dir, text, err)
		}
	}
}

func TestWindowsShortNameCandidates(t *testing.T) {
	for _, name := range []string{"CREDEN~1.JSO", "CODEX~1", "ENV~1.LOC"} {
		if !possibleShortName(name) {
			t.Errorf("lost protection for %q", name)
		}
	}
	if possibleShortName("sample~notes.txt") {
		t.Fatal("long document mistaken for a short alias")
	}
}
