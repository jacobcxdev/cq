package codexdesktop

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/jacobcxdev/cq/internal/antigravity"
	"github.com/jacobcxdev/cq/internal/fsutil"
	"github.com/jacobcxdev/cq/internal/provider/gemini"
)

func TestGeminiCatalogueRefreshAfterRejection(t *testing.T) {
	g := testGemini(t)
	var loads atomic.Int32
	g.models = func(context.Context, string, string) ([]antigravity.Model, error) {
		if loads.Add(1) == 1 {
			return []antigravity.Model{{ID: "gemini-neon-low", Name: "Gemini Neon"}}, nil
		}
		return []antigravity.Model{{ID: "gemini-carbon-high", Name: "Gemini Carbon"}}, nil
	}
	const slug = "cq-agy-gemini-neon"
	for range 3 {
		if _, err := g.entry(t.Context(), slug); err != nil {
			t.Fatal(err)
		}
	}
	if err := g.saveSelection("chat", slug, "low"); err != nil {
		t.Fatal(err)
	}
	if err := SaveJSON(filepath.Join(g.threadDir("chat"), "session.json"), "original"); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	g.run = func(context.Context, string, antigravity.Request, func(string) error) (string, error) {
		calls.Add(1)
		return "", antigravity.ErrModelUnavailable
	}
	if err := g.execute(t.Context(), "chat", antigravity.Request{Model: "gemini-neon-low"}, "", func(string) error { return nil }); !errors.Is(err, antigravity.ErrModelUnavailable) {
		t.Fatal("lost the original rejection")
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if _, err := g.entry(t.Context(), "cq-agy-gemini-carbon"); err != nil {
				t.Errorf("replacement model unavailable: %v", err)
			}
			reply := g.pickerReply([]byte(`{"result":{"data":[]}}`), "", true)
			if strings.Contains(string(reply), "Gemini Neon") || !strings.Contains(string(reply), "Gemini Carbon") {
				t.Error("stale picker")
			}
		})
	}
	wg.Wait()
	if session, _ := g.session("chat"); session != "original" || calls.Load() != 1 || loads.Load() != 2 {
		t.Fatalf("replayed prompt, changed chat or did not coalesce discovery: %d runs, %d probes", calls.Load(), loads.Load())
	}
}

func TestGeminiCatalogueAccountChange(t *testing.T) {
	g := testGemini(t)
	g.config = filepath.Join(filepath.Dir(g.root), "config")
	if err := PrivateDirectory(g.config); err != nil {
		t.Fatal(err)
	}
	fsys, err := fsutil.NewPrivateDestinationFileSystem(g.config)
	if err != nil {
		t.Fatal(err)
	}
	g.configFS = fsys
	account := filepath.Join(g.config, gemini.ConnectionFile)
	loads := 0
	g.models = func(context.Context, string, string) ([]antigravity.Model, error) {
		loads++
		if loads == 2 {
			return nil, antigravity.ErrUnavailable
		}
		return []antigravity.Model{{ID: "gemini-neon-low", Name: "Gemini Neon"}}, nil
	}
	if err := g.discover(t.Context()); err != nil {
		t.Fatal(err)
	}
	for i, state := range []string{"connected", "disconnected", "connected"} {
		if err := fsutil.SecureAtomicWrite(fsys, account, []byte(state+"\n")); err != nil {
			t.Fatal(err)
		}
		if err := g.discover(t.Context()); (err == nil) != (i == 2) {
			t.Fatalf("unexpected discovery after step %d: %v", i, err)
		}
	}
	if loads != 3 {
		t.Fatalf("probes = %d, want 3", loads)
	}
}

func TestGeminiCatalogueLateRejection(t *testing.T) {
	g := testGemini(t)
	loads := 0
	models := g.models
	g.models = func(ctx context.Context, binary, dir string) ([]antigravity.Model, error) {
		loads++
		return models(ctx, binary, dir)
	}
	if err := g.discover(t.Context()); err != nil {
		t.Fatal(err)
	}
	// Simulate a second turn rejecting the old model and refreshing while
	// the first is still waiting for its own provider reply.
	g.run = func(ctx context.Context, _ string, r antigravity.Request, emit func(string) error) (string, error) {
		if r.Prompt == "first" {
			if _, err := g.runPrompt(ctx, antigravity.Request{Prompt: "second"}, emit); !errors.Is(err, antigravity.ErrModelUnavailable) {
				t.Fatal(err)
			}
			if err := g.discover(ctx); err != nil {
				t.Fatal(err)
			}
		}
		return "", antigravity.ErrModelUnavailable
	}
	if _, err := g.runPrompt(t.Context(), antigravity.Request{Prompt: "first"}, nil); !errors.Is(err, antigravity.ErrModelUnavailable) {
		t.Fatal("lost model rejection")
	}
	if err := g.discover(t.Context()); err != nil || loads != 2 {
		t.Fatalf("late rejection evicted a newer catalogue: %v, %d probes", err, loads)
	}
}

func TestGeminiCatalogueCancelledWaiter(t *testing.T) {
	g := testGemini(t)
	models := g.models
	g.models = func(ctx context.Context, binary, dir string) ([]antigravity.Model, error) {
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		if err := g.discover(cancelled); !errors.Is(err, context.Canceled) {
			t.Fatal("cancelled waiter did not return")
		}
		return models(ctx, binary, dir)
	}
	if err := g.discover(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestGeminiUnspecifiedEffort(t *testing.T) {
	plain := antigravity.Model{ID: "gemini-helium", Name: "Gemini Helium"}
	medium := antigravity.Model{ID: "gemini-helium-medium", Name: "Gemini Helium (Medium)"}
	for _, models := range [][]antigravity.Model{{plain}, {medium, plain}, {plain, medium}} {
		entries := geminiEntries(models)
		if len(entries) != 1 || entries[0].variants["default"] != plain.ID || len(entries[0].Efforts) != len(models) || len(models) > 1 && entries[0].variants["medium"] != medium.ID {
			t.Fatal("unsuffixed model changed or replaced an advertised effort")
		}
	}
}

func TestGeminiCatalogueHealth(t *testing.T) {
	for _, tc := range []struct{ failure, want error }{
		{antigravity.ErrIncompatible, antigravity.ErrIncompatible},
		{antigravity.ErrModelUnavailable, antigravity.ErrModelUnavailable},
		{nil, antigravity.ErrModelUnavailable},
		{errors.New("private provider text"), antigravity.ErrUnavailable},
	} {
		g := testGemini(t)
		g.models = func(context.Context, string, string) ([]antigravity.Model, error) { return nil, tc.failure }
		if err := g.discover(t.Context()); !errors.Is(err, tc.want) {
			t.Errorf("catalogue failure = %v, want %v", err, tc.want)
		}
	}
}

func TestGeminiProviderEffortRoundTrip(t *testing.T) {
	const variant = "helium-very-high"
	g := testGemini(t)
	g.entries = geminiEntries([]antigravity.Model{
		{ID: "helium-low", Name: "Helium", Effort: "low"},
		{ID: variant, Name: "Helium", Effort: "very-high"},
		{ID: "another-highway", Name: "Another"},
	})
	slug, effort := g.variantSelection(variant)
	if len(g.entries) != 2 || slug != geminiPrefix+"helium" || effort != "very-high" || g.entries[0].variants[effort] != variant {
		t.Fatalf("wrong variant mapping: %q %q", slug, effort)
	}
}
