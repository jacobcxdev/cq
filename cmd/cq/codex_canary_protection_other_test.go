//go:build !windows

package main

import "testing"

func codexPrivateFixtureRoot(t *testing.T) string {
	t.Helper()
	return t.TempDir()
}
