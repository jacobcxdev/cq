(() => {
    const key = Symbol.for("cq.model-picker.headings");
    const listSelector = "[data-model-picker-list]";
    const heading = "data-cq-model-heading";
    const normalise = s => s.trim().toLowerCase().replace(/[-\s]+/g, " ");
    const names = new Map();
    function register(name, provider) {
        names.set(name, names.has(name) && names.get(name) !== provider ? null : provider);
    }
    for (const [label, provider] of MODEL_LABELS ?? []) {
        const name = normalise(label);
        register(name, provider);
        if (provider === "OpenAI" && /^gpt [0-9]/.test(name)) register(name.slice(4), provider);
    }

    function family(name) {
        if (/^gpt [0-9]/.test(name)) return "OpenAI";
        if (/^gemini /.test(name)) return "Google";
        if (/^glm [0-9]/.test(name)) return "Z.ai";
        if (/^grok [0-9]/.test(name)) return "xAI";
    }

    // Desktop keys the menu item by the same model ID it passes to Codex.
    // Resolve that ID before the label, including on the first render when
    // Antigravity offers a name without a Gemini prefix.
    function provider(row, list) {
        const prop = Object.keys(row).find(k => k.startsWith("__reactFiber$"));
        let keyedFamily;
        for (let f = prop && row[prop]; f && f.stateNode !== list; f = f.return) {
            if (typeof f.key !== "string") continue;
            if (f.key.startsWith("cq-agy-")) return "Google";
            const id = normalise(f.key);
            if (names.has(id)) return names.get(id);
            keyedFamily ??= family(id);
        }
        const name = normalise(row.textContent);
        if (names.has(name)) return names.get(name);
        // Desktop can render a separate badge after the model name.
        const text = document.createTreeWalker(row, NodeFilter.SHOW_TEXT).nextNode();
        const label = normalise(text?.data ?? "");
        if (names.has(label)) return names.get(label);
        if (name.endsWith(" (opencode go)") || label.endsWith(" (opencode go)")) return "OpenCode Go";
        return keyedFamily ?? family(name);
    }

    function decorate(list) {
        // Desktop can mount the whole menu under an aria-hidden container.
        // Only filter rows the picker itself has hidden.
        const rows = list.querySelector('[role="group"]') ? [] : [...list.querySelectorAll('[role="menuitemradio"]')]
            .filter(row => !row.matches('[hidden],[aria-hidden="true"]'));
        const groups = new Map();
        let last;
        for (const row of rows) {
            const label = provider(row, list);
            // The optional native Default row can precede the first model.
            if (label === last) continue;
            // Leave unfamiliar layouts and interleaved lists alone.
            if (!label || groups.has(label)) {
                groups.clear();
                break;
            }
            groups.set(label, row);
            last = label;
        }
        if (groups.size < 2) groups.clear();
        for (const node of list.querySelectorAll('[' + heading + ']')) {
            if (groups.get(node.textContent) !== node.nextElementSibling) node.remove();
        }
        for (const [label, row] of groups) {
            if (row.previousElementSibling?.hasAttribute(heading)) continue;
            const title = document.createElement("div");
            title.setAttribute(heading, "");
            title.setAttribute("aria-hidden", "true");
            title.style.cssText = "display:flex;align-items:center;gap:9px;padding:7px 12px 3px;font-size:12px;font-weight:500;line-height:16px;opacity:.68;pointer-events:none;user-select:none";
            title.textContent = label;
            const line = document.createElement("span");
            line.style.cssText = "flex:1;height:1px;background:currentColor;opacity:.25";
            title.append(line);
            row.before(title);
        }
    }

    const signature = JSON.stringify([...names]);
    if (globalThis[key]?.signature === signature) return;
    globalThis[key]?.disconnect();
    // Only observe labels and visibility inside a mounted picker.
    const active = new Map();
    function watch(list) {
        if (active.has(list) || !list.isConnected) return;
        const observer = new MutationObserver(() => decorate(list));
        active.set(list, observer);
        observer.observe(list, {subtree:true, childList:true, characterData:true,
            attributes:true, attributeFilter:["hidden","aria-hidden","role"]});
        decorate(list);
    }
    const menus = new MutationObserver(records => {
        for (const [list, observer] of active) {
            if (!list.isConnected || !list.matches(listSelector)) {
                observer.disconnect();
                active.delete(list);
                list.querySelectorAll("[" + heading + "]").forEach(node => node.remove());
            }
        }
        for (const change of records) {
            if (change.type === "attributes" && change.target.matches(listSelector)) watch(change.target);
            for (const node of change.addedNodes) {
                if (node.nodeType !== 1 || node.hasAttribute(heading)) continue;
                if (node.matches(listSelector)) watch(node);
                else node.querySelectorAll(listSelector).forEach(watch);
            }
        }
    });
    // A new renderer can be attached before the body exists.
    menus.observe(document, {subtree:true, childList:true, attributeFilter:["data-model-picker-list"]});
    globalThis[key] = {signature, disconnect() {
        menus.disconnect();
        for (const observer of active.values()) observer.disconnect();
    }};
    document.querySelectorAll(listSelector).forEach(watch);
})()
