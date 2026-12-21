(async () => {
  const bridge = window.electronBridge;
  if (!bridge) return false;
  const host = bridge.getSharedObjectSnapshotValue?.('host_config')?.id ?? 'local';
  if (host !== 'local') return false;

  // A generated suggestion is a decoration inside an empty paragraph.
  // Check both editor state and live DOM so pending input still blocks a restart.
  const suggestionOnly = field => {
    const doc = field.pmViewDesc?.node;
    if (!field.matches?.('.ProseMirror[data-codex-composer]') ||
        doc?.textContent !== '' || doc.content?.size !== 2 || field.childNodes.length !== 1) return false;
    const paragraph = field.childNodes[0];
    return paragraph.matches?.('p[data-empty-paragraph]') &&
      [...paragraph.childNodes].every(node => node.matches?.(
        'span.ProseMirror-widget[contenteditable="false"][aria-hidden="true"], img.ProseMirror-separator, br.ProseMirror-trailingBreak'
      ));
  };
  const hasDraft = () => [...document.querySelectorAll('[contenteditable="true"], textarea, input[type="file"]')]
    .some(field => field.files?.length || ((field.value ?? field.textContent ?? '').trim() && !suggestionOnly(field)));
  if (hasDraft()) return false;

  // Recent builds route app-server RPCs through the desktop service.
  // Resolve only the registered app services module, independent of its chunk ID.
  const runtime = null;
  let service;
  if (runtime) {
    const matches = Object.keys(runtime.m).filter(key => {
      const factory = String(runtime.m[key]);
      return factory.includes('appServices:') && factory.includes('setAppServices:');
    });
    if (matches.length > 1) return false;
    if (matches.length) {
      service = runtime(matches[0]).appServices?.appServer;
      if (typeof service?.request !== 'function') return false;
    }
  }
  if (!service && typeof bridge.sendMessageFromView !== 'function') return false;
  const deadline = Date.now() + 8000;
  async function read(method, params) {
    const remaining = deadline - Date.now();
    if (remaining <= 0) return null;
    const id = 'cq-upgrade-' + crypto.randomUUID();
    let listener, timeout;
    try {
      return await new Promise(resolve => {
        timeout = setTimeout(() => resolve(null), Math.min(4000, remaining));
        listener = ({ data }) => {
          if (data?.type !== 'mcp-response' || (data.hostId && data.hostId !== host) || data.message?.id !== id) return;
          resolve(data.message.error ? null : data.message.result);
        };
        window.addEventListener('message', listener);
        const request = { hostId: host, request: { id, method, params } };
        if (!service) {
          Promise.resolve(bridge.sendMessageFromView({ type: 'mcp-request', ...request })).catch(() => resolve(null));
          return;
        }
        Promise.resolve(service.request({
          ...request, priority: 'background', source: 'thread', timeoutMs: remaining, expiresAtMs: deadline
        })).then(data => {
          if (data == null) return; // Asynchronous responses arrive via the window listener.
          try { listener({ data }); } finally { data[Symbol.dispose]?.(); }
        }).catch(() => resolve(null));
      });
    } catch {
      return null;
    } finally {
      clearTimeout(timeout);
      if (listener) window.removeEventListener('message', listener);
    }
  }

  const loadedIDs = async () => {
    const ids = new Set();
    let cursor;
    for (let page = 0; page < 8; page++) {
      const loaded = await read('thread/loaded/list', { limit: 100, cursor });
      if (!Array.isArray(loaded?.data) || loaded.data.length > 100) return null;
      for (const id of loaded.data) {
        if (typeof id !== 'string' || !id || ids.has(id)) return null;
        ids.add(id);
      }
      if (loaded.nextCursor == null) return ids;
      if (!loaded.data.length || typeof loaded.nextCursor !== 'string' ||
          !loaded.nextCursor || loaded.nextCursor === cursor) return null;
      cursor = loaded.nextCursor;
    }
    return null;
  };

  let workChanged = false;
  const observeWork = ({ data }) => {
    if (data?.type === 'mcp-notification' && (!data.hostId || data.hostId === host) &&
        ['turn/started', 'thread/started', 'thread/status/changed'].includes(data.method ?? data.message?.method)) workChanged = true;
  };
  window.addEventListener('message', observeWork);
  try {
    const before = await loadedIDs();
    if (!before) return false;
    const snapshot = await read('thread/list', { limit: 100 });
    if (!Array.isArray(snapshot?.data)) return false;
    const statuses = new Map();
    for (const row of snapshot.data) {
      if (!row?.id || statuses.has(row.id) || row.status?.type === 'active') return false;
      statuses.set(row.id, row.status?.type);
    }
    // Older and non-interactive threads may be loaded but missing from recent history.
    for (const id of before) {
      if (workChanged) return false;
      const listed = statuses.get(id);
      if (listed === 'idle') continue;
      if (statuses.has(id) && listed !== 'systemError') return false;
      const result = await read('thread/read', { threadId: id, includeTurns: false });
      if (result?.thread?.id !== id) return false;
      const status = result.thread.status?.type;
      if (!statuses.has(id) && status === 'idle') continue;
      // A failed turn can leave systemError set indefinitely. Require
      // positive evidence of termination without loading any messages.
      if (status !== 'systemError') return false;
      const latest = await read('thread/turns/list', {
        threadId: id, itemsView: 'notLoaded', deferImages: true, sortDirection: 'desc', limit: 1
      });
      const turn = latest?.data?.[0];
      if (!Array.isArray(latest?.data) || latest.data.length !== 1 ||
          typeof turn?.id !== 'string' || !turn.id || turn.status !== 'failed' ||
          !Number.isSafeInteger(turn.completedAt) || turn.completedAt <= 0 || turn.completedAt > Date.now() / 1000) return false;
    }
    const after = await loadedIDs();
    return after?.size === before.size && [...before].every(id => after.has(id)) &&
      !workChanged && !hasDraft() && Date.now() < deadline;
  } finally {
    window.removeEventListener('message', observeWork);
  }
})()
