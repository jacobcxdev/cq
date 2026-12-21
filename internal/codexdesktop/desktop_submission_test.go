package codexdesktop

import (
	"os/exec"
	"strings"
	"testing"
)

func TestRemoteSubmissionRecovery(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatal("Node.js is required for the Desktop recovery fixture")
	}
	s := &Settings{NativeBindings: &NativeBindings{BusAsset: "fixture.js", Rspack: &NativeRspackBindings{}}}
	command := exec.Command(node, "desktop_submission_test.js")
	command.Stdin = strings.NewReader(desktopWindowScript(s, "true"))
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("submission recovery: %v\n%s", err, output)
	}
	// Older builds have no manager service. Their existing picker must still run.
	if got := desktopWindowScript(&Settings{}, "true"); got != "true" {
		t.Fatalf("unexpected recovery on unsupported client")
	}
}

func TestDesktopRecoveryTarget(t *testing.T) {
	for _, test := range []struct{ host, id string }{
		{"local", "00000000-0000-7000-8000-000000000001"},
		{"remote-control:env_abc", "not-an-id"},
	} {
		if _, err := (Controller{}).RecoverSubmission(t.Context(), test.host, test.id); err == nil || !strings.Contains(err.Error(), "remote Codex chat link") {
			t.Fatalf("invalid target %v", err)
		}
	}
}

func TestFailedRemoteHandoff(t *testing.T) {
	s := &Settings{IntegrationMode: "native", NativeBindings: &NativeBindings{BusAsset: "fixture.js", Rspack: &NativeRspackBindings{}}}
	const call = `{"method":"item/completed","params":{"item":{"type":"mcpToolCall","server":"codex_app","tool":"send_message_to_thread","status":"failed","arguments":{"hostId":"remote-control:env_abc","threadId":"00000000-0000-7000-8000-000000000001","prompt":"never pass this payload"}}}}`
	for _, name := range []string{"mcpToolCall", "dynamicToolCall"} {
		raw := call
		if name == "dynamicToolCall" {
			raw = strings.NewReplacer("mcpToolCall", name, "server", "namespace").Replace(call)
		}
		script := failedHandoffScript(s, []byte(raw))
		if !strings.Contains(script, `"automatic":true`) || !strings.Contains(script, "remote-control:env_abc") ||
			!strings.Contains(script, "00000000-0000-7000-8000-000000000001") || strings.Contains(script, "never pass this payload") {
			t.Fatalf("missing or unsafe %s recovery", name)
		}
		for _, old := range []string{"item/completed", "codex_app", "send_message_to_thread", "failed", "remote-control:env_", "00000000", name} {
			if failedHandoffScript(s, []byte(strings.Replace(raw, old, "other", 1))) != "" {
				t.Errorf("accepted invalid %s", old)
			}
		}
	}
}
