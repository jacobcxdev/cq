// Package agentcontext loads the local instructions selected for a coding task.
package agentcontext

import (
	"bytes"
	"errors"
	"fmt"
	"io"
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

// Instructions reads the optional Codex home and then each project directory
// from the authorised root through cwd, in increasing order of precedence.
// With both project paths empty, only global rules apply.
func Instructions(home, root, cwd string) (string, error) {
	var rules strings.Builder
	if home != "" && home != root {
		global, err := openDirectory(home)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		if err == nil {
			defer global.Close()
			if _, err := appendRules(&rules, global, ".", "Global", instructionLimit); err != nil {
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
	if err := projectRules(&rules, project, dir, ""); err != nil {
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
	if err := projectRules(&rules, project, dir, from); err != nil {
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
func projectRules(rules *strings.Builder, root *os.Root, to, skipThrough string) error {
	components := []string{"."}
	if to != "." {
		components = append(components, strings.Split(to, string(filepath.Separator))...)
	}
	remaining := instructionLimit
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
		n, err := appendRules(rules, root, dir, "Project", remaining)
		if err != nil {
			return err
		}
		remaining -= n
	}
	return nil
}

func appendRules(rules *strings.Builder, root *os.Root, dir, scope string, limit int) (int, error) {
	for _, name := range []string{"AGENTS.override.md", "AGENTS.md"} {
		path := filepath.Join(dir, name)
		content, err := readDocument(root, path, limit)
		if errors.Is(err, os.ErrNotExist) || (err == nil && strings.TrimSpace(content) == "") {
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
		return len(content), nil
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
	content, err := readDocument(root, "SKILL.md", skillLimit)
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

func readDocument(root *os.Root, path string, limit int) (string, error) {
	info, err := root.Lstat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%q must be a regular file", path)
	}
	file, err := root.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	if opened, err := file.Stat(); err != nil || !os.SameFile(info, opened) {
		return "", fmt.Errorf("%q changed while opening", path)
	}
	data, err := io.ReadAll(io.LimitReader(file, int64(limit)+1))
	if err != nil {
		return "", err
	}
	if len(data) > limit {
		return "", fmt.Errorf("%q exceeds remaining instruction budget of %d bytes", path, limit)
	}
	if !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
		return "", fmt.Errorf("%q must contain UTF-8 text", path)
	}
	return string(data), nil
}
