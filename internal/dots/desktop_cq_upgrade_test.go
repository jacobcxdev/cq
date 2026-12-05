package dots

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"testing"
)

func TestAdoptDesktopRuntimeAfterUpgrade(t *testing.T) {
	tests := []struct {
		name      string
		current   bool
		stopped   bool
		stopErr   error
		launchErr error
		want      []string
	}{
		{name: "current adapter", current: true},
		{name: "stale idle managed app", stopped: true, want: []string{"stop", "launch"}},
		{name: "app still active", want: []string{"stop"}},
		{name: "shutdown failed", stopErr: errors.New("shutdown failed"), want: []string{"stop"}},
		{name: "launch failed", stopped: true, launchErr: errors.New("launch failed"), want: []string{"stop", "launch"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var calls []string
			adopted, err := adoptDesktopRuntimeAfterUpgrade(context.Background(), tt.current,
				func(context.Context) (bool, error) {
					calls = append(calls, "stop")
					return tt.stopped, tt.stopErr
				},
				func(context.Context) error {
					calls = append(calls, "launch")
					return tt.launchErr
				},
			)
			if !reflect.DeepEqual(calls, tt.want) {
				t.Fatalf("calls = %v, want %v", calls, tt.want)
			}
			wantErr := tt.stopErr
			if wantErr == nil {
				wantErr = tt.launchErr
			}
			if !errors.Is(err, wantErr) {
				t.Fatalf("error = %v, want %v", err, wantErr)
			}
			if wantAdopted := tt.current || tt.stopped && wantErr == nil; adopted != wantAdopted {
				t.Fatalf("adopted = %v, want %v", adopted, wantAdopted)
			}
		})
	}
}

func TestDesktopCQUpgradeRendererReadiness(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node.js is required for the renderer fixture")
	}
	script, err := os.ReadFile("desktop_cq_upgrade.js")
	if err != nil {
		t.Fatal(err)
	}
	program := `
const assert = require('node:assert/strict');
const vm = require('node:vm');
const fs = require('node:fs');
const source = fs.readFileSync(0, 'utf8');

async function check({ draft = false, draftDuringProbe = false, activityDuringProbe = false, threads = [], cursor = null, probeFailed = false, host = 'local', expected }) {
  const listeners = new Set();
  const window = {
    addEventListener: (_, listener) => listeners.add(listener),
    removeEventListener: (_, listener) => listeners.delete(listener),
    electronBridge: {
      getSharedObjectSnapshotValue: () => ({ id: host }),
      sendMessageFromView: async ({ type, request }) => {
        assert.equal(type, 'mcp-request');
        let result;
        if (request.method === 'thread/loaded/list') result = { data: threads.map((_, i) => String(i)), nextCursor: cursor };
        if (request.method === 'thread/list') {
          result = { data: threads.map((status, i) => ({ id: String(i), status: { type: status } })) };
          if (draftDuringProbe) draft = true;
          if (activityDuringProbe) {
            for (const listener of listeners) listener({ data: { type: 'mcp-notification', hostId: 'local', message: { method: 'turn/started' } } });
          }
        }
        const response = probeFailed ? { id: request.id, error: {} } : { id: request.id, result };
        for (const listener of listeners) listener({ data: { type: 'mcp-response', message: response } });
      }
    }
  };
  const document = { querySelectorAll: () => draft ? [{ textContent: 'unsent' }] : [] };
  const value = await vm.runInNewContext(source, {
    window, document, crypto: require('node:crypto').webcrypto, setTimeout, clearTimeout,
  });
  assert.equal(value, expected);
  assert.equal(listeners.size, 0);
}
(async () => {
  await check({ threads: ['idle'], expected: true });
  await check({ threads: ['idle', 'active'], expected: false });
  await check({ threads: ['notLoaded'], expected: false });
  await check({ cursor: 'more', expected: false });
  await check({ probeFailed: true, expected: false });
  await check({ draft: true, expected: false });
  await check({ threads: ['idle'], draftDuringProbe: true, expected: false });
  await check({ threads: ['idle', 'idle'], activityDuringProbe: true, expected: false });
  await check({ host: 'remote', expected: false });
})().catch(error => { console.error(error); process.exitCode = 1; });
`
	command := exec.Command(node, "-e", program)
	command.Stdin = strings.NewReader(string(script))
	if result, err := command.CombinedOutput(); err != nil {
		t.Fatalf("native Desktop upgrade fixture: %v\n%s", err, result)
	}
}
