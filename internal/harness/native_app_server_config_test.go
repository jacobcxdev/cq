package harness

import (
	"encoding/json"
	"testing"
)

func TestNativeInventoryConfigWarnings(t *testing.T) {
	for _, scenario := range []struct {
		name    string
		message string
		wantErr bool
	}{
		{"known", "Codex is ignoring 1 unrecognized configuration setting.\n  user (config.toml): `computer_use.windows.always_allowed_app_ids` is ignored.", false},
		{"other", "Codex is ignoring 1 unrecognized configuration setting.\n  user (config.toml): `bogus` is ignored.", false},
		{"both", "Codex is ignoring 2 unrecognized configuration settings.\n  user (config.toml): `bogus` is ignored.\n  user (config.toml): `computer_use.windows.always_allowed_app_ids` is ignored.", false},
		{"missing", "", true},
		{"config fallback", "Invalid configuration; using defaults.", true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			var msg nativeInventoryMessage
			line, err := json.Marshal(map[string]any{"method": "configWarning", "params": map[string]string{"summary": scenario.message}})
			if err != nil {
				t.Fatal(err)
			}
			if gotErr := msg.decode(line); (gotErr != nil) != scenario.wantErr {
				t.Fatalf("warning validation error = %v, want error %v", gotErr, scenario.wantErr)
			}
		})
	}
}
