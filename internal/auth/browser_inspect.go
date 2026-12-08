package auth

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

// ChromiumBrowser matches a browser identifier or its standard user data
// directory to the browser's settings URL scheme.
func ChromiumBrowser(value string) string {
	value = strings.ToLower(strings.ReplaceAll(value, `\`, "/"))
	switch {
	case strings.Contains(value, "/dia/"), strings.Contains(value, "thebrowser.dia"), value == "dia":
		return "dia"
	case strings.Contains(value, "microsoft edge"), strings.Contains(value, "microsoft-edge"), strings.Contains(value, "msedge"), strings.Contains(value, "edgemac"):
		return "edge"
	case strings.Contains(value, "chromium"):
		return "chromium"
	case strings.Contains(value, "chrome"):
		return "chrome"
	default:
		return ""
	}
}

// OpenBrowserRemoteInspect launches the browser's own remote debugging page in
// its ordinary window. CQ still waits for the user to enable debugging there.
func OpenBrowserRemoteInspect(ctx context.Context, browser string) error {
	var settings, app, bundle string
	var windowsPath, linuxNames []string
	switch browser {
	case "dia":
		settings, app, bundle = "dia://inspect/#remote-debugging", "Dia", "company.thebrowser.dia"
	case "edge":
		settings, app, bundle = "edge://inspect/#remote-debugging", "Microsoft Edge", "com.microsoft.edgemac"
		windowsPath = []string{"Microsoft", "Edge", "Application", "msedge.exe"}
		linuxNames = []string{"microsoft-edge", "microsoft-edge-stable"}
	case "chrome":
		settings, app, bundle = "chrome://inspect/#remote-debugging", "Google Chrome", "com.google.Chrome"
		windowsPath = []string{"Google", "Chrome", "Application", "chrome.exe"}
		linuxNames = []string{"google-chrome", "google-chrome-stable"}
	case "chromium":
		settings, app, bundle = "chrome://inspect/#remote-debugging", "Chromium", "org.chromium.Chromium"
		linuxNames = []string{"chromium", "chromium-browser"}
	default:
		return fmt.Errorf("open remote debugging settings in your regular browser at dia://inspect/#remote-debugging in Dia or chrome://inspect/#remote-debugging in Chrome")
	}

	var candidates []string
	switch runtime.GOOS {
	case "darwin":
		appRoots := []string{"/Applications"}
		if home, err := os.UserHomeDir(); err == nil {
			appRoots = append(appRoots, filepath.Join(home, "Applications"))
		}
		for _, root := range appRoots {
			candidates = append(candidates, filepath.Join(root, app+".app", "Contents", "MacOS", app))
		}
	case "windows":
		if len(windowsPath) != 0 {
			for _, name := range []string{"ProgramFiles", "ProgramFiles(x86)", "LOCALAPPDATA"} {
				if root := os.Getenv(name); filepath.IsAbs(root) {
					candidates = append(candidates, filepath.Join(append([]string{root}, windowsPath...)...))
				}
			}
		}
	case "linux":
		candidates = linuxNames
	}
	for _, candidate := range candidates {
		if path, err := exec.LookPath(candidate); err == nil {
			if err := startBrowser(ctx, exec.CommandContext, path, settings); err == nil {
				return nil
			}
		}
	}
	if runtime.GOOS == "darwin" && startBrowser(ctx, exec.CommandContext, "open", "-b", bundle, settings) == nil {
		return nil
	}
	return fmt.Errorf("open %s in a regular browser window and enable remote debugging", settings)
}
