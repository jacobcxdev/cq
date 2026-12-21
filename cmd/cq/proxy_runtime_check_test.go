package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/jacobcxdev/cq/internal/installer"
	"github.com/jacobcxdev/cq/internal/proxy"
)

func TestRuntimeCheckDoesNotCreateConfigurationOrCoordinator(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "config", "cq", "proxy.json")
	var output bytes.Buffer
	if err := writeProxyRuntimeCheck(&output, func() (*proxy.Config, error) { return proxy.LoadConfigFile(path) }); err != nil {
		t.Fatal(err)
	}
	var check installer.RuntimeCheckV1
	if err := json.Unmarshal(output.Bytes(), &check); err != nil {
		t.Fatal(err)
	}
	if check.ProtocolVersion != installer.RuntimeUpgradeProtocolVersion {
		t.Fatal("protocol mismatch")
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("preflight created state: %v", entries)
	}
}
func TestRuntimeCheckRejectsInvalidConfiguration(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "config", "cq", "proxy.json")
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("invalid"), 0o600); err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	if err := writeProxyRuntimeCheck(&output, func() (*proxy.Config, error) { return proxy.LoadConfigFile(path) }); err == nil {
		t.Fatal("invalid configuration accepted")
	}
}
