// Package agentcontext loads the local instructions selected for a coding task.
package agentcontext

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"
)

const (
	instructionLimit = 32 << 10
	skillLimit       = 256 << 10
)

// Document pairs a selected absolute path with its original validated text.
type Document struct {
	Path, Text string
}

// RuleSet contains the rendered instructions and their sources in precedence order.
type RuleSet struct {
	Text      string
	Documents []Document
}

// LoadInstructions returns the same rules as Instructions, recording each
// source from the same read so the two views cannot diverge during an edit.
func LoadInstructions(home, root, cwd string) (RuleSet, error) {
	return LoadSelectedInstructions(home, root, cwd, nil, nil)
}

type instructionSources struct {
	documents    []Document
	include      func(string) bool
	projectBytes *int
}

// LoadSelectedInstructions intersects native selection with ordinary safe
// discovery. Never open a supplied path. A native reader takes a bounded
// prefix, while standalone discovery rejects over-budget documents.
func LoadSelectedInstructions(home, root, cwd string, include func(string) bool, projectBytes *int) (RuleSet, error) {
	sources := instructionSources{include: include, projectBytes: projectBytes}
	text, err := loadInstructions(home, root, cwd, &sources)
	if err != nil {
		return RuleSet{}, err
	}
	return RuleSet{Text: text, Documents: sources.documents}, nil
}

// Instructions reads the optional Codex home and then each project directory
// from the authorised root through cwd, in increasing order of precedence.
// With both project paths empty, only global rules apply.
func Instructions(home, root, cwd string) (string, error) {
	return loadInstructions(home, root, cwd, nil)
}

func loadInstructions(home, root, cwd string, sources *instructionSources) (string, error) {
	var rules strings.Builder
	if home != "" && home != root {
		global, err := openDirectory(home)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		if err == nil {
			defer global.Close()
			if _, err := appendRules(&rules, sources, global, ".", "Global", instructionLimit); err != nil {
				return "", err
			}
		}
	}
	if root == "" && cwd == "" {
		return rules.String(), nil
	}
	dir, err := relative(root, cwd)
	if err != nil {
		return "", err
	}
	project, err := openDirectory(root)
	if err != nil {
		return "", err
	}
	defer project.Close()
	if err := projectRules(&rules, sources, project, dir, ""); err != nil {
		return "", err
	}
	return rules.String(), nil
}

// DescendantInstructions returns only additional rules below cwd. A target
// may be an existing directory or a file to read, edit, or create under cwd.
func DescendantInstructions(root, cwd, target string) (string, error) {
	from, err := relative(root, cwd)
	if err != nil {
		return "", err
	}
	if target == "" || filepath.Clean(target) != target {
		return "", errors.New("expected a clean target path")
	}
	if !filepath.IsAbs(target) {
		if !filepath.IsLocal(target) {
			return "", errors.New("target outside working directory")
		}
		target = filepath.Join(cwd, target)
	}
	sub, err := relative(cwd, target)
	if err != nil {
		return "", err
	}
	project, err := openDirectory(root)
	if err != nil {
		return "", err
	}
	defer project.Close()
	dir := filepath.Join(from, sub)
	info, err := project.Lstat(dir)
	switch {
	case err != nil && !errors.Is(err, os.ErrNotExist):
		return "", err
	case sub == "." && (info == nil || !info.IsDir()):
		return "", errors.New("invalid working directory")
	case info == nil || info.Mode().IsRegular():
		dir = filepath.Dir(dir)
	case !info.IsDir():
		return "", errors.New("expected a regular file or directory")
	}
	var rules strings.Builder
	if err := projectRules(&rules, nil, project, dir, from); err != nil {
		return "", err
	}
	return rules.String(), nil
}

func relative(base, path string) (string, error) {
	if !filepath.IsAbs(base) || filepath.Clean(base) != base || !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return "", errors.New("expected clean absolute project paths")
	}
	rel, err := filepath.Rel(base, path)
	if err != nil || !filepath.IsLocal(rel) {
		return "", errors.New("path outside authorised directory")
	}
	return rel, nil
}

// Validate the whole path even when the caller already has rules through cwd.
// Only a descendant target can have directories that do not exist yet.
func projectRules(rules *strings.Builder, sources *instructionSources, root *os.Root, to, skipThrough string) error {
	components := []string{"."}
	if to != "." {
		components = append(components, strings.Split(to, string(filepath.Separator))...)
	}
	remaining := instructionLimit
	if sources != nil && sources.projectBytes != nil {
		remaining = max(*sources.projectBytes, 0)
	}
	descendant := skipThrough != ""
	dir := "."
	for _, component := range components {
		dir = filepath.Join(dir, component)
		info, err := root.Lstat(dir)
		if descendant && skipThrough == "" && errors.Is(err, os.ErrNotExist) {
			break // The proposed file's remaining parents do not exist yet.
		}
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("%q is not a project directory", dir)
		}
		if skipThrough != "" {
			if dir == skipThrough {
				skipThrough = ""
			}
			continue
		}
		n, err := appendRules(rules, sources, root, dir, "Project", remaining)
		if err != nil {
			return err
		}
		remaining -= n
	}
	return nil
}

func appendRules(rules *strings.Builder, sources *instructionSources, root *os.Root, dir, scope string, limit int) (int, error) {
	for _, name := range []string{"AGENTS.override.md", "AGENTS.md"} {
		path := filepath.Join(dir, name)
		selected := sources != nil && sources.include != nil
		if selected && (limit == 0 || !sources.include(filepath.Join(root.Name(), path))) {
			continue
		}
		content, used, err := readDocument(root, path, limit, selected)
		if errors.Is(err, os.ErrNotExist) || (err == nil && strings.TrimSpace(content) == "") {
			if used > len(content) {
				return used, nil
			}
			continue
		}
		if err != nil {
			return 0, err
		}
		if rules.Len() != 0 {
			rules.WriteString("\n\n")
		}
		fmt.Fprintf(rules, "%s instructions from %q\n", scope, filepath.ToSlash(path))
		rules.WriteString(content)
		if sources != nil {
			sources.documents = append(sources.documents, Document{Path: filepath.Join(root.Name(), path), Text: content})
		}
		return used, nil
	}
	return 0, nil
}

// Skill reads exactly one enabled SKILL.md. The caller supplies the trusted
// enabled paths. A directory alias also requires its resolved path to be enabled.
func Skill(path string, enabledPaths []string) (string, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || filepath.Base(path) != "SKILL.md" || !slices.Contains(enabledPaths, path) {
		return "", errors.New("expected an enabled absolute SKILL.md path")
	}
	dir, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		return "", err
	}
	if !slices.Contains(enabledPaths, filepath.Join(dir, "SKILL.md")) {
		return "", errors.New("resolved skill path is not enabled")
	}
	root, err := openDirectory(dir)
	if err != nil {
		return "", err
	}
	defer root.Close()
	content, _, err := readDocument(root, "SKILL.md", skillLimit, false)
	if err == nil && strings.TrimSpace(content) == "" {
		return "", errors.New("empty SKILL.md")
	}
	return content, err
}

func openDirectory(path string) (*os.Root, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return nil, errors.New("expected a clean absolute directory path")
	}
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, errors.New("expected a directory, not a file or symlink")
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, err
	}
	if opened, err := root.Stat("."); err != nil || !os.SameFile(info, opened) {
		root.Close()
		return nil, errors.New("directory changed while opening")
	}
	return root, nil
}

func readDocument(root *os.Root, path string, limit int, prefix bool) (string, int, error) {
	info, err := root.Lstat(path)
	if err != nil {
		return "", 0, err
	}
	if !info.Mode().IsRegular() {
		return "", 0, fmt.Errorf("%q must be a regular file", path)
	}
	file, err := root.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer file.Close()
	if opened, err := file.Stat(); err != nil || !os.SameFile(info, opened) {
		return "", 0, fmt.Errorf("%q changed while opening", path)
	}
	// Read one extra byte to detect truncation without overflowing a
	// maximum-sized project_doc_max_bytes setting.
	data, err := io.ReadAll(io.LimitReader(file, int64(min(limit, math.MaxInt-1))+1))
	if err != nil {
		return "", 0, err
	}
	used := min(len(data), limit)
	if len(data) > limit {
		if !prefix {
			return "", 0, fmt.Errorf("%q exceeds remaining instruction budget of %d bytes", path, limit)
		}
		data = data[:limit]
		// A byte limit can fall inside the final rune. Discard only the
		// incomplete tail, never malformed UTF-8 elsewhere in the file.
		for i := max(0, len(data)-utf8.UTFMax+1); i < len(data); i++ {
			if utf8.RuneStart(data[i]) && !utf8.FullRune(data[i:]) {
				data = data[:i]
				break
			}
		}
	}
	if !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
		return "", 0, fmt.Errorf("%q must contain UTF-8 text", path)
	}
	return string(data), used, nil
}
