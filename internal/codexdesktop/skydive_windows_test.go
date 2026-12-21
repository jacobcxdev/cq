//go:build windows

package codexdesktop

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestWindowsSkydiveProxyScope(t *testing.T) {
	root := filepath.Join(t.TempDir(), "OpenAI.Codex_26.1215.5372.0_x64__2p2nqsd0c76g0")
	cfg := &Settings{IntegrationMode: "native", AppPath: root}
	env := []string{"USER_SETTING=keep"}
	const endpoint = "http://127.0.0.1:32124"
	prepared := windowsSkydiveEnvironment(env, 32124)
	if environmentValue(prepared, "HTTPS_PROXY") != endpoint || environmentValue(prepared, "NO_PROXY") != "localhost,127.0.0.1,::1" {
		t.Fatal("missing scoped Skydive route or loopback exclusion")
	}
	_, _, stock, _, err := cloudInvocation(cfg, []string{"--version"}, prepared)
	if err != nil || environmentValue(stock, "HTTPS_PROXY") != "" || environmentValue(stock, "NO_PROXY") != "" || environmentValue(stock, "USER_SETTING") != "keep" {
		t.Fatal("Desktop transport leaked into stock CLI")
	}
	for _, supplied := range []string{"https_proxy=http://proxy.example:9090", "All_Proxy=socks5://proxy.example:9090"} {
		given := append(slices.Clone(env), supplied)
		if !slices.Equal(windowsSkydiveEnvironment(given, 32124), given) {
			t.Error("overrode user proxy")
		}
	}
	given := append(slices.Clone(env), "no_proxy=corp.example")
	prepared = windowsSkydiveEnvironment(given, 32124)
	if environmentValue(prepared, "NO_PROXY") != "corp.example,localhost,127.0.0.1,::1" {
		t.Error("lost user exclusions")
	}
	_, _, stock, _, err = cloudInvocation(cfg, []string{"app-server"}, prepared)
	if err != nil || environmentValue(stock, "NO_PROXY") != "corp.example" || environmentValue(stock, "HTTPS_PROXY") != "" {
		t.Error("changed CLI proxy exclusions")
	}
}

func TestWindowsSkydiveRelaunchDropsStaleListener(t *testing.T) {
	// A replacement package without Skydive should recover the original
	// settings, even if the previous listener is no longer reachable.
	given := windowsSkydiveEnvironment([]string{"NO_PROXY=corp.example"}, 32124)
	cfg := &Settings{AppPath: t.TempDir()}
	env := desktopSkydiveEnvironment(cfg, given, 32125)
	if environmentValue(env, "HTTPS_PROXY") != "" || environmentValue(env, "CQ_DOTS_SKYDIVE_PROXY") != "" || environmentValue(env, "NO_PROXY") != "corp.example" {
		t.Error("inherited expired listener or lost user exclusions")
	}
}

func TestWindowsSkydivePackageImage(t *testing.T) {
	root := filepath.Join(t.TempDir(), "OpenAI.Codex_26.1215.5372.0_x64__2p2nqsd0c76g0")
	image := filepath.Join(root, "app", "resources", "skydive", "Skydive.exe")
	for _, test := range []struct {
		path string
		ok   bool
	}{
		{image, true}, {filepath.Join(root, "app", "ChatGPT.exe"), false},
		{filepath.Join(t.TempDir(), "Skydive.exe"), false}, {image + ".old", false},
	} {
		if windowsSkydiveImage(root, test.path) != test.ok {
			t.Errorf("wrong image admission for %q", test.path)
		}
	}
}

func TestWindowsSkydiveTunnelReceipt(t *testing.T) {
	root := filepath.Join(windowsDotsTestRoot(t), "runtime")
	if err := PrivateDirectory(root); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "realtime-events.jsonl")
	event := realtimeEventSink(root)
	event(map[string]any{"opaque_tunnel_host": "chatgpt.com", "skydive": false})
	event(map[string]any{"signalling_status": 200})
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("unexpected event file for unrelated connections: %v", err)
	}
	event(map[string]any{"opaque_tunnel_host": "chatgpt.com", "skydive": true, "unrelated": "omit"})
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var row map[string]any
	if json.Unmarshal(data, &row) != nil || len(row) != 3 || row["skydive"] != true || row["opaque_tunnel_host"] != "chatgpt.com" || row["at"] == nil {
		t.Fatal("expected only a timestamp and the verified tunnel metadata")
	}
	if err := windowsValidatePrivateFile(path); err != nil {
		t.Fatal(err)
	}
}
