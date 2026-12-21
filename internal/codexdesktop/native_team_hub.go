package codexdesktop

import (
	"errors"
	"regexp"
	"strings"
)

// NativeTeamHub describes selectors in a verified renderer graph. Missing
// or ambiguous selectors disable the optional sidebar integration alone.
type NativeTeamHub struct {
	Gate, Groups, Members, Reachable, Catalogue NativeRspackExport
}

func (h *NativeTeamHub) validate() error {
	for _, r := range []NativeRspackExport{h.Gate, h.Groups, h.Members, h.Reachable, h.Catalogue} {
		if !jsIdentifierPattern.MatchString(r.Export) || !regexp.MustCompile("^[A-Za-z0-9_$]{1,128}$").MatchString(r.Module) || r != h.Catalogue && r.Module != h.Gate.Module {
			return errors.New("invalid Team Dot selector")
		}
	}
	return nil
}

// Follow the shared list to the authenticated catalogue and both consumers.
// Minified property names and the file containing the module can change.
func discoverTeamHub(modules map[string]rspackModule, b *NativeRspackBindings) *NativeTeamHub {
	id := jsIdentifier
	// Both direct property calls and unbound calls occur in shipped bundles.
	method := id + `\.` + id
	call := `(?:` + method + `|\(0,` + method + `\))`
	hub, m, err := rspackMatch(modules, `(`+id+`)=`+call+`\([^,]+,\(\{get:`+id+`\}\)=>`+id+`\((`+id+`)\.(`+id+`)\)\?\.filter\(`+id+`=>"shared"===`+id+`\.scope\)\)`, func(s string) bool { return strings.Contains(s, "{mine:") && strings.Contains(s, ",shared:") })
	if err != nil {
		return nil
	}
	owner, err := rspackImport(hub, m[2])
	if err != nil {
		return nil
	}
	cat := modules[owner]
	if !strings.Contains(cat.source, `queryKey:["cloud-aeon-profiles",`) {
		return nil
	}
	auth := regexp.MustCompile(`(` + id + `)\.chatGptAuthenticatedAccountId\$`).FindStringSubmatch(cat.source)
	if auth == nil || !strings.Contains(cat.source, auth[1]+".chatGptAuthenticatedUserId$") || validateRspackAccountDependency(modules, cat, auth[1], "chatGptAuthenticatedAccountId$", "chatGptAuthenticatedUserId$", b) != nil {
		return nil
	}
	h := &NativeTeamHub{Catalogue: NativeRspackExport{owner, m[3]}}
	if _, err := rspackExportOwner(modules, h.Catalogue, 0); err != nil {
		return nil
	}
	members := regexp.QuoteMeta(m[1])
	one := func(pattern string) []string {
		matches := regexp.MustCompile(pattern).FindAllStringSubmatch(hub.source, 2)
		if len(matches) != 1 {
			return nil
		}
		return matches[0]
	}
	groups := one(`(` + id + `)=` + call + `\([^{}]+\{get:` + id + `\}\)=>\{[^{}]*\(` + members + `\)\?\?\[\][^{}]*\{mine:` + id + `,shared:` + id + `\}`)
	check := one(`(` + id + `)=` + call + `\([^{}]+\{get:` + id + `\}\)=>null!=` + id + `&&` + id + `\((` + id + `)\)&&` + id + `\(` + members + `\)\?\.some\(` + id + `=>` + id + `\.id===` + id + `\)===!0`)
	if groups == nil || check == nil {
		return nil
	}
	reachable := one(`(` + id + `)=` + call + `\([^{}]+\{get:` + id + `\}\)=>null!=` + id + `&&\(` + id + `\(` + regexp.QuoteMeta(check[1]) + `,` + id + `\)\|\|`)
	if reachable == nil {
		return nil
	}
	for target, local := range map[*NativeRspackExport]string{&h.Members: m[1], &h.Groups: groups[1], &h.Gate: check[2], &h.Reachable: reachable[1]} {
		*target, err = rspackExport(hub, local)
		if err != nil {
			return nil
		}
	}
	return h
}
