package main

import (
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// Keep script paths in the shell's namespace and Go file I/O in the host's.
func shellPath(path string) string {
	if runtime.GOOS != "windows" || !filepath.IsAbs(path) {
		return path
	}
	path = filepath.ToSlash(path)
	if len(path) >= 3 && path[1] == ':' {
		return "/" + strings.ToLower(path[:1]) + path[2:]
	}
	return path
}

func releaseScript(t *testing.T, root, name string, args ...string) *exec.Cmd {
	t.Helper()
	script := filepath.Join(root, "scripts", name)
	if runtime.GOOS != "windows" {
		return exec.Command(script, args...)
	}
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Fatal("release script tests require Git for Windows sh on PATH")
	}
	return exec.Command(sh, append([]string{shellPath(script)}, args...)...)
}
