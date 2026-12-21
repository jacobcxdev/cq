package codexdesktop

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/chromedp/chromedp"
	"github.com/jacobcxdev/cq/internal/modelregistry"
	"github.com/jacobcxdev/cq/internal/platformcredits"
	"github.com/jacobcxdev/cq/internal/userdirs"
)

func TestPickerWindowNotifications(t *testing.T) {
	attached := map[string]bool{}
	for _, tc := range []struct {
		method, kind, url string
		attached, want    bool
	}{
		{"Target.targetCreated", "page", "about:blank", false, false},
		{"Target.targetInfoChanged", "page", "app://-/index.html", false, true},
		// Attaching and detaching to install headings must not reinstall them.
		{"Target.targetInfoChanged", "page", "app://-/index.html", true, false},
		{"Target.targetInfoChanged", "page", "app://-/index.html", false, false},
		{"Target.targetInfoChanged", "page", "app://-/index.html", false, true},
		{"Target.targetInfoChanged", "page", "https://foreign.invalid/", false, false},
		{"Target.targetCreated", "worker", "app://-/index.html", false, false},
		{"Target.targetCreated", "page", "app://-/index.html?restoreLastRoute=true", true, true},
		{"Target.targetDestroyed", "", "", false, false},
		{"Target.targetCreated", "page", "about:blank", false, false},
		{"Target.targetInfoChanged", "page", nativeChatWindow, false, true},
		{"Target.targetInfoChanged", "page", nativeChatWindow, true, false},
		{"Target.targetInfoChanged", "page", nativeChatWindow, false, false},
		{"Target.targetDestroyed", "", "", false, false},
	} {
		info := map[string]any{"targetId": "a", "type": tc.kind, "url": tc.url, "attached": tc.attached}
		event := map[string]any{"method": tc.method, "params": map[string]any{"targetId": "a", "targetInfo": info}}
		if got := pickerWindowChanged(attached, event); got != tc.want {
			t.Errorf("event %+v yielded %v", tc, got)
		}
	}
	if len(attached) != 0 {
		t.Error("retained closed windows")
	}
}

func TestNativePickerDuringSlowRelay(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	waiting := make(chan struct{})
	installed := make(chan string, 2)
	p, _ := testNativePipe(t, func(r map[string]any) map[string]any {
		if r["method"] == "Runtime.evaluate" {
			expression := r["params"].(map[string]any)["expression"].(string)
			if expression == "slowNetworkPromise()" {
				close(waiting)
				return nil
			}
			if strings.Contains(expression, "cq.model-picker.headings") {
				select {
				case installed <- r["sessionId"].(string):
				case <-ctx.Done():
				}
				return map[string]any{"id": r["id"], "result": map[string]any{"result": map[string]any{}}}
			}
		}
		return nativeFixtureReply(r)
	})
	// A relay awaiting network I/O has already sent its request. New windows
	// must be able to attach and install headings without waiting for it.
	done := make(chan error, 1)
	go func() {
		defer func() { _ = recover() }()
		_, err := p.call(ctx, "Runtime.evaluate", map[string]any{"expression": "slowNetworkPromise()"}, "a")
		done <- err
	}()
	select {
	case <-waiting:
	case <-ctx.Done():
		t.Fatal("relay did not start")
	}
	go p.watchNativeWindows(ctx, userdirs.Roots{}, &Settings{})
	for _, want := range []string{"a", "b"} {
		select {
		case id := <-installed:
			if id != want {
				t.Errorf("installed on %s, want %s", id, want)
			}
		case err := <-done:
			t.Fatalf("relay finished before the picker could install: %v", err)
		case <-ctx.Done():
			t.Fatal("picker blocked by a pending network promise")
		}
	}
	cancel()
	if err := <-done; err == nil {
		t.Fatal("a different response reached the pending relay")
	}
}

func TestNativePickerLeftPrimarySidebarToStartup(t *testing.T) {
	p, calls := testNativePipe(t, func(r map[string]any) map[string]any {
		if r["method"] == "Target.getTargets" {
			return map[string]any{"id": r["id"], "result": map[string]any{
				"targetInfos": []any{map[string]any{"type": "page", "url": "app://-/index.html", "targetId": "b"}},
			}}
		}
		return nativeFixtureReply(r)
	})
	if p.refreshWindows(t.Context(), "picker()", "sidebar()", map[string]bool{}) {
		t.Error("unexpected sidebar polling during initial launch")
	}
	var expressions []string
	for _, call := range calls() {
		if call["method"] == "Runtime.evaluate" {
			expressions = append(expressions, call["params"].(map[string]any)["expression"].(string))
		}
	}
	if strings.Join(expressions, ",") != "picker()" {
		t.Fatalf("startup evaluations %v", expressions)
	}
}

func TestNativePickerInstallsBeforeRelay(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	installed := make(chan string, 3)
	hub := make(chan string, 4)
	rendered, mounted := false, false
	p, _ := testNativePipe(t, func(r map[string]any) map[string]any {
		if r["method"] == "Runtime.evaluate" {
			params := r["params"].(map[string]any)
			if strings.Contains(params["expression"].(string), "cq.model-picker.headings") {
				select {
				case installed <- r["sessionId"].(string):
				case <-ctx.Done():
				}
				// The initial target notification can precede the page context.
				if r["sessionId"] == "b" && !rendered {
					rendered = true
					return map[string]any{"id": r["id"], "error": map[string]any{"message": "context unavailable"}}
				}
				return map[string]any{"id": r["id"], "result": map[string]any{"result": map[string]any{}}}
			} else if strings.Contains(params["expression"].(string), "cq.dot-hub.") {
				select {
				case hub <- r["sessionId"].(string):
				case <-ctx.Done():
				}
				// The new window has a target before its React sidebar mounts.
				ready := r["sessionId"] == "a" || mounted
				if r["sessionId"] == "b" {
					mounted = true
				}
				return map[string]any{"id": r["id"], "result": map[string]any{"result": map[string]any{"value": map[string]any{"installed": true, "hubEnabled": ready}}}}
			}
		}
		return nativeFixtureReply(r)
	})
	asset, bindings, err := resolveNativeRspack(rspackFixture())
	if err != nil {
		t.Fatal(err)
	}
	s := &Settings{
		IntegrationMode: "native", AppBuild: "29803", ASARSHA256: dotHubArchive29803,
		ModuleAsset: asset, NativeBindings: bindings, SystemAlias: "system", SystemAccountID: "local",
		Dots: map[string]Dot{"one": {ProfileID: "one", OwnerAlias: "system"}, "two": {ProfileID: "two", OwnerAlias: "other"}},
	}
	go p.watchNativeWindows(ctx, userdirs.Roots{}, s)
	for _, want := range []string{"a", "b", "b"} {
		select {
		case got := <-installed:
			if got != want {
				t.Fatalf("installed in %s, want %s", got, want)
			}
		case <-ctx.Done():
			t.Fatal("headings waited for relay")
		}
	}
	for _, want := range []string{"a", "b", "b"} {
		select {
		case got := <-hub:
			if got != want {
				t.Fatalf("sidebar refreshed in %s, want %s", got, want)
			}
		case <-ctx.Done():
			t.Fatal("sidebar waited for relay")
		}
	}
}

func TestNativePickerHeadings(t *testing.T) {
	executable := os.Getenv("CQ_BROWSER_TEST_EXEC")
	if executable == "" {
		for _, browser := range []string{"google-chrome", "chromium", "msedge", "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome"} {
			if path, err := exec.LookPath(browser); err == nil {
				executable = path
				break
			}
		}
	}
	if executable == "" {
		executable, _ = platformcredits.DefaultBrowser()
	}
	if executable == "" {
		t.Skip("set CQ_BROWSER_TEST_EXEC to run the Chromium picker regression")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	allocator, stop := chromedp.NewExecAllocator(ctx, chromedp.ExecPath(executable), chromedp.Headless, chromedp.NoFirstRun)
	defer stop()
	browser, closeBrowser := chromedp.NewContext(allocator)
	defer closeBrowser()
	script := modelPickerScript([]modelregistry.Entry{
		{ID: "gpt-6.3-astra", Provider: "codex", DisplayName: "GPT-6.3-Astra"},
		{ID: "gpt-6.2-sol", Provider: "codex", DisplayName: "GPT-6.2-Sol"},
		{ID: "glm-5.4", Provider: "zai", DisplayName: "GLM-5.4"},
		{ID: "ambiguous", Provider: "grok", DisplayName: "Same name"},
		{ID: "also-ambiguous", Provider: "opencode-go", DisplayName: "Same name"},
	})
	// Use the model list and radio item roles from the Desktop picker. A
	// different menu with the same visible names must remain untouched.
	const mount = `(() => {
		const list = document.createElement('div')
		list.id = 'models'
		for (const label of ['GPT-6.3 Astra', 'GPT-6.2 Sol', 'Gemini Neon', 'GLM-5.4']) {
			const item = document.createElement('button')
			item.role = 'menuitemradio'
			item.textContent = label
			list.append(item)
		}
		const other = list.cloneNode(true)
		other.id = 'unrelated'
		list.setAttribute('data-model-picker-list','true')
		// Desktop mounts its list inside an initially hidden menu.
		const menu = document.createElement('div')
		menu.setAttribute('aria-hidden','true')
		menu.append(list)
		document.body.append(menu,other)
		list.children[1].focus()
	})()`
	// The broker can see a new window before its body or catalogue exists.
	// Open the picker immediately and check the first frame without a refresh.
	if err := chromedp.Do(browser, chromedp.Navigate("about:blank"),
		chromedp.Evaluate[chromedp.Void](`document.body.remove()`),
		chromedp.Evaluate[chromedp.Void](modelPickerScript(nil)),
		chromedp.Evaluate[chromedp.Void](`document.documentElement.append(document.createElement('body'));`+mount)); err != nil {
		t.Fatal(err)
	}
	check := func(want ...string) {
		t.Helper()
		if got, err := chromedp.Run(browser, chromedp.Evaluate[[]string](`Array.from(document.querySelectorAll('[data-cq-model-heading]'), h => h.parentNode.id + '/' + h.textContent)`)); err != nil || !slices.Equal(got, want) {
			t.Fatalf("headings %v, want %v, error %v", got, want, err)
		}
	}
	check("models/OpenAI", "models/Google", "models/Z.ai")
	// The window can open with localised labels before the metadata refresh.
	// Resolve native row IDs even with an empty registry.
	if err := chromedp.Do(browser, chromedp.Evaluate[chromedp.Void](`document.querySelectorAll('#models button').forEach((b,i) => {
		b.__reactFiber$test = {return:{key:['gpt-6.3-astra','gpt-6.2-sol','cq-agy-gemini-neon','glm-5.4'][i]}}
		b.textContent = ['6.3 Astra','6.2 Sol','Neon','5.4'][i]
	})`)); err != nil {
		t.Fatal(err)
	}
	check("models/OpenAI", "models/Google", "models/Z.ai")
	if err := chromedp.Do(browser, chromedp.Evaluate[chromedp.Void](`document.querySelectorAll('#models button').forEach((b,i) => {
		delete b.__reactFiber$test
		b.textContent = document.querySelectorAll('#unrelated button')[i].textContent
	})`)); err != nil {
		t.Fatal(err)
	}
	if err := chromedp.Do(browser, chromedp.Evaluate[chromedp.Void](`document.querySelector('#models').parentElement.removeAttribute('aria-hidden')`), chromedp.KeyEvent("\t")); err != nil {
		t.Fatal(err)
	}
	if selected, err := chromedp.Run(browser, chromedp.Evaluate[string]("document.activeElement.textContent")); err != nil || selected != "Gemini Neon" {
		t.Fatalf("tab crossed heading to %q: %v", selected, err)
	}
	updateList := func(update string) {
		t.Helper()
		if err := chromedp.Do(browser, chromedp.Evaluate[chromedp.Void](update)); err != nil {
			t.Fatal(err)
		}
	}
	updateList(`document.querySelector('#models').append(...['Grok 4.7', 'GLM-5.4 (OpenCode Go)'].map(textContent => Object.assign(document.createElement('button'), {role:'menuitemradio', textContent})))`)
	check("models/OpenAI", "models/Google", "models/Z.ai", "models/xAI", "models/OpenCode Go")
	updateList(`document.querySelectorAll('#models button:nth-last-of-type(-n+2)').forEach(b => b.remove())`)
	// A registry refresh replaces the initial observer without duplicating rows.
	updateList(script)
	updateList(script)
	check("models/OpenAI", "models/Google", "models/Z.ai")
	updateList(`document.querySelectorAll('#models button').forEach((b,i) => b.hidden = i > 1)`)
	check()
	updateList(`document.querySelectorAll('#models button').forEach(b => b.hidden = false)`)
	check("models/OpenAI", "models/Google", "models/Z.ai")
	updateList(`document.querySelector('#models button').textContent='Same name'`)
	check()
	updateList(`document.querySelector('#models button').innerHTML='<span>GPT-6.3 Astra</span><span>New</span>'`)
	check("models/OpenAI", "models/Google", "models/Z.ai")
	// Some Desktop accounts see model names without the GPT- prefix.
	updateList(`document.querySelectorAll('#models button').forEach(b => b.textContent = b.textContent.replace(/^GPT-/, '').replace(/New$/, ''))`)
	check("models/OpenAI", "models/Google", "models/Z.ai")
	// The optional native Default item has no model ID.
	updateList(`document.querySelector('#models').prepend(Object.assign(document.createElement('button'), {role:'menuitemradio', textContent:'Default'}))`)
	check("models/OpenAI", "models/Google", "models/Z.ai")
	updateList(`document.querySelector('#models button').remove()`)
	// The Windows picker keys rows by model ID. Antigravity also lists
	// models whose public label does not start with Gemini.
	updateList(`for (const [id, label] of [['cq-agy-gemini-pro-orchestrator','Orchestrator (Carbon)'], ['cq-agy-claude-sonnet','Claude Sonnet'], ['cq-agy-new','New label']]) {
		const row = Object.assign(document.createElement('button'), {role:'menuitemradio', textContent:label})
		row.__reactFiber$fixture = {return:{key:id}}
		document.querySelector('#models button:last-of-type').before(row)
	}`)
	check("models/OpenAI", "models/Google", "models/Z.ai")
	// The list marker can arrive after the rows are mounted.
	updateList(`document.querySelector('#unrelated').setAttribute('data-model-picker-list','true')`)
	check("models/OpenAI", "models/Google", "models/Z.ai", "unrelated/OpenAI", "unrelated/Google", "unrelated/Z.ai")
	updateList(`document.querySelector('#unrelated').removeAttribute('data-model-picker-list')`)
	check("models/OpenAI", "models/Google", "models/Z.ai")
	// Flat rows only. Leave sections supplied by Desktop itself alone.
	updateList(`document.querySelector('#models').append(Object.assign(document.createElement('div'), {role:'group'}))`)
	check()
	updateList(`document.querySelector('#models [role=group]').remove()`)
	check("models/OpenAI", "models/Google", "models/Z.ai")
	updateList(`document.querySelector('#models').append(document.querySelector('#models button'))`)
	check()
	// A new primary or secondary window can have an ACP catalogue but no
	// React keys on the rendered items. Reproduce the Windows label order.
	roots := userdirs.Roots{State: t.TempDir(), Cache: t.TempDir()}
	privateWindowsDotsTestAnchor(t, roots.State)
	records := []map[string]string{
		{"slug": "cq-agy-orch-neon", "display_name": "Orchestrator (Neon)"},
		{"slug": "cq-agy-orch-carbon", "display_name": "Orchestrator (Carbon)"},
		{"slug": "cq-agy-claude-opus", "display_name": "Claude Opus 5.5", "base_instructions": "private-template"},
		{"slug": "cq-agy-claude-sonnet", "display_name": "Claude Sonnet 5.5"},
		{"slug": "child-only", "display_name": "Unrelated child"},
	}
	if err := SaveJSON(filepath.Join(roots.State, "gemini-acp", "models.json"), map[string]any{"models": records}); err != nil {
		t.Fatal(err)
	}
	early := modelPickerScript(pickerWindowEntries(roots))
	if strings.Contains(early, "private-template") || strings.Contains(early, "Unrelated child") {
		t.Fatal("renderer received non-picker data")
	}
	for _, window := range []string{"primary", "secondary"} {
		if err := chromedp.Do(browser, chromedp.Navigate("about:blank"), chromedp.Evaluate[chromedp.Void](early)); err != nil {
			t.Fatal(err)
		}
		updateList(`(() => {
			const list = Object.assign(document.createElement("div"), {id:` + nativeJSON(window) + `})
			list.setAttribute("data-model-picker-list", "true")
			for (const textContent of ["GPT-5.6 Luna","Gemini Neon","Gemini Carbon","Gemini Helium","Gemini Hydrogen",
				"Orchestrator (Neon)","Orchestrator (Carbon)","Claude Opus 5.5","Claude Sonnet 5.5",
				"GLM-5.4","GLM-5.3","GLM-5.3-Flash","GLM-5-Turbo","Grok 4.7","Grok 4.6","Grok 4.5","Grok 4.4"])
				list.append(Object.assign(document.createElement("button"), {role:"menuitemradio",textContent}))
			document.body.append(list)
		})()`)
		check(window+"/OpenAI", window+"/Google", window+"/Z.ai", window+"/xAI")
	}
}
