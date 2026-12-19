package dots

import (
	"context"
	"os"
	"os/exec"
	"slices"
	"testing"
	"time"

	"github.com/chromedp/chromedp"
	"github.com/jacobcxdev/cq/internal/modelregistry"
)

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
	if err := chromedp.Do(browser, chromedp.Navigate("about:blank"), chromedp.Evaluate[chromedp.Void](script), chromedp.Evaluate[chromedp.Void](mount), chromedp.Evaluate[chromedp.Void](script)); err != nil {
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
