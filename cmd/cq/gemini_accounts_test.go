package main

import (
	"path/filepath"
	"testing"

	"github.com/alecthomas/kong"
	"github.com/jacobcxdev/cq/internal/fsutil"
	geminiprov "github.com/jacobcxdev/cq/internal/provider/gemini"
)

func TestGeminiAccountConnection(t *testing.T) {
	fsys := fsutil.NewMemFS()
	dir := filepath.Join(string(filepath.Separator), "cq")
	if disconnected, err := geminiprov.Disconnected(fsys, dir); err != nil || disconnected {
		t.Fatalf("default should discover the Antigravity login: disconnected=%t, error=%v", disconnected, err)
	}
	for _, tc := range []struct {
		setting      string
		disconnected bool
		wantErr      bool
	}{
		{"disconnected\n", true, false},
		{"connected\n", false, false},
		{"bad\n", true, true},
	} {
		if err := fsutil.SecureAtomicWrite(fsys, filepath.Join(dir, geminiprov.ConnectionFile), []byte(tc.setting)); err != nil {
			t.Fatal(err)
		}
		if got, err := geminiprov.Disconnected(fsys, dir); got != tc.disconnected || (err != nil) != tc.wantErr {
			t.Fatalf("read setting %q: disconnected=%t, error=%v", tc.setting, got, err)
		}
	}
}

func TestGeminiAccountCommands(t *testing.T) {
	for _, command := range []string{"accounts", "remove", "connect"} {
		t.Run(command, func(t *testing.T) {
			var cli CLI
			parser, err := kong.New(&cli, cliKongOptions()...)
			if err != nil {
				t.Fatal(err)
			}
			parsed, err := parser.Parse([]string{"gemini", command})
			if err != nil {
				t.Fatal(err)
			}
			if parsed.Command() != "gemini "+command {
				t.Fatalf("unexpected Gemini command: %q", parsed.Command())
			}
		})
	}
}
