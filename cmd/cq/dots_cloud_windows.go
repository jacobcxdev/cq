//go:build windows

package main

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/jacobcxdev/cq/internal/codexdesktop"
)

func windowsDotsCloudRoot(self, root string, args []string) string {
	if len(args) != 0 && args[0] == "__dots" {
		return ""
	}
	if root == "" {
		// Desktop tool workers can launch the staged wrapper without the
		// launcher's environment. Its installation layout identifies the root.
		root = filepath.Dir(filepath.Dir(self))
	}
	if !filepath.IsAbs(root) || filepath.Clean(root) != root ||
		!strings.EqualFold(filepath.Clean(self), codexdesktop.WindowsCloudWrapperPath(root)) {
		return ""
	}
	return root
}

func runWindowsDotsCloudEntry(args []string, stdin io.Reader, stdout, stderr io.Writer) (bool, error) {
	root := os.Getenv(codexdesktop.WindowsCloudRootEnv)
	self, err := os.Executable()
	if err != nil {
		if root == "" {
			return false, nil
		}
		return true, errors.New("Dots cloud helper executable path unavailable")
	}
	root = windowsDotsCloudRoot(self, root, args)
	if root == "" {
		return false, nil
	}
	_, stock, err := resolveWindowsHarnessDesktop()
	if err != nil {
		return true, err
	}
	return true, codexdesktop.RunWindowsDotsCloudStdio(context.Background(), root, stock, args, stdin, stdout, stderr)
}
