(async () => {
  const bridge = window.electronBridge;
  if (typeof bridge?.sendMessageFromView !== 'function') return false;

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
          if (data?.type !== 'mcp-response' || data.message?.id !== id) return;
          resolve(data.message.error ? null : data.message.result);
        };
        window.addEventListener('message', listener);
        Promise.resolve(bridge.sendMessageFromView({
          type: 'mcp-request', hostId: 'local', request: { id, method, params }
        })).catch(() => resolve(null));
      });
    } catch {
      return null;
    } finally {
      clearTimeout(timeout);
      if (listener) window.removeEventListener('message', listener);
    }
  }

  const loaded = await read('thread/loaded/list', { limit: 32 });
  if (!Array.isArray(loaded?.data) || loaded.nextCursor || loaded.data.length > 32 ||
      loaded.data.some(id => typeof id !== 'string' || !id)) return false;
  const threads = await Promise.all(loaded.data.map(threadId =>
    read('thread/read', { threadId, includeTurns: false })));
  if (threads.some(value => value?.thread?.status?.type !== 'idle') || hasDraft()) return false;
  if (CQ_UPGRADE_QUIT) {
    setTimeout(() => {
      if (!hasDraft()) bridge.sendMessageFromView({ type: 'quit-app', relaunch: false });
    }, 500);
  }
  return true;
})()
