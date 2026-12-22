package codexdesktop

import (
	"regexp"
	"strings"
	"testing"
)

func rspackFixture() map[string]string {
	return map[string]string{
		"index.html":          `<script type="module" src="/assets/12345.abcdef0123.js"></script>`,
		"12345.abcdef0123.js": `var e,t,n,u={bus(e,t,n){class c{static getInstance(){return this.instance}dispatchMessage(e,t){host.postMessage(t)}subscribe(){}deliverMessage(){}}let b=c.getInstance();n.d(t,{},{Bus:b})}};u.u=e=>"assets/async/"+e+"."+({67890:"abcdef0123"})[e]+".js";export{u as __webpack_require__};`,
		"async/67890.abcdef0123.js": `export const __rspack_esm_ids=[67890];export const __webpack_modules__={
 account(e,t,n){let state=atom(),account=(0,r.un)(scope.u,({get:e})=>e(state).authenticatedAccountId),user=(0,r.un)(scope.u,({get:e})=>e(state).userId??null);n.d(t,{},{State:state,Account:account,User:user})},
 facade(e,t,n){var c=n("account");let ready=(0,r.un)(scope.u,({get:e})=>{let t=e(c.State);return!t.authLoading&&("chatgpt"!==t.authMethod||null!=t.authenticatedAccountId&&null!=t.userId)});n.d(t,{chatGptAuthenticatedAccountId$:()=>c.Account,chatGptAuthenticatedUserId$:()=>c.User,Ready:()=>ready})},
 api(e,t,n){class API{async safeGet(){}async safePost(){}async safePatch(){}}let api=new API({getAdditionalHeaders:h.f,getRequestSignal:s.f});n.d(t,{},{Request:api})},
 cache(e,t,n){var i=n("facade");class C{readRoom(){}readHistory(){}read(e,t,n,r,i,a){return this.abort.signal}}function cache(e){let t=e.get(store,void 0),n=e.get(i.chatGptAuthenticatedAccountId$),r=e.get(i.chatGptAuthenticatedUserId$);if(t.cache?.accountId!==n||t.cache.userId!==r||t.cache.disposed){let c=new C(n,r,()=>true);e.watch(f);t.stopWatching=f}return t.cache}n.d(t,{Cache:()=>cache})},
 executor(e,t,n){function executor(){return services.appServices?.tppLocalExecutor}n.d(t,{},{Executor:executor})},
 profile(e,t,n){var auth=n("facade"),api=n("api");let profile=(0,r.vU)(scope.u,(e,{get:t,scope:n})=>{let r=t(auth.chatGptAuthenticatedAccountId$),a=t(auth.chatGptAuthenticatedUserId$);return{queryKey:["cloud-aeon",r,a,e],queryFn:async()=>{signal.throwIfAborted();if(n.get(auth.chatGptAuthenticatedAccountId$)===r&&n.get(auth.chatGptAuthenticatedUserId$)===a)return api.Request.safeGet("/tbo/{tbo_id}",{tbo_id:e,additionalHeaders:{[headers.owner]:r}})}}});n.d(t,{},{Profile:profile})},
 recovery(e,t,n){var reader=n("reader"),auth=n("facade");function key(e){let t=e(auth.chatGptAuthenticatedAccountId$),n=e(auth.chatGptAuthenticatedUserId$);return ` + "`cloud-aeon-profiles-v1:${JSON.stringify([t,n])}`" + `}function snapshot(e){let t=key(e.get);return null==t?null:{key:t,entries:(0,reader.Read)(t,{})}}n.d(t,{},{Snapshot:snapshot})},
 reader(e,t,n){function E(){throw Error("Persisted atom store accessed before initialization")}n.d(t,{},{Read:function(e,t){return"u"<typeof window?t:(E(),store.has(e)?store.get(e):t)}})}
 };`,
	}
}
func TestNativeRspackDiscoveredSemanticExports(t *testing.T) {
	assets := rspackFixture()
	runtime, b, err := resolveNativeRspack(assets)
	if err != nil {
		t.Fatal(err)
	}
	if runtime != "12345.abcdef0123.js" || b.Rspack.Account.Module != "account" || b.Rspack.Account.Export != "Account" || b.Rspack.Bus.Export != "Bus" {
		t.Fatalf("unexpected bindings: %#v", b)
	}
	// Local parameter renaming must not turn a harmless minifier rebuild into a version gate.
	changedLocals := map[string]string{}
	locals := regexp.MustCompile(`\b(e|t|n|r|a)\b`)
	for name, source := range assets {
		changedLocals[name] = locals.ReplaceAllStringFunc(source, func(value string) string { return value + "Next" })
	}
	if _, _, err := resolveNativeRspack(changedLocals); err != nil {
		t.Fatalf("renamed local parameters: %v", err)
	}
	for _, hash := range []string{"a", "abcdef0123456789abcdef"} {
		changed := map[string]string{}
		for name, source := range assets {
			changed[strings.ReplaceAll(name, "abcdef0123", hash)] = strings.ReplaceAll(source, "abcdef0123", hash)
		}
		if _, _, err := resolveNativeRspack(changed); err != nil {
			t.Fatalf("hash length %d: %v", len(hash), err)
		}
	}
	// Module IDs and export identifiers are discovered independently of build IDs.
	renamed := map[string]string{}
	replacements := strings.NewReplacer(`account(e,t,n)`, `aNew(e,t,n)`, `n("account")`, `n("aNew")`, `Account:account`, `Anew:account`, `.Account`, `.Anew`, `chatGptAuthenticatedAnewId$`, `chatGptAuthenticatedAccountId$`)
	for k, v := range assets {
		renamed[k] = replacements.Replace(v)
	}
	if _, _, err := resolveNativeRspack(renamed); err != nil {
		t.Fatal(err)
	}
}
func TestNativeRspackRejectedContractDrift(t *testing.T) {
	for _, variant := range []string{"API", "cache", "executor", "account", "ready", "recovery", "entry", "ambiguous", "wrong API class", "wrong profile API", "wrong recovery owner", "mixed ready state", "foreign chunk"} {
		t.Run(variant, func(t *testing.T) {
			assets := rspackFixture()
			core := "async/67890.abcdef0123.js"
			switch variant {
			case "API":
				assets[core] = strings.ReplaceAll(assets[core], "async safePatch()", "async wrongPatch()")
			case "cache":
				assets[core] = strings.ReplaceAll(assets[core], "read(e,t,n,r,i,a)", "read(e,t,n,r,i)")
			case "executor":
				assets[core] = strings.ReplaceAll(assets[core], "?.tppLocalExecutor}", "?.otherExecutor}")
			case "account":
				assets[core] = strings.ReplaceAll(assets[core], ".authenticatedAccountId)", ".otherAccountId)")
			case "ready":
				assets[core] = strings.ReplaceAll(assets[core], "!t.authLoading&&", "t.authLoading&&")
			case "recovery":
				assets[core] = strings.ReplaceAll(assets[core], "JSON.stringify([t,n])", "JSON.stringify([n,t])")
			case "wrong API class":
				assets[core] = strings.ReplaceAll(assets[core], "new API(", "new Untrusted(")
			case "wrong profile API":
				assets[core] = strings.ReplaceAll(assets[core], "api.Request.safeGet", "auth.Ready.safeGet")
			case "wrong recovery owner":
				assets[core] = strings.ReplaceAll(assets[core], "function key(e){let t=e(auth.chatGptAuthenticatedAccountId$)", "function key(e){let t=e(reader.Read)")
			case "mixed ready state":
				assets[core] = strings.ReplaceAll(assets[core], "!t.authLoading&&", "!other.authLoading&&")
			case "foreign chunk":
				assets["12345.abcdef0123.js"] = strings.ReplaceAll(assets["12345.abcdef0123.js"], `67890:"abcdef0123"`, `67890:"bbbbbbbbbb"`)
			case "entry":
				assets["index.html"] = ""
			case "ambiguous":
				assets["async/78901.abcdef0123.js"] = strings.ReplaceAll(assets[core], "account(e,t,n)", "other(e,t,n)")
			}
			if _, _, err := resolveNativeRspack(assets); err == nil {
				t.Fatal("changed contract accepted")
			}
		})
	}
}
func TestNativeRspackTemplateChunkLoader(t *testing.T) {
	const loader = "u.u=e=>`assets/async/${e}.${({67890:\"abcdef0123\"})[e]}.js`"
	const runtime = "12345.abcdef0123.js"
	const chunk = "async/67890.abcdef0123.js"
	assets := rspackFixture()
	assets[runtime] = strings.Replace(assets[runtime], `u.u=e=>"assets/async/"+e+"."+({67890:"abcdef0123"})[e]+".js"`, loader, 1)
	if _, _, err := resolveNativeRspack(assets); err != nil {
		t.Fatalf("template chunk loader: %v", err)
	}
	for _, test := range []struct{ name, old, replacement string }{
		{"path identifier", "${e}.", "${other}."},
		{"map identifier", "[e]}", "[other]}"},
		{"hash", `:"abcdef0123"`, `:"bbbbbbbbbb"`},
		{"suffix", ".js`", ".css`"},
		{"conflicting loader", loader, loader + `;u.u=e=>"assets/async/"+e+"."+({67890:"abcdef0123"})[e]+".js"`},
	} {
		t.Run(test.name, func(t *testing.T) {
			changed := strings.Replace(assets[runtime], test.old, test.replacement, 1)
			if err := rspackChunkReference(changed, chunk, assets[chunk]); err == nil {
				t.Fatal("accepted changed template chunk loader")
			}
		})
	}
}

func TestNativeRspackCachedChunkMap(t *testing.T) {
	const runtime = "12345.abcdef0123.js"
	const chunk = "async/67890.abcdef0123.js"
	const loader = "u.u=e=>542424===e?`assets/${e}.688a397e46.js`:`assets/async/${e}.${((__codex_chunks_21148 ??= {67890:\"abcdef0123\"}))[e]}.js`"
	assets := rspackFixture()
	assets[runtime] = strings.Replace(assets[runtime], `u.u=e=>"assets/async/"+e+"."+({67890:"abcdef0123"})[e]+".js"`, loader, 1) + "\nvar __codex_chunks_21148;\nvar __codex_chunks_206958;"
	if _, _, err := resolveNativeRspack(assets); err != nil {
		t.Fatalf("cached chunk map: %v", err)
	}
	for _, tc := range []struct{ name, old, replacement string }{
		{"unbound cache", "var __codex_chunks_21148;", ""},
		{"initialised cache", "var __codex_chunks_21148;", "var __codex_chunks_21148={};"},
		{"reassigned cache", loader, "__codex_chunks_21148={};" + loader},
		{"wrong operator", "??=", "||="},
		{"missing parenthesis", "))[e]", ")[e]"},
		{"wrong index", "))[e]", "))[x]"},
		{"wrong hash", `67890:"abcdef0123"`, `67890:"bbbbbbbbbb"`},
		{"duplicate loader", loader, loader + ";" + loader},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changed := strings.Replace(assets[runtime], tc.old, tc.replacement, 1)
			if err := rspackChunkReference(changed, chunk, assets[chunk]); err == nil {
				t.Fatal("accepted invalid cached chunk map")
			}
		})
	}
}

func TestNativeRspackModuleScanExcludedNestedMethods(t *testing.T) {
	assets := map[string]string{"12345.abcdef0123.js": `var e,t,n,u={actual(e,t,n){let x={fake(e,t,n){return /[{}]/.test(` + "`nested${{x:`inner${1}`}}`" + `)}};n.d(t,{},{account:f(x.authenticatedAccountId)})}};u.u=e=>"assets/async/"+e+"."+({67890:"abcdef0123"})[e]+".js";export{u as __webpack_require__};`}
	modules, err := rspackModules(assets)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := modules["fake"]; ok {
		t.Fatal("nested method became module")
	}
}

func TestNativeRspackModuleScanRecognisesForOfRegExp(t *testing.T) {
	body := "{for(let item of/`{2,3}|~~~/u.test(text)?first:second)collect(item)}"
	if got, ok := rspackBody(body+",next(){return 1}", 0); !ok || got != body {
		t.Fatalf("scanned body %q, valid %t", got, ok)
	}
	division := "{for(let of=24;of/2;of--)collect(of)}"
	if got, ok := rspackBody(division+",next(){return 1}", 0); !ok || got != division {
		t.Fatalf("scanned body %q, valid %t", got, ok)
	}
}

func TestNativeRspackModuleScanWrappedFactories(t *testing.T) {
	const asset = "async/911644.abcdef0123.js"
	chunk := `var e,t,n,u={ignored:(function(e,t){t.A={}}),actual:(function(e,t,n){n.d(t,{},{account:f(e.authenticatedAccountId)})}),plain(e,t,n){n.d(t,{},{account:f(e.authenticatedAccountId)})}};export{u as __webpack_require__};`
	modules, err := rspackModules(map[string]string{asset: chunk})
	if err != nil {
		t.Fatal(err)
	}
	if len(modules) != 2 || modules["actual"].require != "n" || modules["actual"].exports != "t" || modules["plain"].id != "plain" {
		t.Fatalf("unexpected modules: %+v", modules)
	}
	bad := strings.Replace(chunk, "})}),plain", "})},plain", 1)
	if _, err := rspackModules(map[string]string{asset: bad}); err == nil {
		t.Fatal("accepted an unclosed factory wrapper")
	}
}

func TestNativeRspackDiscoveredSeparateAuthChunk(t *testing.T) {
	assets := rspackFixture()
	const core = "async/67890.abcdef0123.js"
	const auth = "async/45678.abcdef0123.js"
	source := assets[core]
	start, end := strings.Index(source, " account("), strings.Index(source, " api(")
	assets[auth] = "export const __rspack_esm_ids=[45678];export const __webpack_modules__={" + source[start:end] + "};"
	assets[core] = source[:start] + source[end:]
	assets["12345.abcdef0123.js"] = strings.Replace(assets["12345.abcdef0123.js"], "67890:", "45678:\"abcdef0123\",67890:", 1)
	if _, bindings, err := resolveNativeRspack(assets); err != nil || bindings.Rspack.Account.Module != "account" {
		t.Fatalf("separate account chunk: %v", err)
	}
	assets[auth] = strings.Replace(assets[auth], "[45678]", "[45679]", 1)
	if _, _, err := resolveNativeRspack(assets); err == nil {
		t.Fatal("accepted an auth chunk without the runtime-owned identity")
	}
}

func TestNativeRspackDiscoveredExportedCacheFactory(t *testing.T) {
	assets := rspackFixture()
	const core = "async/67890.abcdef0123.js"
	source := strings.NewReplacer(
		"class C{readRoom(){}readHistory(){}read(e,t,n,r,i,a){return this.abort.signal}}function cache(e){", "var factory=n(\"roomCache\");n.d(t,{},{Cache:function(e){",
		"new C(n,r,", "new factory.RoomCache(n,r,",
		"return t.cache}n.d(t,{Cache:()=>cache})},", "return t.cache}})},\n roomCache(e,t,n){n.d(t,{},{RoomCache:class{readRoom(){}readHistory(){}read(e,t,n,r,i,a){return this.abort.signal}}})},",
	).Replace(assets[core])
	assets[core] = source
	if _, bindings, err := resolveNativeRspack(assets); err != nil || bindings.Rspack.Cache != (NativeRspackExport{"cache", "Cache"}) {
		t.Fatalf("exported cache factory: %v", err)
	}
	assets[core] = strings.Replace(source, "new factory.RoomCache(", "new factory.Unproven(", 1)
	if _, _, err := resolveNativeRspack(assets); err == nil {
		t.Fatal("accepted a cache constructor without a matching registered export")
	}
}

func TestNativeRspackCompilerDirectivesAndNamedReader(t *testing.T) {
	const core = "async/67890.abcdef0123.js"
	assets := rspackFixture()
	const inline = `n.d(t,{},{Read:function(e,t){return"u"<typeof window?t:(E(),store.has(e)?store.get(e):t)}})`
	const named = `function V(e,t){return"u"<typeof window?t:(E(),store.has(e)?store.get(e):t)}n.d(t,{Read:()=>V})`
	assets[core] = strings.NewReplacer(
		"function cache(e){", `function cache(e){"use owl ic1:1";`,
		"function key(e){", `function key(e){"use owl ic1:1";`,
		inline, named,
	).Replace(assets[core])
	_, b, err := resolveNativeRspack(assets)
	if err != nil || b.Rspack.ProfileRecovery != (NativeRspackExport{"reader", "Read"}) {
		t.Fatalf("expected the original reader binding, got %v", err)
	}
	for _, tc := range []struct{ name, old, replacement string }{
		{"unrelated export", "Read:()=>V", "Read:()=>other"},
		{"changed key", "store.get(e)", "store.get(t)"},
		{"duplicate export", "Read:()=>V", "Read:()=>V,Read:()=>other"},
		{"executable prologue", `"use owl ic1:1";`, "run();"},
		{"duplicate reader", "function V(e,t)", "function V(e,t){}function V(e,t)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changed := rspackFixture()
			changed[core] = strings.Replace(assets[core], tc.old, tc.replacement, 1)
			if _, _, err := resolveNativeRspack(changed); err == nil {
				t.Fatal("accepted changed reader or cache")
			}
		})
	}
}

func TestNativeRspackTernaryChunkLoader(t *testing.T) {
	chunk := "async/1234.deadbeef.js"
	source := `export const __rspack_esm_ids=[1234];`
	for _, tc := range []struct {
		name    string
		runtime string
		ok      bool
	}{
		{
			name:    "template ternary branches",
			runtime: `n.u=e=>883398===e?` + "`assets/${e}.12d9a6e686.js`" + `:112539===e?` + "`assets/${e}.f463ac7de2.js`" + `:` + "`assets/async/${e}.${({1234:\"deadbeef\"})[e]}.js`",
			ok:      true,
		},
		{
			name:    "string concat ternary branch",
			runtime: `n.u=e=>883398===e?"assets/"+e+".12d9a6e686.js":"assets/async/"+e+"."+({1234:"deadbeef"})[e]+".js"`,
			ok:      true,
		},
		{
			name:    "mismatched hash after ternary",
			runtime: `n.u=e=>883398===e?` + "`assets/${e}.12d9a6e686.js`" + `:` + "`assets/async/${e}.${({1234:\"cafebabe\"})[e]}.js`",
			ok:      false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := rspackChunkReference(tc.runtime, chunk, source)
			if (err == nil) != tc.ok {
				t.Fatalf("rspackChunkReference() error = %v, want ok=%v", err, tc.ok)
			}
		})
	}
}

func TestNativeRspackSplitCacheCopies(t *testing.T) {
	assets := rspackFixture()
	const core = "async/67890.abcdef0123.js"
	const runtime = "12345.abcdef0123.js"
	source := assets[core]
	a, b := strings.Index(source, " cache("), strings.Index(source, " executor(")
	assets[core] = source[:a] + source[b:] + `Promise.all([n.e(45678),n.e(99999)]).then(()=>n("abc"));Promise.all([n.e(56789)]).then(()=>n("xyz"))`
	assets[core] = strings.NewReplacer("(0,r.un)", "r.un", "(0,r.vU)", "r.vU", "(0,reader.Read)", "reader.Read").Replace(assets[core])
	for _, id := range []string{"45678", "56789"} {
		assets["async/"+id+".abcdef0123.js"] = "export const __rspack_esm_ids=[" + id + "];export const __webpack_modules__={" + source[a:b] + "};"
		assets[runtime] = strings.Replace(assets[runtime], "67890:", id+":\"abcdef0123\",67890:", 1)
	}
	const other = "async/56789.abcdef0123.js"
	assets[other] = strings.ReplaceAll(assets[other], "class C", "class D")
	assets[other] = strings.ReplaceAll(assets[other], "new C", "new D")
	if _, bindings, err := resolveNativeRspack(assets); err != nil || bindings.Rspack.Cache.Module != "cache" || strings.Join(bindings.Rspack.CacheChunks, ",") != "56789" {
		t.Fatalf("split cache: %v", err)
	}
	assets[other] = strings.Replace(assets[other], "Cache:", "Other:", 1)
	if _, _, err := resolveNativeRspack(assets); err == nil {
		t.Fatal("accepted conflicting cache exports")
	}
}
