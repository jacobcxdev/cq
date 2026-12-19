package gemini

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
)

// Executable finds the official Antigravity CLI, including when a desktop
// app or background service lacks the user's interactive shell PATH.
func Executable() (string, error) {
	name := "agy"
	if runtime.GOOS == "windows" {
		name = "agy.exe"
	}
	path, err := exec.LookPath(name)
	if err == nil && !filepath.IsAbs(path) {
		return "", exec.ErrDot
	}
	if !errors.Is(err, exec.ErrNotFound) {
		return path, err
	}

	home, _ := os.UserHomeDir()
	dirs := []string{filepath.Join(home, ".local", "bin"), "/usr/local/bin"}
	switch runtime.GOOS {
	case "darwin":
		dirs = append(dirs, "/opt/homebrew/bin")
	case "windows":
		dirs = []string{filepath.Join(os.Getenv("LOCALAPPDATA"), "agy", "bin")}
	}
	for _, dir := range dirs {
		if filepath.IsAbs(dir) {
			if path, err := exec.LookPath(filepath.Join(dir, name)); err == nil {
				return path, nil
			}
		}
	}
	return "", err
}

// CommandEnv supplies the CLI with host paths, locale and access to its own
// sign-in. Never pass CQ's parent process environment or API keys wholesale.
func CommandEnv() []string {
	env := []string{}
	for _, key := range []string{
		"HOME", "USER", "LOGNAME", "PATH", "LANG", "LC_ALL", "LC_CTYPE", "TMPDIR", "TMP", "TEMP",
		"XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME", "XDG_RUNTIME_DIR", "DBUS_SESSION_BUS_ADDRESS",
		"SystemRoot", "LOCALAPPDATA", "APPDATA", "USERPROFILE", "USERNAME", "HOMEDRIVE", "HOMEPATH", "PATHEXT", "ProgramData",
	} {
		if value, ok := os.LookupEnv(key); ok {
			env = append(env, key+"="+value)
		}
	}
	return env
}
