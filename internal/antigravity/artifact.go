package antigravity

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
)

// Antigravity owns this directory, including its metadata and internal logs.
// Only native artefact writes belong here. Project operations stay with Codex.
func artifactPath(session, dir string, raw json.RawMessage) string {
	var args struct {
		Path             string
		ArtifactMetadata json.RawMessage
	}
	if !sessionID.MatchString(session) || json.Unmarshal(raw, &args) != nil {
		return ""
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	subdir := filepath.Join(".gemini", "antigravity-cli", "brain", session)
	root := filepath.Join(home, subdir)
	if dir != "" && filepath.Clean(dir) != root {
		return ""
	}
	// Antigravity can supply just the output name. Resolve that against its
	// own session directory, never the workspace or process directory.
	if filepath.IsLocal(args.Path) {
		args.Path = filepath.Join(root, args.Path)
	}
	rel, err := filepath.Rel(root, args.Path)
	if err != nil || !filepath.IsLocal(rel) || rel == "." || strings.HasSuffix(strings.ToLower(rel), ".metadata.json") {
		return ""
	}
	// Reject traversals before passing the original, unmodified argument to agy.
	if filepath.FromSlash(args.Path) != filepath.Clean(args.Path) {
		return ""
	}
	// The home itself can be an alias, for example /var on macOS.
	// Reject redirects below it, including a linked session directory.
	realHome, err := filepath.EvalSymlinks(home)
	if err != nil {
		return ""
	}
	resolved, err := filepath.EvalSymlinks(root)
	if err != nil || resolved != filepath.Join(realHome, subdir) {
		return ""
	}
	path := root
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		if strings.EqualFold(part, ".system_generated") {
			return ""
		}
		path = filepath.Join(path, part)
		info, err := os.Lstat(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() && !info.Mode().IsRegular() {
			return ""
		}
	}
	if len(args.ArtifactMetadata) == 0 || string(args.ArtifactMetadata) == "null" {
		// Edits can omit metadata when the original artefact already has it.
		if _, err := os.Lstat(path + ".metadata.json"); err != nil {
			return ""
		}
	}
	return path
}

// Only a completed, user-facing native artefact can become an output card.
// The model's Markdown links and requested write paths are not receipts.
func publishArtifact(path string, notify func(Activity)) {
	if path == "" || notify == nil {
		return
	}
	for _, name := range []string{path, path + ".metadata.json"} {
		info, err := os.Lstat(name)
		if err != nil || !info.Mode().IsRegular() {
			return
		}
	}
	file, err := os.Open(path + ".metadata.json")
	if err != nil {
		return
	}
	defer file.Close()
	var meta struct{ UserFacing bool }
	if json.NewDecoder(file).Decode(&meta) == nil && meta.UserFacing {
		notify(Activity{Kind: "artifact", ID: path})
	}
}
