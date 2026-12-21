package codexdesktop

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

async function check({ transport = 'legacy', draft = false, fields = [], draftDuringProbe = false, activityDuringProbe = false, threads = [], latest, live, cursor = null, pageSize = 32, listed = threads.length, after, wrongID = false, failedRead = false, probeFailed = false, host = 'local', expected }) {
  const listeners = new Set();
  let checked = false;
  const window = {
    addEventListener: (_, listener) => listeners.add(listener),
    removeEventListener: (_, listener) => listeners.delete(listener),
    electronBridge: {
      getSharedObjectSnapshotValue: () => ({ id: host }),
      sendMessageFromView: async ({ type, request }) => {
        assert.equal(type, 'mcp-request');
        let result;
        if (request.method === 'thread/loaded/list') {
          const ids = checked && after ? after : threads.map((_, i) => String(i));
          const start = Number(request.params.cursor ?? 0);
          const end = start + Math.min(request.params.limit, pageSize);
          result = { data: ids.slice(start, end), nextCursor: cursor ?? (end < ids.length ? String(end) : null) };
        }
        if (request.method === 'thread/read') {
          const id = request.params.threadId;
          assert.equal(request.params.includeTurns, false);
          result = failedRead ? null : { thread: { id: wrongID ? 'unexpected' : id, status: { type: live ?? threads[id] } } };
        }
        if (request.method === 'thread/turns/list') {
          assert.equal(request.params.threadId, '0');
          assert.equal(request.params.limit, 1);
          assert.equal(request.params.itemsView, 'notLoaded');
          assert.equal(request.params.sortDirection, 'desc');
          result = { data: latest ? [latest] : [] };
        }
        if (request.method === 'thread/list') {
          checked = true;
          result = { data: threads.slice(0, listed).map((status, i) => ({ id: String(i), status: { type: status } })) };
          if (draftDuringProbe) draft = true;
          if (activityDuringProbe) {
            for (const listener of listeners) listener({ data: { type: 'mcp-notification', hostId: 'local', method: 'turn/started' } });
          }
        }
        const response = probeFailed ? { id: request.id, error: {} } : { id: request.id, result };
        for (const listener of listeners) listener({ data: { type: 'mcp-response', message: response } });
      }
    }
  };
  const document = { querySelectorAll: () => draft ? [{ textContent: 'unsent' }] : fields };
  const send = window.electronBridge.sendMessageFromView;
  const service = { request: request => send({type:'mcp-request', ...request}) };
  const runtime = () => ({ appServices: { appServer: transport === 'missing' ? null : service } });
  runtime.m = { current: 'appServices: setAppServices:' };
  if (transport === 'ambiguous') runtime.m.other = runtime.m.current;
  if (transport !== 'legacy') delete window.electronBridge.sendMessageFromView;
  const script = transport === 'legacy' ? source : source.replace('const runtime = null;', 'const runtime = testRuntime;');
  const value = await vm.runInNewContext(script, {
    testRuntime: runtime,
    window, document, crypto: require('node:crypto').webcrypto, setTimeout, clearTimeout,
  });
  assert.equal(value, expected);
  assert.equal(listeners.size, 0);
}
(async () => {
  await check({ transport: 'service', threads: ['idle'], expected: true });
  await check({ transport: 'service', threads: ['active'], expected: false });
  await check({ transport: 'missing', expected: false });
  await check({ transport: 'ambiguous', expected: false });
  await check({ threads: ['idle'], expected: true });
  await check({ threads: ['idle', 'active'], expected: false });
  await check({ threads: ['notLoaded'], expected: false });
  const failed = { id: 'ended', status: 'failed', completedAt: 100 };
  const failedThread = { threads: ['systemError'], latest: failed };
  await check({ ...failedThread, expected: true });
  await check({ ...failedThread, listed: 0, expected: true });
  await check({ ...failedThread, live: 'active', expected: false });
  await check({ ...failedThread, wrongID: true, expected: false });
  await check({ ...failedThread, failedRead: true, expected: false });
  await check({ ...failedThread, activityDuringProbe: true, expected: false });
  await check({ ...failedThread, draftDuringProbe: true, expected: false });
  for (const latest of [null, { ...failed, status: 'inProgress' }, { ...failed, id: '' },
      { ...failed, completedAt: null }, { ...failed, completedAt: '100' }, { ...failed, completedAt: -1 }, { ...failed, completedAt: Date.now() }]) {
    await check({ ...failedThread, latest, expected: false });
  }
  await check({ cursor: 'more', expected: false });
  await check({ threads: Array(34).fill('idle'), expected: true });
  await check({ threads: [...Array(32).fill('idle'), 'active'], expected: false });
  await check({ threads: ['idle', 'idle'], listed: 1, expected: true });
  await check({ threads: ['idle', 'active'], listed: 1, expected: false });
  await check({ threads: ['idle'], listed: 0, wrongID: true, expected: false });
  await check({ threads: ['idle'], listed: 0, failedRead: true, expected: false });
  await check({ threads: ['idle', 'idle'], pageSize: 1, after: ['0', 'different'], expected: false });
  await check({ threads: ['idle', 'idle'], pageSize: 1, after: ['0', '0'], expected: false });
  await check({ probeFailed: true, expected: false });
  await check({ draft: true, expected: false });
  // Desktop renders a generated suggestion inside the otherwise empty editor.
  const widget = { matches: selector => selector.includes('.ProseMirror-widget[contenteditable="false"][aria-hidden="true"]') };
  const paragraph = { matches: selector => selector === 'p[data-empty-paragraph]', childNodes: [widget] };
  const composer = {
    matches: selector => selector === '.ProseMirror[data-codex-composer]',
    childNodes: [paragraph], textContent: 'Suggested next question',
    pmViewDesc: { node: { textContent: '', content: { size: 2 } } },
  };
  await check({ fields: [composer], threads: ['idle'], expected: true });
  await check({ fields: [composer], threads: ['active'], expected: false });
  await check({ fields: [composer], draftDuringProbe: true, expected: false });
  await check({ fields: [composer, { value: 'typed' }], expected: false });
  await check({ fields: [composer, { files: [{}] }], expected: false });
  await check({ fields: [{ ...composer, pmViewDesc: undefined }], expected: false });
  await check({ fields: [{ ...composer, pmViewDesc: { node: { textContent: 'typed', content: { size: 7 } } } }], expected: false });
  for (const extra of [{ textContent: 'pending input' }, { matches: () => false }]) {
    const mixed = { ...paragraph, childNodes: [widget, extra] };
    await check({ fields: [{ ...composer, childNodes: [mixed] }], expected: false });
  }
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
