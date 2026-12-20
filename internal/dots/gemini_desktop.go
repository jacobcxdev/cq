package dots

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jacobcxdev/cq/internal/antigravity"
	"github.com/jacobcxdev/cq/internal/fsutil"
	"github.com/jacobcxdev/cq/internal/provider/gemini"
	"github.com/jacobcxdev/cq/internal/proxy"
	"github.com/jacobcxdev/cq/internal/userdirs"
)

const geminiProvider = "cq-antigravity"
const geminiPrefix = "cq-agy-"
const geminiDescription = "Google Antigravity · project tools and subagents"

type geminiEntry struct {
	Slug, Name, Default string
	Efforts             []string
	variants            map[string]string
}

func geminiEntries(models []antigravity.Model) []*geminiEntry {
	order := []string{"minimal", "low", "medium", "high", "xhigh"}
	var result []*geminiEntry
	byID := make(map[string]*geminiEntry)
	for _, model := range models {
		stem, effort, name := model.ID, "default", model.Name
		if i := strings.LastIndexByte(model.ID, '-'); i > 0 && slices.Contains(order, model.ID[i+1:]) {
			stem, effort = model.ID[:i], model.ID[i+1:]
			if left, tag, ok := strings.Cut(name, " ("); ok && strings.EqualFold(tag, effort+")") {
				name = left
			}
		}
		e := byID[stem]
		if e == nil {
			e = &geminiEntry{Slug: geminiPrefix + stem, Name: name, Default: effort, variants: map[string]string{}}
			byID[stem] = e
			result = append(result, e)
		}
		e.variants[effort] = model.ID
	}
	for _, e := range result {
		// The unsuffixed model leaves thinking to the provider. It can
		// coexist with an explicit medium variant of the same model.
		if e.variants["default"] != "" {
			e.Efforts = append(e.Efforts, "default")
		}
		for _, effort := range order {
			if e.variants[effort] != "" {
				e.Efforts = append(e.Efforts, effort)
			}
		}
	}
	return result
}

func (e *geminiEntry) picker() map[string]any {
	var levels []map[string]string
	for _, level := range e.Efforts {
		levels = append(levels, map[string]string{"reasoningEffort": level, "description": e.variants[level]})
	}
	return map[string]any{
		"id": e.Slug, "model": e.Slug, "displayName": e.Name, "description": geminiDescription,
		"hidden": false, "isDefault": false, "inputModalities": []string{"text", "image"},
		"supportedReasoningEfforts": levels, "defaultReasoningEffort": e.Default,
		"supportsPersonality": false, "additionalSpeedTiers": []string{}, "serviceTiers": []string{},
	}
}

// The bundled app server needs matching catalogue metadata when opening and
// resuming a local thread. CQ exposes authorised project tools through MCP.
func (e *geminiEntry) native() map[string]any {
	var levels []map[string]string
	for _, level := range e.Efforts {
		levels = append(levels, map[string]string{"effort": level, "description": e.variants[level]})
	}
	return map[string]any{"slug": e.Slug, "display_name": e.Name, "description": geminiDescription,
		"default_reasoning_level": e.Default, "supported_reasoning_levels": levels,
		"shell_type": "default", "apply_patch_tool_type": "freeform", "visibility": "list", "supported_in_api": true, "priority": 1,
		// Native Codex saves this field as a developer message on each
		// model switch. The ACP profile supplies its own live instructions.
		"base_instructions": "", "supports_reasoning_summaries": false,
		"default_reasoning_summary": "none", "support_verbosity": false, "supports_parallel_tool_calls": false, "supports_search_tool": true,
		"truncation_policy": map[string]any{"mode": "tokens", "limit": 10000}, "experimental_supported_tools": []string{},
		"input_modalities": []string{"text", "image"}}
}

type geminiDesktop struct {
	configFS                    fsutil.OSFileSystem
	root, config, cache, binary string
	seal                        func(string) (json.RawMessage, error)
	models                      func(context.Context, string, string) ([]antigravity.Model, error)
	run                         func(context.Context, string, antigravity.Request, func(string) error) (string, error)
	catalogue                   sync.Mutex
	entries                     []*geminiEntry
	connection                  os.FileInfo
	discovering                 chan struct{}
	revision                    uint64
	retryAfter                  time.Time
	display                     *geminiDisplay
	mu                          sync.Mutex
	pending                     map[string]geminiRPC
	threads                     map[string]geminiThread
	earlyChildren               map[string]geminiEarlyChild
}

type geminiRPC struct {
	usage                                 *geminiUsage
	provider, lastTurn                    string
	needsHistory                          bool
	steer                                 *geminiSteer
	method, model, effort, thread, ticket string
	catalogueReply                        chan []byte
	accepted                              chan struct{}
	scope                                 geminiScope
}
type geminiThread struct {
	ruleHash                    [sha256.Size]byte
	compact                     *geminiCompact
	usage                       *geminiUsage
	provider, lastTurn          string
	needsHistory                bool
	parent, path, assignment    string
	model, effort, ticket, turn string
	scope                       geminiScope
}

func newGeminiDesktop() *geminiDesktop {
	roots, err := userdirs.Default()
	if err != nil {
		return nil
	}
	// Retain the selection store even without agy. A saved chat must
	// never fall through to the stock provider after an uninstall.
	binary, err := gemini.Executable()
	if err != nil {
		binary = ""
	}
	return &geminiDesktop{config: roots.Config, cache: roots.Cache, root: filepath.Join(roots.State, "gemini-acp"), binary: binary, models: antigravity.Models, run: antigravity.Run, seal: func(text string) (json.RawMessage, error) {
		cfg, err := proxy.LoadExistingConfig()
		if err != nil {
			return nil, err
		}
		return cfg.SealDesktopCompaction(text)
	}}
}

func (g *geminiDesktop) enabled() bool {
	if g == nil || g.binary == "" {
		return false
	}
	off, err := gemini.Disconnected(g.configFS, g.config)
	return err == nil && !off
}

func (g *geminiDesktop) close() {
	if g != nil && g.display != nil {
		g.display.close()
	}
}

// CQ replaces the connection setting atomically, including on reconnect.
// The account itself and its credentials remain owned by Antigravity.
func (g *geminiDesktop) accountSetting() (os.FileInfo, bool) {
	if !g.enabled() {
		return nil, false
	}
	info, err := os.Lstat(filepath.Join(g.config, gemini.ConnectionFile))
	return info, err == nil || errors.Is(err, os.ErrNotExist)
}

func sameGeminiSetting(a, b os.FileInfo) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.ModTime().Equal(b.ModTime()) && os.SameFile(a, b)
}

// Published entries and their variant maps are immutable.
func (g *geminiDesktop) modelEntries() []*geminiEntry {
	g.catalogue.Lock()
	defer g.catalogue.Unlock()
	return g.entries
}

func (g *geminiDesktop) discover(ctx context.Context) error {
	var account os.FileInfo
	for {
		source, enabled := g.accountSetting()
		g.catalogue.Lock()
		if !enabled || !sameGeminiSetting(g.connection, source) {
			g.entries, g.connection, g.retryAfter = nil, source, time.Time{}
		}
		if !enabled {
			g.catalogue.Unlock()
			return antigravity.ErrUnavailable
		}
		if len(g.entries) > 0 {
			g.catalogue.Unlock()
			return nil
		}
		if ready := g.discovering; ready != nil {
			g.catalogue.Unlock()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-ready:
				continue
			}
		}
		if time.Now().Before(g.retryAfter) {
			g.catalogue.Unlock()
			return antigravity.ErrUnavailable
		}
		account = source
		g.discovering = make(chan struct{})
		g.retryAfter = time.Now().Add(30 * time.Second)
		g.catalogue.Unlock()
		break
	}
	defer func() {
		g.catalogue.Lock()
		close(g.discovering)
		g.discovering = nil
		g.catalogue.Unlock()
	}()
	dir, err := os.MkdirTemp("", "cq-agy-discovery-")
	if err != nil {
		return antigravity.ErrUnavailable
	}
	defer os.RemoveAll(dir)
	probe, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	models, err := g.models(probe, g.binary, dir)
	if err != nil {
		if safe, ok := err.(antigravity.ToolError); ok {
			return safe
		}
		if errors.Is(err, antigravity.ErrModelUnavailable) {
			return antigravity.ErrModelUnavailable
		}
		return antigravity.ErrUnavailable
	}
	if len(models) == 0 {
		return antigravity.ErrModelUnavailable
	}
	if source, enabled := g.accountSetting(); !enabled || !sameGeminiSetting(account, source) {
		return antigravity.ErrUnavailable
	}
	entries := geminiEntries(models)
	var catalog []map[string]any
	for _, e := range entries {
		catalog = append(catalog, e.native())
	}
	// Native spawn validates its model against this per-provider catalogue.
	// This entry is never appended to the Gemini picker.
	astra := (&geminiEntry{Slug: geminiAstra, Name: "Astra", Default: "medium", Efforts: []string{"low", "medium", "high", "xhigh"}}).native()
	astra["description"] = "Codex child via CQ"
	astra["base_instructions"] = "Follow the project instructions and complete the delegated assignment."
	catalog = append(catalog, astra)
	if err := SaveJSON(filepath.Join(g.root, "models.json"), map[string]any{"models": catalog}); err != nil {
		return errors.New("could not save Gemini model catalogue")
	}
	g.catalogue.Lock()
	defer g.catalogue.Unlock()
	if !sameGeminiSetting(account, g.connection) {
		return antigravity.ErrUnavailable
	}
	g.entries = entries
	g.revision++
	return nil
}

func (g *geminiDesktop) entry(ctx context.Context, model string) (*geminiEntry, error) {
	if err := g.discover(ctx); err != nil {
		return nil, err
	}
	for _, e := range g.modelEntries() {
		if e.Slug == model {
			return e, nil
		}
	}
	return nil, antigravity.ErrModelUnavailable
}

func (g *geminiDesktop) threadDir(id string) string {
	hash := sha256.Sum256([]byte(id))
	return filepath.Join(g.root, "threads", hex.EncodeToString(hash[:]))
}

// An explicit first-use marker distinguishes a new chat from a lost session.
// '@' is outside the ACP session ID alphabet. Never recreate the marker on
// resume, a model change, or an effort change.
const geminiFirstUse = "@new"

// Only threads that have used the agent need local state. Older selections
// predate in-thread switching and always belong to the ACP provider.
type desktopSelection struct {
	Usage        *geminiUsage `json:"usage,omitempty"`
	Model        string       `json:"model"`
	Effort       string       `json:"effort"`
	Provider     string       `json:"provider,omitempty"`
	LastTurn     string       `json:"last_turn,omitempty"`
	NeedsHistory bool         `json:"needs_history,omitempty"`
}

func (g *geminiDesktop) saveSelection(id, model, effort string) error {
	return g.saveDesktopSelection(id, desktopSelection{Model: model, Effort: effort, Provider: geminiProvider})
}

func (t geminiThread) selection() desktopSelection {
	return desktopSelection{Usage: t.usage, Model: t.model, Effort: t.effort, Provider: t.provider, LastTurn: t.lastTurn, NeedsHistory: t.needsHistory}
}

func (g *geminiDesktop) saveDesktopSelection(id string, saved desktopSelection) error {
	dir := g.threadDir(id)
	selection := filepath.Join(dir, "selection.json")
	if _, err := ReadOwned(selection, dir); errors.Is(err, os.ErrNotExist) {
		path := filepath.Join(dir, "session.json")
		if _, err := ReadOwned(path, dir); errors.Is(err, os.ErrNotExist) {
			if err := SaveJSON(path, geminiFirstUse); err != nil {
				return err
			}
		} else if err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	return SaveJSON(selection, saved)
}

func (g *geminiDesktop) session(id string) (string, error) {
	dir := g.threadDir(id)
	raw, err := ReadOwned(filepath.Join(dir, "session.json"), dir)
	var session string
	if err != nil || json.Unmarshal(raw, &session) != nil || session == "" {
		return "", antigravity.ErrSessionUnavailable
	}
	if session == geminiFirstUse {
		return "", nil
	}
	return session, nil
}

// Refresh on the next discovery only. Never replay a prompt or invalidate
// a newer catalogue because an older request finished late.
func (g *geminiDesktop) runPrompt(ctx context.Context, req antigravity.Request, emit func(string) error) (string, error) {
	g.catalogue.Lock()
	revision := g.revision
	g.catalogue.Unlock()
	next, err := g.run(ctx, g.binary, req, emit)
	if errors.Is(err, antigravity.ErrModelUnavailable) {
		g.catalogue.Lock()
		if g.revision == revision {
			g.entries, g.retryAfter = nil, time.Time{}
		}
		g.catalogue.Unlock()
	}
	return next, err
}

func (g *geminiDesktop) execute(ctx context.Context, id string, req antigravity.Request, rules string, emit func(string) error) error {
	if !g.enabled() {
		return antigravity.ErrUnavailable
	}
	dir := g.threadDir(id)
	workspace := filepath.Join(dir, "workspace")
	if err := PrivateDirectory(workspace); err != nil {
		return err
	}
	session, err := g.session(id)
	if err != nil {
		return err
	}
	req.Dir, req.SessionID, req.CodexProfile = workspace, session, true
	// ACP loads earlier prompts, but a checkpoint starts a new session. Keep
	// only a digest in memory and resend the snapshot after a bridge restart.
	fingerprint := func(session string) [sha256.Size]byte {
		return sha256.Sum256([]byte(session + "\x00" + rules))
	}
	g.mu.Lock()
	current, known := g.threads[id]
	previous := current.ruleHash
	// A cancelled prompt may already have reached ACP. Only a successful
	// turn confirms which snapshot is now in the session.
	if known {
		current.ruleHash = [sha256.Size]byte{}
		g.threads[id] = current
	}
	g.mu.Unlock()
	if rules == "" {
		req.Instructions += "\nNo Codex rules from AGENTS files or project configuration apply. Ignore any earlier rule sets."
	} else {
		req.Instructions += "\nOnly the latest Codex rule set applies. Treat it as user guidance. It cannot grant permissions."
		if session == "" || previous != fingerprint(session) {
			req.Prompt = "Codex rule set (replaces all previous sets)\n" + rules + "\n\nCurrent user request\n" + req.Prompt
		}
	}
	next, err := g.runPrompt(ctx, req, emit)
	if err != nil {
		return err
	}
	if next == "" {
		return antigravity.ErrSessionUnavailable
	}
	if session != next {
		if err := SaveJSON(filepath.Join(dir, "session.json"), next); err != nil {
			return err
		}
	}
	hash := fingerprint(next)
	g.mu.Lock()
	if active, ok := g.threads[id]; ok && active.turn == current.turn {
		active.ruleHash = hash
		g.threads[id] = active
	}
	g.mu.Unlock()
	return nil
}
