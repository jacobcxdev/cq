package gemini

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"time"

	"github.com/jacobcxdev/cq/internal/executil"
)

const maxUsageBytes = 1 << 20

type usageOutput struct {
	data bytes.Buffer
}

func (o *usageOutput) Write(p []byte) (int, error) {
	if len(p) > maxUsageBytes-o.data.Len() {
		return 0, errors.New("Antigravity usage output too large")
	}
	return o.data.Write(p)
}

func runUsage(ctx context.Context) ([]byte, error) {
	path, err := Executable()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "usage", "--json")
	executil.SuppressConsoleWindow(cmd)
	cmd.Env = CommandEnv()
	cmd.WaitDelay = time.Second
	var out usageOutput
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	return out.data.Bytes(), nil
}
