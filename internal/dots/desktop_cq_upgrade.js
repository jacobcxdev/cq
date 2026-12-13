(async () => {
  const bridge = window.electronBridge;
  if (!bridge) return false;
  const host = bridge.getSharedObjectSnapshotValue?.('host_config')?.id ?? 'local';
  if (host !== 'local') return false;

  const hasDraft = () => [...document.querySelectorAll('[contenteditable="true"], textarea, input[type="file"]')]
    .some(field => (field.value ?? field.textContent ?? '').trim() || field.files?.length);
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
      if (statuses.has(id)) {
        if (statuses.get(id) !== 'idle') return false;
      } else {
        const result = await read('thread/read', { threadId: id, includeTurns: false });
        if (result?.thread?.id !== id || result.thread.status?.type !== 'idle') return false;
      }
    }
    const after = await loadedIDs();
    return after?.size === before.size && [...before].every(id => after.has(id)) &&
      !workChanged && !hasDraft() && Date.now() < deadline;
  } finally {
    window.removeEventListener('message', observeWork);
  }
})()
