(async () => {
  const bridge = window.electronBridge;
  if (typeof bridge?.sendMessageFromView !== 'function') return false;
  const host = bridge.getSharedObjectSnapshotValue?.('host_config')?.id ?? 'local';
  if (host !== 'local') return false;

  const hasDraft = () => [...document.querySelectorAll('[contenteditable="true"], textarea, input[type="file"]')]
    .some(field => (field.value ?? field.textContent ?? '').trim() || field.files?.length);
  if (hasDraft()) return false;

  async function read(method, params) {
    const id = 'cq-upgrade-' + crypto.randomUUID();
    let listener, timeout;
    try {
      return await new Promise(resolve => {
        timeout = setTimeout(() => resolve(null), 4000);
        listener = ({ data }) => {
          if (data?.type !== 'mcp-response' || (data.hostId && data.hostId !== host) || data.message?.id !== id) return;
          resolve(data.message.error ? null : data.message.result);
        };
        window.addEventListener('message', listener);
        Promise.resolve(bridge.sendMessageFromView({
          type: 'mcp-request', hostId: host, request: { id, method, params }
        })).catch(() => resolve(null));
      });
    } catch {
      return null;
    } finally {
      clearTimeout(timeout);
      if (listener) window.removeEventListener('message', listener);
    }
  }

  const loadedIDs = async () => {
    const loaded = await read('thread/loaded/list', { limit: 32 });
    if (!Array.isArray(loaded?.data) || loaded.nextCursor || loaded.data.length > 32 ||
        loaded.data.some(id => typeof id !== 'string' || !id)) return null;
    return new Set(loaded.data);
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
    // One list response supplies the status of all loaded chats together.
    const snapshot = await read('thread/list', { limit: 100 });
    if (!Array.isArray(snapshot?.data) || snapshot.data.some(row => row?.status?.type === 'active')) return false;
    const statuses = new Map(snapshot.data.map(row => [row?.id, row?.status?.type]));
    const after = await loadedIDs();
    return after?.size === before.size && [...before].every(id => after.has(id) && statuses.get(id) === 'idle') &&
      !workChanged && !hasDraft();
  } finally {
    window.removeEventListener('message', observeWork);
  }
})()
