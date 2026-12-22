package codexdesktop

import (
	"strings"
	"testing"
)

func TestDiscoveredTeamHub(t *testing.T) {
	const factory = `hub(e,t,n){var u=n("profiles");let h=a.u(c.u,({get:e})=>e(u.T)?.filter(e=>"shared"===e.scope)),m=a.u(c.u,({get:e})=>{let[t,n]=i()(e(h)??[],l.b),r=e(f);return r&&t.unshift(r),{mine:t,shared:n}}),v=a.u(c.u,({get:e})=>{let t=e(h);return null!=t&&(t.length>0||null!=e(o.l))}),y=a.i(c.u,(e,{get:t})=>null!=e&&t(v)&&t(h)?.some(t=>t.id===e)===!0),E=a.i(c.u,(e,{get:t})=>null!=e&&(t(y,e)||t(_)&&!1));n.d(t,{},{F:f,J:E,M:h,Q:v,U:m})}`
	modules := map[string]rspackModule{"profiles": {id: "profiles", require: "n", exports: "t", source: `profiles(e,t,n){var d=n("auth");let k=()=>{let x=d.chatGptAuthenticatedAccountId$,y=d.chatGptAuthenticatedUserId$;return {queryKey:["cloud-aeon-profiles",x,y]}};n.d(t,{},{T:k})}`}}
	b := &NativeRspackBindings{Account: NativeRspackExport{"auth", "chatGptAuthenticatedAccountId$"}, User: NativeRspackExport{"auth", "chatGptAuthenticatedUserId$"}}
	modules["auth"] = rspackModule{id: "auth"}
	for _, tc := range []struct {
		from, to string
		valid    bool
	}{{"J:E", "Reach:E", true}, {"U:m", "U:f", false}, {"u.T", "u.X", false}, {"t(h)", "t(f)", false}, {"shared", "private", false}} {
		modules["hub"] = rspackModule{id: "hub", source: strings.ReplaceAll(factory, tc.from, tc.to), require: "n", exports: "t"}
		got := discoverTeamHub(modules, b, modules["recovery"])
		if (got != nil) != tc.valid || got != nil && (got.Reachable.Export != "Reach" || got.validate() != nil) {
			t.Errorf("%s = %+v", tc.from, got)
		}
	}

	wrapped := strings.NewReplacer("a.u(", "(0,a.un)(", "a.i(", "(0,a.i1)(").Replace(factory)
	modules["hub"] = rspackModule{id: "hub", source: wrapped, require: "n", exports: "t"}
	if got := discoverTeamHub(modules, b, modules["recovery"]); got == nil || got.Groups.Export != "U" {
		t.Fatal("wrapped selectors unavailable")
	}

	const profiles = `profiles(e,t,n){var d=n("auth"),r=n("recovery");let k=({get:g})=>{let x=g(d.chatGptAuthenticatedAccountId$),y=g(d.chatGptAuthenticatedUserId$);return{queryKey:[...r.V({accountId:x,userId:y}),"first-page"]}};n.d(t,{},{T:k})}`
	const recovery = `recovery(e,t,n){n.d(t,{},{V:function({accountId:a,userId:u}){return["cloud-aeon-profiles",a,u]}})}`
	for _, tc := range []struct {
		name, old, replacement string
		valid                  bool
	}{
		{"shared key", "r.V", "r.V", true},
		{"wrong key module", `n("recovery")`, `n("other")`, false},
		{"wrong key export", "r.V", "r.M", false},
		{"swapped key", "profiles\",a,u", "profiles\",u,a", false},
		{"wrong user", "userId:y", "userId:x", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			catalogue := strings.Replace(profiles, tc.old, tc.replacement, 1)
			if !rspackRelevant(catalogue) {
				t.Fatal("catalogue omitted from module discovery")
			}
			modules["profiles"] = rspackModule{id: "profiles", require: "n", exports: "t", source: catalogue}
			modules["recovery"] = rspackModule{id: "recovery", require: "n", exports: "t", source: strings.Replace(recovery, tc.old, tc.replacement, 1)}
			if got := discoverTeamHub(modules, b, modules["recovery"]); (got != nil) != tc.valid {
				t.Fatalf("unexpected selectors: %+v", got)
			}
		})
	}
}
