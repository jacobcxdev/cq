//go:build !windows

package main

import (
	"os"
	"testing"
)

func denyFixtureRead(t *testing.T, path string) {
	t.Helper()
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
}
