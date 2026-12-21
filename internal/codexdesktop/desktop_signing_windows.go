//go:build windows

package codexdesktop

import (
	"context"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/jacobcxdev/cq/internal/executil"
	"golang.org/x/sys/windows"
)

// Git's long-lived signing agent and smart card daemon can inherit the Store
// package job from a terminal inside ChatGPT. They then block activation of
// the next version even after ChatGPT exits. Start the normal per-user agent
// from the external broker first. Never stop an existing signing session.
func prepareWindowsGitSigning() {
	if windows.GetCurrentProcessToken().IsElevated() {
		return
	}
	programs, err := windows.KnownFolderPath(windows.FOLDERID_ProgramFiles, 0)
	if err != nil {
		return
	}
	git := filepath.Join(programs, "Git")
	bin := filepath.Join(git, "usr", "bin")
	gpg := filepath.Join(bin, "gpg.exe")
	resolved, err := exec.LookPath("gpg.exe")
	if err != nil || !dotsSamePath(resolved, gpg) {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	const filter = `^(commit\.gpgsign|tag\.gpgsign|gpg\.(format|program|openpgp\.program))$`
	config := exec.CommandContext(ctx, filepath.Join(git, "cmd", "git.exe"), "config", "--global", "--get-regexp", filter)
	config.Dir = git
	executil.SuppressConsoleWindow(config)
	output, err := config.Output()
	if err != nil || !usesWindowsGitSigning(string(output), gpg) {
		return
	}
	// Signing is optional. A missing or broken agent must not block Desktop.
	launch := exec.CommandContext(ctx, filepath.Join(bin, "gpgconf.exe"), "--launch", "gpg-agent")
	launch.Dir = bin
	executil.SuppressConsoleWindow(launch)
	_ = launch.Run()
}

func usesWindowsGitSigning(config, gpg string) bool {
	var commits, tags bool
	for line := range strings.Lines(config) {
		key, value, _ := strings.Cut(strings.TrimSpace(line), " ")
		switch key {
		case "gpg.format":
			if value != "openpgp" {
				return false
			}
		case "gpg.program", "gpg.openpgp.program":
			if value != "gpg" && value != "gpg.exe" && !dotsSamePath(value, gpg) {
				return false
			}
		case "commit.gpgsign", "tag.gpgsign":
			enabled := value == "true" || value == "yes" || value == "on" || value == "1"
			if key == "commit.gpgsign" {
				commits = enabled
			} else {
				tags = enabled
			}
		default:
			return false
		}
	}
	return commits || tags
}
