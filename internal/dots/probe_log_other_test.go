//go:build !windows

package dots

import "testing"

func probeLogTestAnchor(t *testing.T) string { return t.TempDir() }

func setLegacyProbeLogPermissions(*testing.T, string) {}
