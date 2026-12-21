// Package agentfiles exposes bounded, read-only project access to an agent.
package agentfiles

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/jacobcxdev/cq/internal/antigravity"
)

const (
	maxFile     = 1 << 20
	maxResult   = 128 << 10
	maxEntries  = 2048
	invalid     = antigravity.ToolError("Invalid arguments. Use a project-relative path with forward slashes.")
	denied      = antigravity.ToolError("This project path is unavailable or protected.")
	unavailable = antigravity.ToolError("Cannot read that project file. Check its name and permissions.")
	notText     = antigravity.ToolError("Use a regular UTF-8 text file up to 1 MiB without private key material.")
)

// Project describes the host's bounds and policy for one turn. Instructions
// receives the absolute target and returns any additional AGENTS.md rules.
type Project struct {
	Root, CWD    string
	Instructions func(string) (string, error)
}

type workspace struct {
	Project
	identity os.FileInfo
}

func (p Project) Tools() []antigravity.Tool {
	if p.CWD == "" {
		p.CWD = p.Root
	}
	rel, err := filepath.Rel(p.Root, p.CWD)
	if err != nil || !filepath.IsAbs(p.Root) || !filepath.IsAbs(p.CWD) ||
		filepath.Clean(p.Root) != p.Root || filepath.Clean(p.CWD) != p.CWD ||
		!safePath(filepath.ToSlash(rel)) {
		return nil
	}
	info, err := os.Lstat(p.Root)
	if err != nil || !info.IsDir() {
		return nil
	}
	w := &workspace{Project: p, identity: info}
	cwd, err := w.directory(rel)
	if err != nil {
		return nil
	}
	defer cwd.Close()
	w.identity, err = cwd.Stat(".")
	if err != nil {
		return nil
	}
	w.Root = p.CWD

	return []antigravity.Tool{
		{
			Name:        "list_directory",
			Description: "List visible project files and subdirectories. Use . for the working directory and / to separate names.",
			InputSchema: schema(nil), Call: w.list,
		},
		{
			Name:        "read_file",
			Description: "Read a relative UTF-8 file with scoped AGENTS.md rules. Optional start_line (1-based) and max_lines. Read a missing path for its rules before creation.",
			InputSchema: schema([]string{"path"}, "start_line", "max_lines"), Call: w.read,
		},
	}
}

func schema(required []string, numbers ...string) map[string]any {
	props := map[string]any{"path": map[string]any{"type": "string"}}
	for _, name := range numbers {
		props[name] = map[string]any{"type": "integer", "minimum": 1}
	}
	result := map[string]any{"type": "object", "properties": props, "additionalProperties": false}
	if len(required) > 0 {
		result["required"] = required
	}
	return result
}

func decode(ctx context.Context, data json.RawMessage, dst any, path *string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(data) > maxFile || !utf8.Valid(data) || !bytes.HasPrefix(bytes.TrimSpace(data), []byte("{")) {
		return invalid
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if dec.Decode(dst) != nil || len(bytes.TrimSpace(data[dec.InputOffset():])) != 0 {
		return invalid
	}
	*path = strings.TrimPrefix(*path, "./")
	if !safePath(*path) {
		return denied
	}
	*path = filepath.FromSlash(*path)
	return nil
}

func safePath(path string) bool {
	if path == "." {
		return true
	}
	if len(path) > 4096 || strings.Count(path, "/") > 128 || !fs.ValidPath(path) || !filepath.IsLocal(path) ||
		strings.ContainsAny(path, ":\\") || strings.IndexFunc(path, unicode.IsControl) >= 0 {
		return false
	}
	var config bool
	for rest := strings.ToLower(path); rest != ""; {
		part, tail, _ := strings.Cut(rest, "/")
		rest = tail
		if strings.TrimRight(part, ". ") != part || strings.HasPrefix(part, ".cq-edit-") ||
			runtime.GOOS == "windows" && possibleShortName(part) {
			return false
		}
		// Permit direct project documentation, not account stores, nested
		// application state or arbitrary configuration in these directories.
		if config {
			ext := filepath.Ext(part)
			if rest != "" || ext != ".md" && ext != ".txt" {
				return false
			}
			part = strings.TrimSuffix(part, ext)
		}
		if strings.HasPrefix(part, ".env") && part != ".env.example" && part != ".env.sample" && part != ".env.template" {
			return false
		}
		switch part {
		case ".config", ".codex":
			config = true
		case ".git", ".hg", ".svn", ".ssh", ".gnupg", ".aws", ".azure", ".kube", ".docker",
			".gemini", ".claude", ".cq", ".netrc", ".npmrc", ".pypirc", ".git-credentials",
			".auth", ".auth.json", "auth.json", "credentials", ".credentials", "credentials.json",
			"credentials.yml", "credentials.yaml", "secrets", ".secrets", "secrets.json", "secrets.yml",
			"secrets.yaml", "id_rsa", "id_dsa", "id_ecdsa", "id_ed25519":
			return false
		}
		switch filepath.Ext(part) {
		case ".pem", ".p12", ".pfx", ".jks", ".kdbx":
			return false
		}
	}
	return true
}

// A tilde in a long filename is ordinary text. Only an 8.3 component can
// resolve to a protected file through a generated Windows short name.
func possibleShortName(part string) bool {
	base, _, _ := strings.Cut(part, ".")
	return strings.Contains(part, "~") && utf8.RuneCountInString(base) <= 8
}

// Pin each directory by handle and compare its identity before descending.
// os.Root confines access but by itself allows links inside the root.
func (w *workspace) directory(path string) (*os.Root, error) {
	dir, err := os.OpenRoot(w.Root)
	if err != nil {
		return nil, denied
	}
	if info, err := dir.Stat("."); err != nil || !os.SameFile(w.identity, info) {
		dir.Close()
		return nil, denied
	}
	if path == "." {
		return dir, nil
	}
	for part := range strings.SplitSeq(path, string(filepath.Separator)) {
		info, err := dir.Lstat(part)
		if errors.Is(err, fs.ErrNotExist) {
			dir.Close()
			return nil, fs.ErrNotExist
		}
		if err != nil || !info.IsDir() {
			dir.Close()
			return nil, denied
		}
		child, err := dir.OpenRoot(part)
		dir.Close()
		if err != nil {
			return nil, denied
		}
		if opened, err := child.Stat("."); err != nil || !os.SameFile(info, opened) {
			child.Close()
			return nil, denied
		}
		dir = child
	}
	return dir, nil
}

func (w *workspace) rules(path string) (string, error) {
	if w.Instructions == nil {
		return "", nil
	}
	rules, err := w.Instructions(filepath.Join(w.CWD, path))
	if err != nil || len(rules) > maxResult/2 || !utf8.ValidString(rules) {
		return "", antigravity.ToolError("Could not load scoped AGENTS.md instructions. Check their size and permissions.")
	}
	if rules == "" {
		return "", nil
	}
	return "Scoped AGENTS.md instructions\n" + rules + "\n\n", nil
}

func (w *workspace) list(ctx context.Context, data json.RawMessage) (string, error) {
	args := struct {
		Path string `json:"path"`
	}{Path: "."}
	if err := decode(ctx, data, &args, &args.Path); err != nil {
		return "", err
	}
	dir, err := w.directory(args.Path)
	if err != nil {
		return "", denied
	}
	defer dir.Close()
	f, err := dir.Open(".")
	if err != nil {
		return "", denied
	}
	defer f.Close()
	entries, err := f.ReadDir(maxEntries + 1)
	if err != nil && err != io.EOF {
		return "", denied
	}
	rules, err := w.rules(args.Path)
	if err != nil {
		return "", err
	}
	var names []string
	truncated := len(entries) > maxEntries
	for _, entry := range entries[:min(len(entries), maxEntries)] {
		name := entry.Name()
		if !safePath(filepath.ToSlash(filepath.Join(args.Path, name))) {
			continue
		}
		if entry.IsDir() {
			name += "/"
		} else if !entry.Type().IsRegular() {
			continue
		}
		names = append(names, name)
	}
	slices.Sort(names)
	var out strings.Builder
	out.WriteString(rules)
	const marker = "[listing truncated]\n"
	for _, name := range names {
		if out.Len()+len(name)+1+len(marker) > maxResult {
			truncated = true
			break
		}
		out.WriteString(name + "\n")
	}
	if truncated {
		out.WriteString(marker)
	}
	return out.String(), nil
}

func load(dir *os.Root, name string) (string, error) {
	if strings.EqualFold(name, ".codex") || strings.EqualFold(name, ".config") {
		return "", denied
	}
	info, err := dir.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return "", fs.ErrNotExist
	}
	if err != nil || !info.Mode().IsRegular() {
		return "", denied
	}
	if info.Size() > maxFile {
		return "", notText
	}
	f, err := dir.OpenFile(name, readFlags, 0)
	if err != nil {
		return "", unavailable
	}
	defer f.Close()
	if actual, err := f.Stat(); err != nil || !os.SameFile(info, actual) || !singleLink(f, actual) {
		return "", denied
	}
	b, err := io.ReadAll(io.LimitReader(f, maxFile+1))
	if err != nil {
		return "", unavailable
	}
	s := string(b)
	// .key is also used by presentation documents. Keep opaque key
	// values out alongside binary data and private key envelopes.
	if !plainText(s) {
		return "", notText
	}
	if text := strings.TrimSpace(s); strings.EqualFold(filepath.Ext(name), ".key") && len(text) >= 16 && strings.IndexFunc(text, unicode.IsSpace) < 0 {
		return "", notText
	}
	return s, nil
}

func plainText(s string) bool {
	if len(s) > maxFile || !utf8.ValidString(s) || strings.ContainsRune(s, 0) {
		return false
	}
	if strings.Contains(s, "PRIVATE KEY") {
		for line := range strings.SplitSeq(s, "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "-----BEGIN ") && strings.Contains(line, "PRIVATE KEY") {
				return false
			}
		}
	}
	return true
}

func (w *workspace) read(ctx context.Context, data json.RawMessage) (string, error) {
	args := struct {
		Path  string `json:"path"`
		Start int    `json:"start_line"`
		Max   int    `json:"max_lines"`
	}{Start: 1, Max: maxFile}
	if err := decode(ctx, data, &args, &args.Path); err != nil {
		return "", err
	}
	if args.Start < 1 || args.Max < 1 {
		return "", invalid
	}
	dir, err := w.directory(filepath.Dir(args.Path))
	var content string
	if err == nil {
		defer dir.Close()
		content, err = load(dir, filepath.Base(args.Path))
	}
	missing := errors.Is(err, fs.ErrNotExist)
	if err != nil && !missing {
		return "", err
	}
	rules, err := w.rules(args.Path)
	if err != nil {
		return "", err
	}
	if missing && rules == "" {
		return "", unavailable
	}
	if missing {
		return rules + "File does not exist.", nil
	}
	var out strings.Builder
	out.WriteString(rules)
	line := 0
	for text := range strings.SplitAfterSeq(content, "\n") {
		line++
		if line < args.Start {
			continue
		}
		if text == "" {
			break
		}
		if line-args.Start >= args.Max || out.Len()+len(text) > maxResult-64 {
			if line == args.Start {
				return "", antigravity.ToolError("Line too long to display.")
			}
			fmt.Fprintf(&out, "\n[truncated, continue with start_line=%d]", line)
			break
		}
		out.WriteString(text)
	}
	return out.String(), nil
}
