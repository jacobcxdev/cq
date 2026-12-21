//go:build windows

package codexdesktop

import (
	"path/filepath"
	"testing"
)

func TestWindowsDesktopSigningAgent(t *testing.T) {
	bin := `C:\Program Files\Git\usr\bin`
	for _, tc := range []struct {
		name, config string
		want         bool
	}{
		{"no signing", "", false},
		{"disabled", "commit.gpgsign false", false},
		{"default OpenPGP", "commit.gpgsign true", true},
		{"Git for Windows", "commit.gpgsign true\ngpg.format openpgp\ngpg.program gpg", true},
		{"tags only", "tag.gpgsign true", true},
		{"SSH", "commit.gpgsign true\ngpg.format ssh", false},
		{"custom", "commit.gpgsign true\ngpg.openpgp.program C:/other/gpg.exe", false},
		{"overridden", "commit.gpgsign true\ncommit.gpgsign false", false},
		{"invalid", "commit.gpgsign invalid", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := usesWindowsGitSigning(tc.config, filepath.Join(bin, "gpg.exe")); got != tc.want {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}
