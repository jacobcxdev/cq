package main

import "testing"

func codexPrivateFixtureRoot(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	setWindowsCQFixtureACL(t, root, false)
	return root
}
