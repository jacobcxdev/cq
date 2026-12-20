package dots

import (
	"slices"
	"strings"
)

// Include only enabled names, never local paths, descriptions from an
// unrelated profile, tool arguments or results. The discovery tools remain
// available for full descriptions and tools Codex loads on demand.
func geminiIndex(names []string) string {
	if len(names) == 0 {
		return ""
	}
	slices.Sort(names)
	var index strings.Builder
	for _, name := range slices.Compact(names) {
		if len(name) > 512 || !geminiHostName.MatchString(name) || geminiHostSensitive.MatchString(name) {
			continue
		}
		if index.Len()+len(name) > 8<<10 {
			index.WriteString(" …")
			break
		}
		index.WriteByte(' ')
		index.WriteString(name)
	}
	return index.String()
}

func (catalog *geminiHostCatalogue) index() string {
	names := make([]string, 0, len(catalog.entries))
	for _, e := range catalog.entries {
		if e.Tool != "" && !catalog.mirrored(e) {
			names = append(names, e.Server+"."+e.Tool)
		}
	}
	if index := geminiIndex(names); index != "" {
		return " Current tools include" + index + "."
	}
	return ""
}
