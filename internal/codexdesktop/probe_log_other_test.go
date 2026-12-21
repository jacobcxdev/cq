//go:build !windows

package codexdesktop

import "testing"

func probeLogTestAnchor(t *testing.T) string { return t.TempDir() }

func setLegacyProbeLogPermissions(*testing.T, string) {}
