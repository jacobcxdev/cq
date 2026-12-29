async (load, target) => {
    const recover = async (chat, current) => {
        const {hostId, threadId} = chat;
        let connection, manager, refreshing = false;
        try {
            connection = await (await load()).appServerManagers.open(hostId);
            manager = connection?.manager;
            if (connection?.status !== 'ready') return chat.automatic ? 'disconnected' : 'unverified';
            if (await manager.getHostId() !== hostId) return 'unverified';
            const first = await manager.getConversation(threadId);
            if (!first || first.id !== threadId || first.hostId !== hostId) return 'unverified';
            if (!first.unconfirmedTurnSubmissions?.length) return 'clear';
            const [prior] = first.unconfirmedTurnSubmissions;
            const lost = item => item?.terminal === true && item.stage === 'outcome-unknown' &&
                item.diagnostics?.reason === 'connection-lost' && item.diagnostics?.hostKind === 'remote' &&
                item.diagnostics?.phase === 'response' && item.serverQueuedMessageId == null &&
                ['turn/start','turn/steer'].includes(item.method) && !!item.requestId && !!item.clientUserMessageId;
            if (first.unconfirmedTurnSubmissions.length !== 1 || !lost(prior) ||
                first.ephemeral !== false || first.parentThreadId != null) return 'unverified';
            // Bind all later attempts to this failure, even if a new send
            // fails before the current turn finishes.
            const same = item => lost(item) && item.method === chat.method &&
                item.requestId === chat.requestId && item.clientUserMessageId === chat.clientUserMessageId;
            if (!chat.requestId) {
                chat.method = prior.method;
                chat.requestId = prior.requestId;
                chat.clientUserMessageId = prior.clientUserMessageId;
                if (chat.automatic) save();
            }
            if (!same(prior)) return 'unverified';
            const unread = first.hasUnreadTurn;
            const idle = state => state?.id === threadId && state.hostId === hostId && state.ephemeral === false &&
                state.parentThreadId == null && state.threadGoal?.status !== 'active' &&
                state.threadRuntimeStatus?.type === 'idle' && typeof unread === 'boolean' && state.hasUnreadTurn === unread &&
                state.requests?.length === 0 && state.unconfirmedTurnSubmissions?.length === 1 &&
                same(state.unconfirmedTurnSubmissions[0]);
            if (!idle(first)) return 'busy';

            // A terminal unknown delivery is absent from the normal pending count.
            // Check the native queue and saved thread independently of the cache.
            const [work, queue, result] = await Promise.all([
                manager.getWorkInProgress(),
                manager.sendRequest('thread/queue/list', {threadId, limit: 1}, {timeoutMs: 5000}),
                manager.sendRequest('thread/read', {threadId, includeTurns: false}, {timeoutMs: 5000})
            ]);
            const remote = result?.thread;
            if (!Array.isArray(work) || work.some(x => x.conversationId == null || x.conversationId === threadId) ||
                !Array.isArray(queue?.data) || queue.data.length || queue.nextCursor != null ||
                remote?.id !== threadId || !remote.path || remote.ephemeral !== false || remote.status?.type !== 'idle') return 'busy';

            // A subscribed idle chat stays hot. Check the same execution state
            // Desktop uses to decide whether eviction would interrupt a turn.
            const navigation = await manager.getNavigationRuntimeState(threadId);
            if (!['hot', 'cold'].includes(navigation) ||
                await manager.isConversationSuppressedAfterArchive(threadId) !== false ||
                !idle(await manager.getConversation(threadId)) ||
                (await manager.getThreadExecutionState(threadId))?.inProgress !== false ||
                !current()) return 'busy';
            refreshing = true;
            await manager.discardConversationFromCache(threadId);
            if (!await manager.ensureConversationFirstPage(threadId)) return 'reload-failed';
            const after = await manager.getConversation(threadId);
            if (after?.id !== threadId || after.hostId !== hostId || after.ephemeral !== false ||
                after.unconfirmedTurnSubmissions?.length) return 'reload-failed';
            // An unread reply can finish while the sender is disconnected.
            // Refreshing delivery state must not mark the reply as read.
            if (unread && after.hasUnreadTurn === false) await manager.markConversationAsUnread(threadId);
            return 'refreshed';
        } catch {
            // A host can disappear while opening the manager or checking the
            // queue. Retry the checks only, never a mutation or the message.
            if (refreshing) return 'reload-failed';
            return chat.automatic ? 'disconnected' : 'unverified';
        } finally {
            manager?.[Symbol.dispose]?.();
            connection?.cloudThreadDeletion?.[Symbol.dispose]?.();
        }
    };

    const refresh = (chat, current) => navigator.locks.request('cq.submission.' + chat.hostId + '/' + chat.threadId,
        {ifAvailable: true}, lock => lock ? recover(chat, current) : 'busy').catch(() => 'unverified');
    if (target && !target.automatic) return refresh(target, () => true);

    // The host survives a renderer reload. Keep the matching IDs for this
    // window's lifetime so a background failure needs no second toast.
    const storageKey = 'cq.remote-submission.watch.v2';
    const slot = Symbol.for(storageKey);
    const watches = window[slot] ?? new Map();
    const save = () => {
        try {
            if (watches.size) sessionStorage.setItem(storageKey, JSON.stringify([...watches.values()]));
            else sessionStorage.removeItem(storageKey);
        } catch {} // Storage unavailable. Continue watching in memory.
    };
    const valid = (hostId, threadId) => typeof hostId === 'string' && typeof threadId === 'string' &&
        /^remote-control:env_[\w-]{1,128}$/.test(hostId) && /^[\da-f]{8}(?:-[\da-f]{4}){3}-[\da-f]{12}$/.test(threadId);
    // Only watch affected chats. Never keep the native pipe or a navigation
    // lock open while waiting for the host to reconnect or work to finish.
    const watch = chat => {
        if (!globalThis.navigator?.locks?.request) return;
        const id = chat.hostId + '/' + chat.threadId;
        if (watches.has(id)) return;
        watches.set(id, chat);
        save();
        let delay = 500;
        const poll = async () => {
            const result = await refresh(chat, () => true);
            if (result === 'busy' || result === 'disconnected') {
                setTimeout(poll, delay);
                delay = Math.min(delay * 2, 15000);
            } else {
                watches.delete(id);
                save();
            }
        };
        void poll();
    };
    if (!window[slot]) {
        window[slot] = watches;
        let saved;
        try { saved = JSON.parse(sessionStorage.getItem(storageKey)); } catch {}
        if (Array.isArray(saved)) for (const row of saved) {
            if (!valid(row?.hostId, row?.threadId)) continue;
            const {hostId, threadId, method, requestId, clientUserMessageId} = row;
            watch({hostId, threadId, method, requestId, clientUserMessageId, automatic:true});
        }
    }
    if (target) return watch(target);

    // Desktop stores its pending submission in the host, outside this window.
    // Observe only error notifications. Never act on a quoted chat message.
    const key = Symbol.for('cq.remote-submission.v1');
    if (window[key]) return;
    const selection = () => {
        const editors = [...document.querySelectorAll('[data-codex-composer]')].filter(el => el.getClientRects().length);
        if (editors.length !== 1) return;
        let node = editors[0], prop;
        while (node && !(prop = Object.keys(node).find(k => k.startsWith('__reactFiber$')))) node = node.parentElement;
        let found;
        for (let f = node?.[prop], i = 0; f && i < 160; f = f.return, i++) {
            const {hostId, conversationId: threadId} = f.memoizedProps ?? {};
            if (typeof threadId !== 'string' || typeof hostId !== 'string') continue;
            if (!valid(hostId, threadId)) return;
            if (found && (found.threadId !== threadId || found.hostId !== hostId)) return;
            found = {hostId, threadId};
        }
        return found;
    };
    let panel;
    function offer(chat) {
        const current = () => {
            const active = selection();
            return active?.threadId === chat.threadId && active.hostId === chat.hostId;
        };
        const box = document.createElement('div');
        box.setAttribute('role', 'status');
        box.style.cssText = 'position:fixed;bottom:24px;right:24px;max-width:min(340px,85vw);padding:16px;border-radius:16px;background:Canvas;color:CanvasText;border:1px solid color-mix(in srgb,CanvasText 20%,transparent);box-shadow:0 4px 24px #0002;z-index:2147483646;font:14px/1.45 system-ui';
        const label = document.createElement('div');
        label.textContent = 'Delivery is uncertain. CQ will refresh this saved chat when idle. Check the last message before trying again. Nothing will be resent.';
        const refreshButton = document.createElement('button'), close = document.createElement('button');
        refreshButton.textContent = 'Refresh chat';
        close.textContent = 'Dismiss';
        for (const b of [refreshButton, close]) {
            b.type = 'button';
            b.style.cssText = 'margin:12px 12px 0 0;padding:5px 12px;border-radius:14px;border:1px solid;cursor:pointer';
        }
        close.onclick = () => box.remove();
        refreshButton.onclick = async event => {
            if (!event.isTrusted || refreshButton.disabled) return;
            if (!current()) return box.remove();
            refreshButton.disabled = true;
            const result = await refresh(chat, () => box.isConnected && current());
            if (result === 'busy') {
                label.textContent = 'Wait for active and queued work to finish, then refresh this chat.';
                refreshButton.disabled = false;
            } else {
                refreshButton.remove();
                label.textContent = result === 'refreshed' || result === 'clear'
                    ? 'Check the latest messages. Nothing was resent.'
                    : 'Couldn’t confirm recovery. Reopen this chat and check the latest messages.';
            }
        };
        box.append(label, refreshButton, close);
        panel?.remove();
        document.body.append(box);
        panel = box;
        setTimeout(() => box.remove(), 60000);
    }
    const editForm = 'form.user-message-edit';
    const retries = new Map();
    function allowRetry(form) {
        if (!form?.isConnected || retries.has(form)) return;
        const button = form.querySelector('button[type="submit"]');
        if (!button) return;
        const prop = Object.keys(button).find(k => k.startsWith('__reactFiber$'));
        let controls, editor, bubble, owner;
        for (let f = button[prop]; f; f = f.return) {
            const p = f.memoizedProps;
            if (typeof p?.submit === 'function' && 'submitDisabled' in p) controls = p;
            if (p?.sentEdit) editor = p;
            if (typeof p?.onEditMessage === 'function' && p.threadId) bubble = p;
            if (p?.mcpTurn) { owner = f; break; }
        }
        if (!owner || !bubble || !controls || controls.pending || controls.cancelDisabled || controls.viewOnly ||
            typeof editor?.onDraftChange !== 'function' || typeof editor.onSubmit !== 'function') return;
        const {hostId, threadId, turnId} = bubble;
        const {sentEdit, initialDraft} = editor;
        const session = initialDraft?.session;
        const latest = initialDraft?.historyAtOpen?.latestTurnId;
        if (!hostId || !turnId || !latest || sentEdit.hostId !== hostId || sentEdit.threadId !== threadId ||
            typeof session?.id !== 'string' || !session.id) return;
        // React can keep the original DOM fibre after committing its alternate.
        // Recheck the live turn on both render and submit, even before a DOM mutation.
        const eligible = () => {
            let root = owner;
            while (root.return) root = root.return;
            const current = root.alternate && root.stateNode?.current === root.alternate ? owner.alternate : owner;
            const p = current?.memoizedProps;
            return form.isConnected && p?.isMostRecentTurn === (turnId === latest) && !p.isReadOnly &&
                p.hostId === hostId && p.conversationId === threadId && p.turnId === turnId &&
                p.mcpTurn?.turnId === turnId && p.mcpTurn.status === 'failed';
        };
        const original = Object.getOwnPropertyDescriptor(sentEdit, 'originalMessage');
        if (!eligible() || !original?.configurable || typeof original.value !== 'string') return;
        // Only the unchanged-text predicate reads this baseline. Compare with
        // the unique edit session ID and refresh the same draft. Desktop still
        // owns validation, history confirmation, serialisation, and submission.
        const draft = session.content?.get?.();
        if (draft?.historyAtOpen?.latestTurnId !== latest) return;
        const restore = () => Object.defineProperty(sentEdit, 'originalMessage', original);
        Object.defineProperty(sentEdit, 'originalMessage', {get:() => eligible() ? session.id : original.value});
        try {
            editor.onDraftChange({...draft});
            retries.set(form, restore);
        } catch { restore(); }
    }

    const alerts = '[role="alert"],[role="status"],[data-sonner-toast],[aria-live="assertive"]';
    const observer = new MutationObserver(records => {
        for (const [form, restore] of retries) {
            if (form.isConnected) continue;
            restore();
            retries.delete(form);
        }
        for (const record of records) {
            for (const node of record.addedNodes) {
                const el = node.nodeType === 1 ? node : node.parentElement;
                if (!el || el === panel || panel?.contains(el)) continue;
                if (node.nodeType === 1) allowRetry(el.closest(editForm) ?? el.querySelector(editForm));
                const toast = el.closest(alerts) ?? el.querySelector(alerts);
                if (!toast?.textContent.includes('An earlier turn submission is not yet confirmed')) continue;
                const chat = selection();
                if (chat) {
                    offer(chat);
                    watch({...chat, automatic:true});
                }
                return;
            }
        }
    });
    observer.observe(document.documentElement, {childList:true, subtree:true});
    window[key] = observer;
    document.querySelectorAll(editForm).forEach(allowRetry);
}
