package harness

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"

	"github.com/jacobcxdev/cq/internal/executil"
)

// Read-only inventory must see the configuration the installed client uses.
func nativeAppServerCommand(ctx context.Context, executable, cwd string) *exec.Cmd {
	command := exec.CommandContext(ctx, executable, "app-server", "--stdio")
	executil.SuppressConsoleWindow(command)
	command.Dir = cwd
	return command
}

type nativeInventoryMessage struct {
	ID     json.RawMessage `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  json.RawMessage `json:"error"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

func (msg *nativeInventoryMessage) decode(line []byte) error {
	if json.Unmarshal(line, msg) != nil {
		return fmt.Errorf("invalid native inventory protocol JSON")
	}
	if msg.Method == "configWarning" {
		// Codex can exit successfully after replacing invalid configuration
		// with defaults. Ignored fields alone do not invalidate the inventory.
		var warning struct{ Summary string }
		if json.Unmarshal(msg.Params, &warning) != nil || strings.TrimSpace(warning.Summary) == "" {
			return fmt.Errorf("invalid native configuration warning")
		}
		if strings.Contains(strings.ToLower(warning.Summary), "using defaults") {
			return fmt.Errorf("native app-server fell back to default configuration")
		}
	}
	return nil
}
