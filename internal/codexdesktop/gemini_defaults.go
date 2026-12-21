package codexdesktop

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/jacobcxdev/cq/internal/executil"
	"github.com/jacobcxdev/cq/internal/httputil"
)

// Gemini uses the ACP profile. Codex can also replay the previous model's
// default in a dedicated developer item, even after a cold restart.
// Require both native provenance and an exact catalogue match. A quoted
// wrapper, an application instruction and a custom override remain verbatim.
type geminiInstruction struct{ text, kind string }

type codexDefaults map[[sha256.Size]byte]bool

// Codex can embed a CRLF template inside an LF-only switch wrapper.
// Compare line endings consistently without changing any forwarded text.
func codexDefaultKey(text string) [sha256.Size]byte {
	return sha256.Sum256([]byte(strings.ReplaceAll(text, "\r\n", "\n")))
}

func codexModelDefaults(models []json.RawMessage) codexDefaults {
	defaults := make(codexDefaults)
	for _, raw := range models {
		var m struct {
			Slug     string
			Base     string `json:"base_instructions"`
			Messages struct {
				Template string `json:"instructions_template"`
			} `json:"model_messages"`
		}
		if json.Unmarshal(raw, &m) != nil || !strings.HasPrefix(m.Slug, "gpt-") {
			continue
		}
		for _, text := range []string{m.Base, m.Messages.Template} {
			if text != "" {
				defaults[codexDefaultKey(text)] = true
			}
		}
	}
	return defaults
}

// A new or offline profile may have no model cache. Read only the built-in
// catalogue from the same executable, once per bridge, without loading the
// user's profile. An unavailable catalogue never removes unknown guidance.
func bundledCodexDefaults(ctx context.Context, executable string) codexDefaults {
	if !filepath.IsAbs(executable) {
		return nil
	}
	dir, err := os.MkdirTemp("", "cq-catalogue-")
	if err != nil {
		return nil
	}
	defer os.RemoveAll(dir)
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, executable, "debug", "models", "--bundled")
	executil.SuppressConsoleWindow(cmd)
	cmd.Dir = dir
	cmd.Env = []string{"HOME=" + dir, "CODEX_HOME=" + dir, "USERPROFILE=" + dir, "TMP=" + dir, "TEMP=" + dir, "TMPDIR=" + dir}
	stdout, err := cmd.StdoutPipe()
	if err != nil || cmd.Start() != nil {
		return nil
	}
	data, err := httputil.ReadBodyLimit(stdout, 4<<20)
	if err != nil {
		cancel()
	}
	var catalog struct{ Models []json.RawMessage }
	if cmd.Wait() != nil || err != nil || json.Unmarshal(data, &catalog) != nil {
		return nil
	}
	return codexModelDefaults(catalog.Models)
}

func (g *geminiDesktop) instructionsFor(model string, parts []geminiInstruction) []string {
	g.catalogue.Lock()
	cached := g.cachedDefaults
	g.catalogue.Unlock()
	var out []string
	for _, p := range parts {
		if strings.HasPrefix(model, "gemini-") && g.stockInstruction(p, cached) {
			continue
		}
		out = append(out, p.text)
	}
	return out
}

func (g *geminiDesktop) stockInstruction(p geminiInstruction, cached codexDefaults) bool {
	text := p.text
	switch p.kind {
	case "model.base_instructions":
	case "model_switch.instructions":
		const prefix = "<model_switch>\nThe user was previously using a different model. Please continue the conversation according to the following instructions:\n\n"
		const suffix = "\n</model_switch>"
		var ok bool
		if text, ok = strings.CutPrefix(text, prefix); !ok {
			return false
		}
		if text, ok = strings.CutSuffix(text, suffix); !ok {
			return false
		}
	default:
		return false
	}
	key := codexDefaultKey(text)
	if cached[key] {
		return true
	}
	// Codex 0.179.0-alpha.5.1 also renders two uncatalogued defaults:
	// models-manager/prompt.md for an unknown model and its switch default.
	// Verified in empty installed-client profiles. Never match by size or prefix.
	switch hex.EncodeToString(key[:]) {
	case "ac8ae107a0d72fe3476b430afb161ea4e67da2e446d778aefc44828160559807",
		"3b08633fa672906666659d764864dfda1d7af5b5111ea5817c8f46e5de4e1a8d":
		return true
	}
	return g.bundledDefaults != nil && g.bundledDefaults()[key]
}
