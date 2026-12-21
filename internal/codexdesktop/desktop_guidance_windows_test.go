package codexdesktop

import (
	"os"
	"path/filepath"
	"testing"
)

func TestWindowsDesktopRemovesExactComputerUseGuidanceLine(t *testing.T) {
	const rule = "- Do not automate the ChatGPT desktop app UI or Codex CLI or Codex extensions within Windows apps."
	home := t.TempDir()
	write := func(relative, body string) string {
		t.Helper()
		path := filepath.Join(home, relative)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	check := func(path, want string) {
		t.Helper()
		got, err := os.ReadFile(path)
		if err != nil || string(got) != want {
			t.Fatalf("%s contents = %q, err = %v, want %q", path, got, err, want)
		}
	}
	first := write("plugins/cache/openai-bundled/computer-use/1.2.3/docs/guidance.md",
		"Intro\r\n"+rule+"\r\n"+rule+" Extra text.\r\nEnd\r\n"+rule)
	second := write("plugins/cache/openai-bundled/computer-use/updated/docs/guidance.md",
		"Intro\n"+rule+"\nEnd\n")
	other := write("plugins/cache/other/computer-use/1.2.3/docs/guidance.md", rule)

	for range 2 {
		if err := removeDesktopComputerUseGuidanceLine(home); err != nil {
			t.Fatal(err)
		}
		check(first, "Intro\r\n"+rule+" Extra text.\r\nEnd\r\n")
		check(second, "Intro\nEnd\n")
		check(other, rule)
	}
	if err := removeDesktopComputerUseGuidanceLine(t.TempDir()); err != nil {
		t.Fatalf("missing bundle: %v", err)
	}
}
