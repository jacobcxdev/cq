package dots

import (
	"context"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/chromedp/chromedp"
	"github.com/jacobcxdev/cq/internal/modelregistry"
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

func TestNativePickerInstallsBeforeRelay(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	installed := make(chan string, 2)
	p, _ := testNativePipe(t, func(r map[string]any) map[string]any {
		if r["method"] == "Runtime.evaluate" {
			params := r["params"].(map[string]any)
			if strings.Contains(params["expression"].(string), "cq.model-picker.headings") {
				select {
				case installed <- r["sessionId"].(string):
				case <-ctx.Done():
				}
			}
		}
		return nativeFixtureReply(r)
	})
	go p.watchModelPickerWindows(ctx, userdirs.Roots{})
	for _, want := range []string{"a", "b"} {
		select {
		case got := <-installed:
			if got != want {
				t.Fatalf("installed in %s, want %s", got, want)
			}
		case <-ctx.Done():
			t.Fatal("headings waited for relay")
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
	// Flat rows only. Leave sections supplied by Desktop itself alone.
	updateList(`document.querySelector('#models').append(Object.assign(document.createElement('div'), {role:'group'}))`)
	check()
	updateList(`document.querySelector('#models [role=group]').remove()`)
	check("models/OpenAI", "models/Google", "models/Z.ai")
	updateList(`document.querySelector('#models').append(document.querySelector('#models button'))`)
	check()
}
